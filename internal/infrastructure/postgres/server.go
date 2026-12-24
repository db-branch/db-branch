// Package postgres runs PostgreSQL servers for bases and branches.
package postgres

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/fsutil"
	"github.com/db-branch/db-branch/internal/infrastructure/systemd"
)

// Runner runs external commands, optionally feeding stdin.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	RunInput(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error)
}

// Server runs postgres instances as db-branch-postgres@.service units.
// Runtimes are PGDG packages unpacked as is; the fixup links bin/ and lib/.
type Server struct {
	Run Runner
	// ClientRun runs the psql that is fed text an administrator or an outside
	// source wrote (Load, Exec): psql runs the meta-commands in its input, so
	// it must not be root. Production sets execx.AsUser of the service user. When
	// nil those calls fail instead of running as the agent.
	ClientRun Runner
	// RuntimeDir returns the unpacked runtime for a version.
	RuntimeDir func(domain.RuntimeRef) string
	// StateRoot holds each instance's env file (outside the dataset).
	StateRoot string
	// RunRoot holds the sockets (RuntimeDirectory of the unit).
	RunRoot string
	// Bind is the address postgres listens on.
	Bind string
	// User owns data directories; initdb refuses to run as root.
	User string
	// Chown hands a path to User. Optional.
	Chown func(path string) error
	// ChownConfig makes a path root's, readable by User's group
	// (root:db-branch): the instance directory and env the unit starts from
	// must not be rewritable by the database server's own user. Optional.
	ChownConfig func(path string) error
	// CheckOwner fails with domain.ErrOwnership when path does not belong to
	// User. Optional.
	CheckOwner func(path string) error

	// Open opens a database connection for init SQL (default sql.Open).
	Open func(driver, dsn string) (*sql.DB, error)

	StartTimeout time.Duration
	PollInterval time.Duration
}

var (
	_ domain.DBServer          = (*Server)(nil)
	_ domain.CloneUserCleaner  = (*Server)(nil)
	_ domain.TunnelUserCleaner = (*Server)(nil)
	_ domain.ConfigValidator   = (*Server)(nil)
	_ domain.ConfigInspector   = (*Server)(nil)
	_ domain.LiveCheckpointer  = (*Server)(nil)
	_ domain.ConnectionCounter = (*Server)(nil)
)

// Superuser is the local admin initdb creates (trusted on the socket only).
const Superuser = "postgres"

// TunnelGroupRole is the NOLOGIN group role assigned to ephemeral JIT tunnel logins
// so pg_hba.conf can block local trust sockets and remote hosts for all tunnel users.
const TunnelGroupRole = "db_branch_tunnel_users"

func unit(s domain.Server) string { return "db-branch-postgres@" + s.ID + ".service" }

func (p *Server) sysUnit(s domain.Server) systemd.Unit {
	return systemd.Unit{Run: p.Run, Name: unit(s), ID: s.ID}
}
func (p *Server) dir(s domain.Server) string     { return filepath.Join(p.StateRoot, s.ID) }
func (p *Server) sockDir(s domain.Server) string { return filepath.Join(p.RunRoot, s.ID) }
func (p *Server) lib(s domain.Server) string     { return filepath.Join(p.RuntimeDir(s.Runtime), "lib") }
func (p *Server) bin(s domain.Server, name string) string {
	return filepath.Join(p.RuntimeDir(s.Runtime), "bin", name)
}

// clientOptions are what every maintenance connection of the local
// superuser carries (see domain.PostgresAdminOptions).
const clientOptions = domain.PostgresAdminOptions

// envTool runs a runtime binary with its bundled libpq and optional PGOPTIONS.
func (p *Server) envTool(s domain.Server, pgOptions, name string, args ...string) (string, []string) {
	env := []string{"LD_LIBRARY_PATH=" + p.lib(s)}
	if pgOptions != "" {
		env = append(env, "PGOPTIONS="+pgOptions)
	}
	return "env", append(append(env, p.bin(s, name)), args...)
}

// tool runs a runtime binary with its bundled libpq. A client that opens
// database sessions (psql, vacuumdb) connects as the local superuser, so it
// carries clientOptions. (ExecAs does not come through here: the branch login
// runs with its own settings.)
func (p *Server) tool(s domain.Server, name string, args ...string) (string, []string) {
	pgOptions := ""
	if name == "psql" || name == "vacuumdb" {
		pgOptions = clientOptions
	}
	return p.envTool(s, pgOptions, name, args...)
}

func (p *Server) writeConfig(s domain.Server) error {
	if err := os.MkdirAll(p.StateRoot, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(p.StateRoot, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(p.dir(s), 0o750); err != nil {
		return err
	}
	envLines := []string{
		"PG_BIN=" + filepath.Join(p.RuntimeDir(s.Runtime), "bin"),
		"PG_DATA=" + s.DataDir,
		fmt.Sprintf("PG_PORT=%d", s.Port),
		"PG_BIND=" + p.listen(s),
		fmt.Sprintf("PG_MEM=%d", s.MemoryMB),
		"LD_LIBRARY_PATH=" + p.lib(s),
	}
	if proj := p.projEnv(s); proj != "" {
		envLines = append(envLines, "PROJ_DATA="+proj, "PROJ_LIB="+proj)
	}
	env := strings.Join(append(envLines, ""), "\n")
	envFile := filepath.Join(p.dir(s), "env")
	// The directory first: from then on the service user cannot swap env for
	// a link while root writes it.
	if err := p.chownConfig(p.dir(s)); err != nil {
		return err
	}
	if err := fsutil.WriteFresh(envFile, []byte(env), 0o640); err != nil {
		return err
	}
	return p.chownConfig(envFile)
}

func (p *Server) chownConfig(path string) error {
	if p.ChownConfig == nil {
		return nil
	}
	return p.ChownConfig(path)
}

// listen is listen_addresses for the instance: none while it is in maintenance
// (a module works on the data over the socket; no one connects over the network).
func (p *Server) listen(s domain.Server) string {
	if s.Maintenance {
		return ""
	}
	return p.Bind
}

func (p *Server) chown(paths ...string) error {
	if p.Chown == nil {
		return nil
	}
	for _, path := range paths {
		if err := p.Chown(path); err != nil {
			return err
		}
	}
	return nil
}

// hbaRemote lets clients in from anywhere with a password; the local socket
// stays trusted for the agent.
const hbaRemote = "\n# Added by db-branch: clients connect over the network with a password.\nhost all all 0.0.0.0/0 scram-sha-256\nhost all all ::/0 scram-sha-256\n"

const (
	hbaTunnelBegin = "# BEGIN db-branch tunnel"
	hbaTunnelEnd   = "# END db-branch tunnel"
)

func (p *Server) tunnelHBABlock() string {
	var b strings.Builder
	b.WriteString(hbaTunnelBegin + "\n")
	b.WriteString("local all +" + TunnelGroupRole + " reject\n")
	bind := strings.Trim(strings.TrimSpace(p.Bind), "[]")
	if bind == "" || bind == "0.0.0.0" || bind == "::" || bind == "127.0.0.1" || bind == "::1" || strings.EqualFold(bind, "localhost") {
		b.WriteString("host all +" + TunnelGroupRole + " 127.0.0.1/32 scram-sha-256\n")
		b.WriteString("host all +" + TunnelGroupRole + " ::1/128 scram-sha-256\n")
	} else if addr, err := netip.ParseAddr(bind); err == nil {
		u := addr.Unmap()
		b.WriteString("host all +" + TunnelGroupRole + " " + netip.PrefixFrom(u, u.BitLen()).String() + " scram-sha-256\n")
	}
	b.WriteString("host all +" + TunnelGroupRole + " 0.0.0.0/0 reject\n")
	b.WriteString("host all +" + TunnelGroupRole + " ::/0 reject\n")
	b.WriteString(hbaTunnelEnd + "\n")
	return b.String()
}

func stripTunnelHBABlock(content string) (string, error) {
	start := strings.Index(content, hbaTunnelBegin)
	if start < 0 {
		return content, nil
	}
	rest := content[start+len(hbaTunnelBegin):]
	endRel := strings.Index(rest, hbaTunnelEnd)
	if endRel < 0 {
		return "", errors.New("malformed pg_hba.conf: missing tunnel block end marker")
	}
	after := rest[endRel+len(hbaTunnelEnd):]
	after = strings.TrimPrefix(after, "\n")
	return content[:start] + after, nil
}

func readNoFollow(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

var hbaLocks sync.Map // hbaPath -> *sync.Mutex

func lockHBAPath(path string) func() {
	v, _ := hbaLocks.LoadOrStore(path, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (p *Server) writeHBAFile(hbaPath, updated string) error {
	tmpPath := hbaPath + ".tmp"
	_ = os.Remove(tmpPath)
	if err := fsutil.WriteFresh(tmpPath, []byte(updated), 0o600); err != nil {
		return err
	}
	if err := p.chown(tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, hbaPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// updateHBAFile safely reads, transforms, and atomically replaces hbaPath.
// It returns (true, nil) when the file content changed.
func (p *Server) updateHBAFile(hbaPath string, transform func(content string) (string, error)) (bool, error) {
	unlock := lockHBAPath(hbaPath)
	defer unlock()

	raw, err := readNoFollow(hbaPath)
	if err != nil {
		return false, err
	}
	updated, err := transform(string(raw))
	if err != nil {
		return false, err
	}
	if updated == string(raw) {
		return false, nil
	}
	if err := p.writeHBAFile(hbaPath, updated); err != nil {
		return false, err
	}
	return true, nil
}

// EnsureTunnelHBA idempotently installs the tunnel group pg_hba.conf rules at the top
// of the file so local trust and remote hosts are rejected for JIT tunnel users.
func (p *Server) EnsureTunnelHBA(s domain.Server) (bool, error) {
	hbaPath := filepath.Join(s.DataDir, "pg_hba.conf")
	return p.updateHBAFile(hbaPath, func(content string) (string, error) {
		stripped, err := stripTunnelHBABlock(content)
		if err != nil {
			return "", err
		}
		return p.tunnelHBABlock() + strings.TrimLeft(stripped, "\n"), nil
	})
}

func (p *Server) ensureTunnelHBAIfPresent(s domain.Server) error {
	_, err := p.EnsureTunnelHBA(s)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Initialize creates a cluster with a trusted local superuser.
func (p *Server) Initialize(ctx context.Context, s domain.Server) error {
	if err := p.writeConfig(s); err != nil {
		return err
	}
	if err := p.chown(s.DataDir); err != nil {
		return err
	}
	if err := os.Chmod(s.DataDir, 0o700); err != nil {
		return err
	}
	name, args := p.tool(s, "initdb", "-D", s.DataDir, "-U", Superuser, "--auth-local=trust", "--auth-host=scram-sha-256",
		"-E", "UTF8", "--locale=C.UTF-8")
	if _, err := p.Run.Run(ctx, "runuser", append([]string{"-u", p.User, "--", name}, args...)...); err != nil {
		return err
	}
	hbaPath := filepath.Join(s.DataDir, "pg_hba.conf")
	raw, err := readNoFollow(hbaPath)
	if err != nil {
		return err
	}
	stripped, err := stripTunnelHBABlock(string(raw))
	if err != nil {
		return err
	}
	f, err := os.OpenFile(hbaPath, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	updated := p.tunnelHBABlock() + strings.TrimLeft(stripped, "\n") + hbaRemote
	if _, err = f.WriteString(updated); err != nil {
		return err
	}
	return p.syncConf(s)
}

// PrepareClone removes the cloned postmaster's pid file.
func (p *Server) PrepareClone(_ context.Context, s domain.Server) error {
	for _, f := range []string{"postmaster.pid", "postmaster.opts"} {
		if err := os.Remove(filepath.Join(s.DataDir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := p.ensureTunnelHBAIfPresent(s); err != nil {
		return err
	}
	if err := p.syncConf(s); err != nil {
		return err
	}
	return p.writeConfig(s)
}

func (p *Server) ready(ctx context.Context, s domain.Server) bool {
	name, args := p.tool(s, "pg_isready", "-q", "-h", p.sockDir(s), "-p", fmt.Sprint(s.Port))
	_, err := p.Run.Run(ctx, name, args...)
	return err == nil
}

// Start starts the unit and waits until postgres accepts connections.
func (p *Server) Start(ctx context.Context, s domain.Server) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("start %s: %w", s.ID, err)
	}
	if p.CheckOwner != nil {
		if err := p.CheckOwner(s.DataDir); err != nil {
			return err
		}
	}
	if err := p.ensureTunnelHBAIfPresent(s); err != nil {
		return err
	}
	if err := p.syncConf(s); err != nil {
		return err
	}
	if err := p.writeConfig(s); err != nil {
		return err
	}
	_, err := p.sysUnit(s).StartAndWait(ctx, systemd.StartOptions{
		Timeout:      p.StartTimeout,
		PollInterval: p.PollInterval,
		Ready: func(rctx context.Context) bool {
			return p.ready(rctx, s)
		},
		WrapExited: func(err error) error {
			if s.EngineConfig != "" || s.BaseConfig != "" {
				_, entries, _ := buildOverrideConf(s)
				return domain.FormatConfigFailureError(entries, err)
			}
			return err
		},
	})
	return err
}

func (p *Server) journalFresh(ctx context.Context, s domain.Server) string {
	return p.sysUnit(s).JournalFresh(ctx, 20)
}

// Running reports whether the unit is active.
func (p *Server) Running(ctx context.Context, s domain.Server) (bool, error) {
	return p.sysUnit(s).Running(ctx)
}

// Stop stops the server. StopClean is PostgreSQL's fast shutdown (the unit's
// KillSignal), confirmed by the control file saying "shut down", so a
// snapshot afterwards starts without recovery.
func (p *Server) Stop(ctx context.Context, s domain.Server, mode domain.StopMode) error {
	return p.sysUnit(s).Stop(ctx, mode, systemd.StopOptions{
		Quiesce: func(qctx context.Context) error {
			p.RecordExtensions(qctx, s)
			return nil
		},
		VerifyShutdown: func(vctx context.Context, _ bool) error {
			return p.verifyShutdown(vctx, s)
		},
	})
}

func (p *Server) psqlBaseArgs(s domain.Server, db string) []string {
	if db == "" {
		db = "postgres"
	}
	return []string{"-h", p.sockDir(s), "-p", fmt.Sprint(s.Port), "-U", Superuser, "-d", db, "-X"}
}

func (p *Server) psqlStdinArgs(s domain.Server, db string) []string {
	return append(p.psqlBaseArgs(s, db), "-q", "-v", "ON_ERROR_STOP=1", "-f", "-")
}

func (p *Server) psqlQueryArgs(s domain.Server, db, sql string) []string {
	return append(p.psqlBaseArgs(s, db), "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", sql)
}

func (p *Server) psql(s domain.Server) (string, []string) {
	return p.tool(s, "psql", p.psqlStdinArgs(s, "postgres")...)
}

// basePsql runs psql for user-supplied SQL or dumps on a base without overriding
// search_path to pg_catalog,pg_temp, so unqualified object creation targets the
// database's default schema (such as public).
func (p *Server) basePsql(s domain.Server) (string, []string) {
	return p.envTool(s, "", "psql", p.psqlStdinArgs(s, "postgres")...)
}

func (p *Server) psqlQuery(ctx context.Context, s domain.Server, db, sql string) (string, error) {
	name, args := p.tool(s, "psql", p.psqlQueryArgs(s, db, sql)...)
	out, err := p.Run.Run(ctx, name, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (p *Server) psqlExecDB(ctx context.Context, s domain.Server, db, sql string) error {
	name, args := p.tool(s, "psql", p.psqlStdinArgs(s, db)...)
	if _, err := p.Run.RunInput(ctx, strings.NewReader(sql), name, args...); err != nil {
		return fmt.Errorf("database %s: %w", db, err)
	}
	return nil
}

func (p *Server) runPsql(ctx context.Context, s domain.Server, name string, args []string, in io.Reader) error {
	return p.runPsqlWith(ctx, p.Run, s, name, args, in)
}

// runUserPsql runs psql over text that is not db-branch's own, as the service
// user (ClientRun), never as the agent's user.
func (p *Server) runUserPsql(ctx context.Context, s domain.Server, name string, args []string, in io.Reader) error {
	if p.ClientRun == nil {
		return errors.New("postgres: no unprivileged runner for user SQL")
	}
	return p.runPsqlWith(ctx, p.ClientRun, s, name, args, in)
}

func (p *Server) runPsqlWith(ctx context.Context, run Runner, s domain.Server, name string, args []string, in io.Reader) error {
	if _, err := run.RunInput(ctx, in, name, args...); err != nil {
		return err
	}
	p.RecordExtensions(ctx, s)
	return nil
}

// Admin is the trusted local superuser over the instance's socket.
func (p *Server) Admin(s domain.Server) domain.AdminAccess {
	host := p.Bind
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return domain.AdminAccess{Engine: domain.Postgres, Host: host, Socket: p.sockDir(s), Port: s.Port, User: Superuser,
		BinDir: filepath.Join(p.RuntimeDir(s.Runtime), "bin"), LibDir: p.lib(s),
		Env: map[string]string{"PGOPTIONS": clientOptions}}
}

// maintExec runs db-branch's own maintenance SQL with pinned session options.
func (p *Server) maintExec(ctx context.Context, s domain.Server, sql string) error {
	name, args := p.psql(s)
	return p.runPsql(ctx, s, name, args, strings.NewReader(sql))
}

// Exec runs admin-supplied SQL on a base as the local superuser without forcing
// search_path to pg_catalog,pg_temp.
func (p *Server) Exec(ctx context.Context, s domain.Server, sql string) error {
	name, args := p.basePsql(s)
	return p.runUserPsql(ctx, s, name, args, strings.NewReader(sql))
}

// quotePGLiteral quotes s as a PostgreSQL string literal (matching libpq's
// PQescapeLiteral: standard '...' when there are no backslashes or line breaks,
// or E'...' with escaped backslashes and line breaks so it is safe regardless
// of standard_conforming_strings and never emits raw newlines to psql).
func quotePGLiteral(s string) string {
	if strings.ContainsAny(s, "\\\r\n") {
		return "E'" + strings.NewReplacer(`\`, `\\`, `'`, `''`, "\n", `\n`, "\r", `\r`).Replace(s) + "'"
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// quotePGIdent quotes s as a PostgreSQL double-quoted identifier.
func quotePGIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// dollarTag picks a PostgreSQL dollar-quote delimiter that does not occur in body.
func dollarTag(body string) string {
	tag := "$$"
	for i := 1; strings.Contains(body, tag); i++ {
		tag = fmt.Sprintf("$dbb%d$", i)
	}
	return tag
}

func validateUser(user string) error {
	if user == "" {
		return errors.New("postgres login user cannot be empty")
	}
	if strings.ContainsAny(user, "\x00\r\n") {
		return errors.New("postgres login user cannot contain NUL bytes or newlines")
	}
	return nil
}

// CreateUser makes the login for clients, or puts it right and resets its
// password. It is no superuser (a superuser can run programs on the node with
// COPY ... TO PROGRAM and read any file the server can): it is a member of
// OwnerRole, which owns the objects in the databases.
func (p *Server) CreateUser(ctx context.Context, s domain.Server, user, password string) error {
	if err := validateUser(user); err != nil {
		return err
	}
	if strings.ContainsRune(password, 0) {
		return errors.New("postgres password cannot contain NUL bytes")
	}
	uLit, uIdent := quotePGLiteral(user), quotePGIdent(user)
	pwLit := quotePGLiteral(password)
	oLit, oIdent := quotePGLiteral(OwnerRole), quotePGIdent(OwnerRole)
	body := fmt.Sprintf(`BEGIN
  IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[4]s) THEN
    CREATE ROLE %[5]s NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
  END IF;
  IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[1]s) THEN
    ALTER ROLE %[2]s WITH LOGIN NOSUPERUSER CREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %[3]s;
  ELSE
    CREATE ROLE %[2]s WITH LOGIN NOSUPERUSER CREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %[3]s;
  END IF;
END`, uLit, uIdent, pwLit, oLit, oIdent)
	tag := dollarTag(body)
	err := p.maintExec(ctx, s, fmt.Sprintf("DO %[1]s\n%[2]s\n%[1]s;\nGRANT %[3]s TO %[4]s;", tag, body, oIdent, uIdent))
	if err != nil {
		return err
	}
	return p.ownObjects(ctx, s)
}

// CreateTunnelUser ensures pg_hba hardening and creates a short-lived JIT tunnel
// login with NOCREATEDB, VALID UNTIL, and membership in OwnerRole and TunnelGroupRole.
func (p *Server) CreateTunnelUser(ctx context.Context, s domain.Server, user, password string, expiresAt time.Time) error {
	if err := validateUser(user); err != nil {
		return err
	}
	if user == Superuser || user == OwnerRole || user == TunnelGroupRole {
		return fmt.Errorf("postgres cannot use reserved role %q for tunnel", user)
	}
	if strings.ContainsRune(password, 0) {
		return errors.New("postgres password cannot contain NUL bytes")
	}
	if expiresAt.IsZero() {
		return errors.New("postgres tunnel user expiry is required")
	}
	hbaChanged, err := p.EnsureTunnelHBA(s)
	if err != nil {
		return err
	}
	if hbaChanged {
		if err := p.maintExec(ctx, s, "SELECT pg_reload_conf();"); err != nil {
			return err
		}
	}
	uLit, uIdent := quotePGLiteral(user), quotePGIdent(user)
	pwLit := quotePGLiteral(password)
	expLit := quotePGLiteral(expiresAt.UTC().Format("2006-01-02 15:04:05+00"))
	oLit, oIdent := quotePGLiteral(OwnerRole), quotePGIdent(OwnerRole)
	tLit, tIdent := quotePGLiteral(TunnelGroupRole), quotePGIdent(TunnelGroupRole)
	body := fmt.Sprintf(`BEGIN
  IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[5]s) THEN
    CREATE ROLE %[6]s NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
  END IF;
  IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[7]s) THEN
    CREATE ROLE %[8]s NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
  END IF;
  IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[1]s) THEN
    ALTER ROLE %[2]s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %[3]s VALID UNTIL %[4]s;
  ELSE
    CREATE ROLE %[2]s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %[3]s VALID UNTIL %[4]s;
  END IF;
END`, uLit, uIdent, pwLit, expLit, oLit, oIdent, tLit, tIdent)
	tag := dollarTag(body)
	if err := p.maintExec(ctx, s, fmt.Sprintf("DO %[1]s\n%[2]s\n%[1]s;\nGRANT %[3]s, %[4]s TO %[5]s;",
		tag, body, oIdent, tIdent, uIdent)); err != nil {
		return err
	}
	return p.ownObjects(ctx, s)
}

// TerminateUser closes all active sessions owned by user.
func (p *Server) TerminateUser(ctx context.Context, s domain.Server, user string) error {
	if err := validateUser(user); err != nil {
		return err
	}
	if user == Superuser || user == OwnerRole || user == TunnelGroupRole {
		return fmt.Errorf("postgres cannot terminate reserved role %q", user)
	}
	return p.maintExec(ctx, s, fmt.Sprintf(
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = %s AND pid <> pg_backend_pid();",
		quotePGLiteral(user)))
}

// ActiveClientConnections counts external client backend sessions in
// pg_stat_activity, excluding db-branch management connections ('postgres'),
// replication workers, and internal background processes.
func (p *Server) ActiveClientConnections(ctx context.Context, s domain.Server) (int, error) {
	q := "SELECT COUNT(*) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND backend_type = 'client backend' AND COALESCE(usename, '') <> 'postgres'"
	raw, err := p.psqlQuery(ctx, s, "postgres", q)
	if err != nil {
		return 0, err
	}
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("parse active connection count %q: %w", raw, err)
	}
	return n, nil
}

// DropUsersByPrefix terminates and drops all roles whose name starts with prefix
// unless present in activeUsers. Uses left(rolname, N) to avoid LIKE wildcard ambiguity.
func (p *Server) DropUsersByPrefix(ctx context.Context, s domain.Server, prefix string, activeUsers map[string]bool) error {
	if err := validateUser(prefix); err != nil {
		return err
	}
	q := fmt.Sprintf("SELECT encode(convert_to(rolname, 'UTF8'), 'hex') FROM pg_catalog.pg_roles WHERE left(rolname, %d) = %s",
		len([]rune(prefix)), quotePGLiteral(prefix))
	out, err := p.psqlQuery(ctx, s, "postgres", q)
	if err != nil {
		return err
	}
	var errs []error
	for _, line := range strings.Split(out, "\n") {
		h := strings.TrimSpace(line)
		if h == "" {
			continue
		}
		raw, err := hex.DecodeString(h)
		if err != nil {
			continue
		}
		role := string(raw)
		if role == Superuser || role == OwnerRole || role == TunnelGroupRole || activeUsers[role] {
			continue
		}
		if err := p.TerminateUser(ctx, s, role); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := p.DropUser(ctx, s, role); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DropUser removes an inherited branch login role from a cloned server after
// transferring any remaining owned objects to OwnerRole and revoking grants, so
// the parent's credentials cannot reach a forked child.
func (p *Server) DropUser(ctx context.Context, s domain.Server, user string) error {
	if err := validateUser(user); err != nil {
		return err
	}
	if user == Superuser || user == OwnerRole || user == TunnelGroupRole {
		return fmt.Errorf("postgres cannot drop reserved role %q", user)
	}
	uLit, uIdent := quotePGLiteral(user), quotePGIdent(user)
	oLit, oIdent := quotePGLiteral(OwnerRole), quotePGIdent(OwnerRole)
	tLit, tIdent := quotePGLiteral(TunnelGroupRole), quotePGIdent(TunnelGroupRole)
	dbs, err := p.databases(ctx, s)
	if err != nil {
		return err
	}
	dbBody := fmt.Sprintf(`BEGIN
  IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[1]s) THEN
    IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[3]s) THEN
      REASSIGN OWNED BY %[2]s TO %[4]s;
    END IF;
    DROP OWNED BY %[2]s;
  END IF;
END`, uLit, uIdent, oLit, oIdent)
	dbSQL := fmt.Sprintf("DO %[1]s\n%[2]s\n%[1]s;", dollarTag(dbBody), dbBody)
	for _, db := range dbs {
		if err := p.psqlExecDB(ctx, s, db, dbSQL); err != nil {
			return err
		}
	}
	dropBody := fmt.Sprintf(`BEGIN
  IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[1]s) THEN
    IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[3]s) THEN
      REVOKE %[4]s FROM %[2]s;
    END IF;
    IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %[5]s) THEN
      REVOKE %[6]s FROM %[2]s;
    END IF;
    DROP ROLE %[2]s;
  END IF;
END`, uLit, uIdent, oLit, oIdent, tLit, tIdent)
	return p.maintExec(ctx, s, fmt.Sprintf("DO %[1]s\n%[2]s\n%[1]s;", dollarTag(dropBody), dropBody))
}

// Load streams a SQL dump (plain or .gz) into psql.
func (p *Server) Load(ctx context.Context, s domain.Server, dumpPath string) error {
	return fsutil.WithDumpReader(dumpPath, func(in io.Reader) error {
		name, args := p.basePsql(s)
		return p.runUserPsql(ctx, s, name, args, in)
	})
}

// Remove stops the unit and deletes the instance configuration.
func (p *Server) Remove(ctx context.Context, s domain.Server) error {
	p.sysUnit(s).Remove(ctx)
	return os.RemoveAll(p.dir(s))
}

// UpdateStats runs VACUUM (FREEZE, ANALYZE) on every database: statistics
// for the planner, and rows marked visible and frozen so that branches do not
// rewrite every page they read to set hint bits.
func (p *Server) UpdateStats(ctx context.Context, s domain.Server) error {
	// The snapshot this is for carries the objects owned by OwnerRole, so a
	// branch's login finds them in order at once.
	if err := p.maintExec(ctx, s, `DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = 'db_branch_owner') THEN
    CREATE ROLE db_branch_owner NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
  END IF;
END $$;`); err != nil {
		return err
	}
	if err := p.ownObjects(ctx, s); err != nil {
		return err
	}
	p.RecordExtensions(ctx, s)
	name, args := p.tool(s, "vacuumdb", "-h", p.sockDir(s), "-p", fmt.Sprint(s.Port), "-U", Superuser, "--all", "--freeze", "--analyze", "--quiet")
	_, err := p.Run.Run(ctx, name, args...)
	return err
}
