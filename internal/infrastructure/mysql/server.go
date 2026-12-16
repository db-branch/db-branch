package mysql

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/db-branch/db-branch/internal/infrastructure/fsutil"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/retry"
)

// Runner runs external commands, optionally feeding stdin and extra environment.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	RunInput(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error)
	RunInputEnv(ctx context.Context, env []string, in io.Reader, name string, args ...string) ([]byte, error)
}

// Server runs mysqld instances as instances of the db-branch-mysqld@.service
// systemd template, so they outlive agent restarts and log to journald.
type Server struct {
	Run Runner
	// ClientRun runs the mysql client that is fed text an administrator or an
	// outside source wrote (Exec, Load): the client runs the commands in its
	// input, so it must not be root. Production sets execx.AsUser of the
	// service user. When nil those calls fail instead of running as the agent.
	ClientRun Runner
	// RuntimeDir returns the unpacked runtime for a version.
	RuntimeDir func(domain.RuntimeRef) string
	// StateRoot holds per-instance my.cnf, env and error.log (outside the dataset,
	// so logs are not cloned into branches).
	StateRoot string
	// RunRoot holds per-instance sockets and pid files (RuntimeDirectory of the unit).
	RunRoot string
	// Bind is the address mysqld listens on.
	Bind string
	// Chown hands a path to the unprivileged service user. Optional.
	Chown func(path string) error
	// ChownConfig makes a path root's, readable by the service user's group
	// (root:db-branch). The instance directory, my.cnf and env go through it:
	// the service user must not be able to rewrite what its unit starts from.
	// Optional.
	ChownConfig func(path string) error
	// CheckOwner fails with domain.ErrOwnership when path does not belong to
	// the user the server runs as. Optional.
	CheckOwner func(path string) error

	StartTimeout time.Duration
	PollInterval time.Duration
	// UpgradeTimeout is how long a start may take when the server upgrades
	// its data dictionary (default 15 minutes).
	UpgradeTimeout time.Duration

	optCache *optionCache
}

type optionCache struct {
	mu    sync.Mutex
	byBin map[string]map[string]bool
}

var initOptCacheMu sync.Mutex

func (m *Server) getOptCache() *optionCache {
	initOptCacheMu.Lock()
	defer initOptCacheMu.Unlock()
	if m.optCache == nil {
		m.optCache = &optionCache{byBin: map[string]map[string]bool{}}
	}
	return m.optCache
}

var (
	_ domain.DBServer             = (*Server)(nil)
	_ domain.CloneHistoryResetter = (*Server)(nil)
	_ domain.CloneUserCleaner     = (*Server)(nil)
	_ domain.TunnelUserCleaner    = (*Server)(nil)
	_ domain.ConfigValidator      = (*Server)(nil)
	_ domain.ConfigInspector      = (*Server)(nil)
	_ domain.ConnectionCounter    = (*Server)(nil)
)

func (m *Server) dir(s domain.Server) string          { return filepath.Join(m.StateRoot, s.ID) }
func (m *Server) cnf(s domain.Server) string          { return filepath.Join(m.dir(s), "my.cnf") }
func (m *Server) logDir(s domain.Server) string       { return filepath.Join(m.dir(s), "log") }
func (m *Server) legacyErrLog(s domain.Server) string { return filepath.Join(m.dir(s), "error.log") }
func (m *Server) errLog(s domain.Server) string       { return filepath.Join(m.logDir(s), "error.log") }
func (m *Server) socket(s domain.Server) string {
	return filepath.Join(m.RunRoot, s.ID, "mysqld.sock")
}
func isMariaDB(s domain.Server) bool {
	return s.Runtime.Engine == domain.MariaDB
}

var (
	mysqlDataMarkers   = []string{"mysql.ibd", "#innodb_redo", "auto.cnf", filepath.Join("mysql", "user.MYD")}
	mariadbDataMarkers = []string{"aria_log_control", "mariadb_upgrade_info", filepath.Join("mysql", "global_priv.frm"), filepath.Join("mysql", "global_priv.MAD")}
)

func firstExistingMarker(dir string, relPaths []string) (string, error) {
	for _, rel := range relPaths {
		_, err := os.Stat(filepath.Join(dir, rel))
		if err == nil {
			return rel, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}

func checkDataDirEngine(s domain.Server) error {
	if s.DataDir == "" {
		return nil
	}
	opposingMarkers := mariadbDataMarkers
	opposingEngine := "MariaDB"
	if isMariaDB(s) {
		opposingMarkers = mysqlDataMarkers
		opposingEngine = "MySQL"
	}
	if m, err := firstExistingMarker(s.DataDir, opposingMarkers); err != nil {
		return err
	} else if m != "" {
		return fmt.Errorf("refusing to run %s on %s data directory %s (found %s)", s.Runtime, opposingEngine, s.DataDir, m)
	}
	infoData, err := os.ReadFile(filepath.Join(s.DataDir, "mysql_upgrade_info"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	// MariaDB <= 10.11 writes "<ver>-MariaDB" into mysql_upgrade_info; non-MariaDB contents indicate MySQL.
	info := strings.TrimSpace(string(infoData))
	if info == "" {
		return nil
	}
	if strings.Contains(info, "MariaDB") != isMariaDB(s) {
		return fmt.Errorf("refusing to run %s on %s data directory %s (found mysql_upgrade_info)", s.Runtime, opposingEngine, s.DataDir)
	}
	return nil
}

func (m *Server) secureDir(s domain.Server) string {
	return filepath.Join(m.dir(s), "secure")
}

func (m *Server) bin(s domain.Server, name string) string {
	if isMariaDB(s) {
		switch name {
		case "mysqld":
			name = "mariadbd"
		case "mysql":
			name = "mariadb"
		case "mysqladmin":
			name = "mariadb-admin"
		case "mysqlcheck":
			name = "mariadb-check"
		case "mysql_upgrade":
			name = "mariadb-upgrade"
		}
	}
	return filepath.Join(m.RuntimeDir(s.Runtime), "bin", name)
}
func unit(s domain.Server) string { return "db-branch-mysqld@" + s.ID + ".service" }

func (m *Server) writeConfig(s domain.Server) error {
	if err := checkDataDirEngine(s); err != nil {
		return err
	}
	// The service user must traverse StateRoot to reach its own instance directory.
	if err := os.MkdirAll(m.StateRoot, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(m.StateRoot, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(m.dir(s), 0o750); err != nil {
		return err
	}
	// The directory first: from then on the service user cannot swap the files
	// below for links while root writes them.
	if err := m.chownConfig(m.dir(s)); err != nil {
		return err
	}
	if isMariaDB(s) {
		// 0o750 owned by root:db-branch keeps secure_file_priv readable only to
		// the service user and not writable by mariadbd.
		if err := os.MkdirAll(m.secureDir(s), 0o750); err != nil {
			return err
		}
		if err := m.chownConfig(m.secureDir(s)); err != nil {
			return err
		}
	}
	cnf, _, warnings := m.buildConfig(s)
	if len(warnings) > 0 && s.OnConfigWarnings != nil {
		s.OnConfigWarnings(warnings)
	}
	if err := fsutil.WriteFresh(m.cnf(s), []byte(cnf), 0o640); err != nil {
		return err
	}
	env := "MYSQLD=" + m.bin(s, "mysqld") + "\n"
	envFile := filepath.Join(m.dir(s), "env")
	if err := fsutil.WriteFresh(envFile, []byte(env), 0o640); err != nil {
		return err
	}
	if err := m.chownConfig(m.cnf(s), envFile); err != nil {
		return err
	}
	// The server writes its error log here; the directory above is not its own.
	if info, err := os.Lstat(m.logDir(s)); err == nil && !info.IsDir() {
		_ = os.Remove(m.logDir(s)) // a link put there to be followed by a chown (MkdirAll fails if it stays)
	}
	if err := os.MkdirAll(m.logDir(s), 0o750); err != nil {
		return err
	}
	if info, err := os.Lstat(m.errLog(s)); err == nil && !info.Mode().IsRegular() {
		_ = os.Remove(m.errLog(s)) // a link: root's mysqld may open it
	}
	old := m.legacyErrLog(s)
	if _, err := os.Stat(old); err == nil {
		if _, err := os.Lstat(m.errLog(s)); err != nil {
			_ = os.Rename(old, m.errLog(s)) // best effort: an earlier layout kept it beside my.cnf
		}
	}
	return m.chown(m.logDir(s))
}

func (m *Server) chownConfig(paths ...string) error {
	if m.ChownConfig == nil {
		return nil
	}
	for _, p := range paths {
		if err := m.ChownConfig(p); err != nil {
			return err
		}
	}
	return nil
}

// config renders the instance's my.cnf for the server's runtime. Options the
// runtime no longer knows are dropped or renamed (notes says which).
func (m *Server) config(s domain.Server) (cnf string, notes []string) {
	cnf, _, notes = m.buildConfig(s)
	return cnf, notes
}

// InspectConfig renders the layered configuration entries and warnings for s.
func (m *Server) InspectConfig(_ context.Context, s domain.Server) domain.EffectiveConfig {
	_, entries, warnings := m.buildConfig(s)
	return domain.EffectiveConfig{
		Entries:  domain.MergeEffectiveEntries(s.Runtime.Engine, entries),
		Warnings: warnings,
	}
}

func (m *Server) buildConfig(s domain.Server) (cnf string, entries []domain.ConfigEntry, warnings []string) {
	fixed := m.fixedConfigEntries(s)
	profile := m.profileConfigEntries(s)
	layered := domain.LayerConfigOverrides(s.Runtime.Engine, s.EngineConfig, s.BaseConfig, s.Extra)
	warnings = append(warnings, layered.Warnings...)
	over := layered.Entries
	if !isMariaDB(s) {
		var notes []string
		over, notes = adaptConfigEntries(domain.MySQLSeries(s.Runtime.Version), over)
		warnings = append(warnings, notes...)
	}
	entries = append(entries, fixed...)
	entries = append(entries, profile...)
	entries = append(entries, over...)
	lines := []string{
		"# Written by db-branch. Changes are overwritten.",
		"[mysqld]",
	}
	for _, e := range entries {
		lines = append(lines, e.Line)
	}
	return strings.Join(append(lines, ""), "\n"), entries, warnings
}

func (m *Server) fixedConfigEntries(s domain.Server) []domain.ConfigEntry {
	securePriv := "secure_file_priv=NULL"
	if isMariaDB(s) {
		// MariaDB interprets "NULL" literally as a directory path and exits.
		securePriv = "secure_file_priv=" + m.secureDir(s)
	}
	raw := []string{
		"basedir=" + m.RuntimeDir(s.Runtime),
		"datadir=" + s.DataDir,
		fmt.Sprintf("port=%d", s.Port),
		"bind-address=" + m.Bind,
		"socket=" + m.socket(s),
		"pid-file=" + filepath.Join(m.RunRoot, s.ID, "mysqld.pid"),
		"log-error=" + m.errLog(s),
		"skip-name-resolve",
		securePriv,
		"local_infile=OFF",
		fmt.Sprintf("innodb_buffer_pool_size=%dM", s.MemoryMB),
		"innodb_doublewrite=OFF",
		"innodb_flush_neighbors=0",
	}
	if s.Maintenance {
		raw = append(raw, "skip-networking")
	}
	if !isMariaDB(s) {
		series := domain.MySQLSeries(s.Runtime.Version)
		if seriesAtLeast(series, "8.0") {
			raw = append(raw, "mysqlx=OFF")
		}
		if partialRevokes(s.Runtime.Version) {
			raw = append(raw, "partial_revokes=ON")
		}
		if s.LegacyAuth && series == "8.4" {
			raw = append(raw, "mysql_native_password=ON")
		}
	}
	return rawLinesToEntries(raw, domain.ConfigLayerFixed)
}

func (m *Server) profileConfigEntries(s domain.Server) []domain.ConfigEntry {
	raw := []string{perfSchemaLine(s.PerformanceSchema)}
	if s.MySQLProfile != domain.MySQLProfileStandard {
		raw = append(raw, lightConfigLines(s, domain.MySQLSeries(s.Runtime.Version))...)
	}
	return rawLinesToEntries(raw, domain.ConfigLayerProfile)
}

func rawLinesToEntries(lines []string, layer string) []domain.ConfigEntry {
	entries := make([]domain.ConfigEntry, 0, len(lines))
	for _, l := range lines {
		k, v, hasEq := strings.Cut(l, "=")
		val := ""
		if hasEq {
			val = v
		}
		entries = append(entries, domain.ConfigEntry{
			Key:   domain.CanonicalMySQLKey(k),
			Value: val,
			Line:  l,
			Layer: layer,
		})
	}
	return entries
}

// ValidateConfig checks whether s's configuration is accepted by the target
// mysqld/mariadbd binary without starting a server.
func (m *Server) ValidateConfig(ctx context.Context, s domain.Server) error {
	tmpDir, err := os.MkdirTemp("", "dbb-mysql-validate-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	_ = os.Chmod(tmpDir, 0o755)
	checkSpec := s
	checkSpec.ID = "validate"
	checkSpec.DataDir = tmpDir
	if checkSpec.Port == 0 {
		checkSpec.Port = 3306
	}
	if checkSpec.MemoryMB == 0 {
		checkSpec.MemoryMB = 128
	}
	cnf, entries, _ := m.buildConfig(checkSpec)
	if err := m.validateExactOptions(ctx, checkSpec); err != nil {
		return err
	}
	var kept []string
	for _, l := range strings.Split(cnf, "\n") {
		switch {
		case strings.HasPrefix(l, "log-error="):
			// Skip log-error so validation writes no log file into StateRoot.
		case strings.HasPrefix(l, "secure_file_priv=") && isMariaDB(checkSpec):
			kept = append(kept, "secure_file_priv="+tmpDir)
		default:
			kept = append(kept, l)
		}
	}
	file := filepath.Join(tmpDir, "my.cnf")
	if err := os.WriteFile(file, []byte(strings.Join(kept, "\n")), 0o644); err != nil {
		return err
	}
	args := m.validateConfigArgs(checkSpec, file)
	if out, err := m.Run.Run(ctx, m.bin(checkSpec, "mysqld"), args...); err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		baseErr := fmt.Errorf("%w: %s", domain.ErrInvalidConfigOverride, detail)
		return domain.FormatConfigFailureError(entries, baseErr)
	}
	return nil
}

func (m *Server) validateConfigArgs(s domain.Server, file string) []string {
	if isMariaDB(s) || !seriesAtLeast(domain.MySQLSeries(s.Runtime.Version), "8.0") {
		return []string{"--defaults-file=" + file, "--user=db-branch", "--help", "--verbose"}
	}
	return []string{"--defaults-file=" + file, "--validate-config", "--user=db-branch"}
}

var (
	mysqlHelpOptionRE = regexp.MustCompile(`^\s+(?:-[a-zA-Z0-9?],\s+)?--([a-zA-Z][a-zA-Z0-9_-]*)`)
	mysqlHelpVarRE    = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9_-]+)(?:\s{2,}|\t)`)
)

func (m *Server) validateExactOptions(ctx context.Context, s domain.Server) error {
	pre := domain.LayerConfigOverrides(s.Runtime.Engine, s.EngineConfig, s.BaseConfig, nil).Entries
	if len(pre) == 0 || m.Run == nil {
		return nil
	}
	known, err := m.knownOptions(ctx, s)
	if err != nil {
		return fmt.Errorf("%w: %v", domain.ErrInvalidConfigOverride, err)
	}
	adapted := pre
	if !isMariaDB(s) {
		adapted, _ = adaptConfigEntries(domain.MySQLSeries(s.Runtime.Version), pre)
	}
	type layerLine struct {
		layer string
		line  int
	}
	adaptedByPos := make(map[layerLine][]string, len(adapted))
	for _, ae := range adapted {
		k := layerLine{layer: ae.Layer, line: ae.LineNum}
		adaptedByPos[k] = append(adaptedByPos[k], ae.Key)
	}
	for _, e := range pre {
		candidates := []string{e.Key, stripMySQLTogglePrefixLocal(e.Key)}
		for _, ak := range adaptedByPos[layerLine{layer: e.Layer, line: e.LineNum}] {
			candidates = append(candidates, ak, stripMySQLTogglePrefixLocal(ak))
		}
		if !anyKnownOption(known, candidates) {
			return fmt.Errorf("config override error in %s layer (line %d: %s): %w: unknown or abbreviated option %q",
				e.Layer, e.LineNum, e.Line, domain.ErrInvalidConfigOverride, e.Key)
		}
	}
	return nil
}

func anyKnownOption(known map[string]bool, candidates []string) bool {
	for _, c := range candidates {
		if known[c] {
			return true
		}
	}
	return false
}

func stripMySQLTogglePrefixLocal(k string) string {
	for _, p := range []string{"skip_", "disable_", "enable_"} {
		if strings.HasPrefix(k, p) {
			return strings.TrimPrefix(k, p)
		}
	}
	return k
}

func (m *Server) knownOptions(ctx context.Context, s domain.Server) (map[string]bool, error) {
	binPath := m.bin(s, "mysqld")
	cache := m.getOptCache()
	cache.mu.Lock()
	cached, ok := cache.byBin[binPath]
	cache.mu.Unlock()
	if ok {
		return cached, nil
	}

	out, err := m.Run.Run(ctx, binPath, "--no-defaults", "--user=db-branch", "--help", "--verbose")
	if err != nil {
		return nil, fmt.Errorf("list %s options: %w", filepath.Base(binPath), err)
	}
	opts := parseMySQLHelpOptions(string(out))
	if len(opts) == 0 {
		return nil, fmt.Errorf("no options parsed from %s --help --verbose", filepath.Base(binPath))
	}
	cache.mu.Lock()
	cache.byBin[binPath] = opts
	cache.mu.Unlock()
	return opts, nil
}

func parseMySQLHelpOptions(out string) map[string]bool {
	opts := map[string]bool{}
	inVars := false
	for _, line := range strings.Split(out, "\n") {
		if m := mysqlHelpOptionRE.FindStringSubmatch(line); len(m) == 2 {
			opts[domain.CanonicalMySQLKey(m[1])] = true
			continue
		}
		if strings.HasPrefix(line, "---") && strings.Contains(line, "----") {
			inVars = true
			continue
		}
		if inVars {
			if m := mysqlHelpVarRE.FindStringSubmatch(line); len(m) == 2 {
				opts[domain.CanonicalMySQLKey(m[1])] = true
			}
		}
	}
	return opts
}

func perfSchemaLine(on bool) string {
	if on {
		return "performance_schema=ON"
	}
	return "performance_schema=OFF"
}

// lightConfigLines returns the my.cnf settings that reduce per-branch memory
// footprint under the "light" profile while preserving innodb_buffer_pool_size.
func lightConfigLines(s domain.Server, series string) []string {
	lines := []string{
		"innodb_log_buffer_size=16M",
		"key_buffer_size=1M",
		"table_open_cache=400",
		"table_definition_cache=400",
		"thread_cache_size=8",
	}
	if isMariaDB(s) {
		lines = append(lines, "aria_pagecache_buffer_size=8M")
		return lines
	}
	if seriesAtLeast(series, "5.7") && s.MemoryMB > 0 && s.MemoryMB < 128 {
		// MySQL 5.7+ rounds innodb_buffer_pool_size up to a multiple of chunk_size (default 128M).
		lines = append(lines, fmt.Sprintf("innodb_buffer_pool_chunk_size=%dM", s.MemoryMB))
	}
	return lines
}

func (m *Server) chown(paths ...string) error {
	if m.Chown == nil {
		return nil
	}
	for _, p := range paths {
		if err := m.Chown(p); err != nil {
			return err
		}
	}
	return nil
}

// Initialize creates an empty data directory with a passwordless root@localhost.
func (m *Server) Initialize(ctx context.Context, s domain.Server) error {
	if err := m.writeConfig(s); err != nil {
		return err
	}
	if err := m.chown(s.DataDir); err != nil {
		return err
	}
	if isMariaDB(s) {
		rt := m.RuntimeDir(s.Runtime)
		_, err := m.Run.Run(ctx, filepath.Join(rt, "scripts", "mariadb-install-db"),
			"--defaults-file="+m.cnf(s), "--basedir="+rt, "--datadir="+s.DataDir,
			"--user=db-branch", "--skip-name-resolve", "--skip-test-db",
			"--auth-root-authentication-method=normal")
		return err
	}
	if !seriesAtLeast(domain.MySQLSeries(s.Runtime.Version), "5.7") {
		// 5.6 has no --initialize-insecure: its script builds the data directory. Without
		// --skip-name-resolve it would also add accounts for the host name.
		rt := m.RuntimeDir(s.Runtime)
		_, err := m.Run.Run(ctx, filepath.Join(rt, "scripts", "mysql_install_db"), "--defaults-file="+m.cnf(s), "--basedir="+rt, "--datadir="+s.DataDir, "--user=db-branch", "--skip-name-resolve")
		return err
	}
	_, err := m.Run.Run(ctx, m.bin(s, "mysqld"), "--defaults-file="+m.cnf(s), "--initialize-insecure", "--user=db-branch")
	return err
}

// PrepareClone drops the cloned server identity so every branch gets its own
// server UUID, and removes any stale error.log from a previous dataset so
// verifyShutdown cannot mistake an older shutdown line for this dataset's state.
func (m *Server) PrepareClone(_ context.Context, s domain.Server) error {
	if err := checkDataDirEngine(s); err != nil {
		return err
	}
	stale, _ := filepath.Glob(filepath.Join(s.DataDir, "*.pid"))
	for _, p := range append(stale, filepath.Join(s.DataDir, "auto.cnf"), m.errLog(s), m.legacyErrLog(s)) {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return m.writeConfig(s)
}

// Start starts the unit and waits until mysqld answers on its socket.
func (m *Server) Start(ctx context.Context, s domain.Server) error {
	return m.start(ctx, s, m.StartTimeout)
}

func (m *Server) start(ctx context.Context, s domain.Server, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("start %s: %w", s.ID, err)
	}
	if m.CheckOwner != nil {
		if err := m.CheckOwner(s.DataDir); err != nil {
			return err
		}
	}
	if err := m.writeConfig(s); err != nil {
		return err
	}
	offset := m.logSize(s)
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := m.Run.Run(waitCtx, "systemctl", "start", unit(s)); err != nil {
		if ctx.Err() != nil || waitCtx.Err() != nil {
			return m.abortStart(ctx, s, offset, timeout)
		}
		return fmt.Errorf("start %s: %w", s.ID, err)
	}
	for {
		if _, err := m.Run.Run(waitCtx, m.bin(s, "mysqladmin"), "--socket="+m.socket(s), "-uroot", "ping"); err == nil {
			return nil
		}
		if ctx.Err() != nil || waitCtx.Err() != nil {
			return m.abortStart(ctx, s, offset, timeout)
		}
		if m.exited(waitCtx, s) {
			logCtx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			out := m.startOutput(logCtx, s, offset, 2048)
			lcancel()
			err := domain.StartFailure(s.ID, out)
			if s.EngineConfig != "" || s.BaseConfig != "" {
				_, entries, _ := m.buildConfig(s)
				err = domain.FormatConfigFailureError(entries, err)
			}
			return err
		}
		if err := retry.Sleep(waitCtx, m.PollInterval); err != nil {
			return m.abortStart(ctx, s, offset, timeout)
		}
	}
}

func (m *Server) abortStart(ctx context.Context, s domain.Server, offset int64, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		m.stopAborted(ctx, s)
		return fmt.Errorf("start %s: %w", s.ID, err)
	}
	logCtx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	out := m.startOutput(logCtx, s, offset, 2048)
	lcancel()
	m.stopAborted(ctx, s)
	return fmt.Errorf("%s did not become ready within %s: %s", s.ID, timeout, out)
}

func (m *Server) runTimeout(base context.Context, d time.Duration, name string, args ...string) error {
	c, cancel := context.WithTimeout(base, d)
	defer cancel()
	_, err := m.Run.Run(c, name, args...)
	return err
}

// stopAborted stops a unit whose start was cancelled or timed out, using a
// fresh context per command so one slow stop cannot starve SIGKILL/reset-failed.
func (m *Server) stopAborted(ctx context.Context, s domain.Server) {
	base := context.WithoutCancel(ctx)
	if err := m.runTimeout(base, 30*time.Second, "systemctl", "stop", unit(s)); err != nil {
		_ = m.runTimeout(base, 10*time.Second, "systemctl", "kill", "--signal=SIGKILL", unit(s))
		_ = m.runTimeout(base, 10*time.Second, "systemctl", "stop", unit(s))
	}
	_ = m.runTimeout(base, 10*time.Second, "systemctl", "reset-failed", unit(s))
}

func (m *Server) activeState(ctx context.Context, s domain.Server) (string, error) {
	out, err := m.Run.Run(ctx, "systemctl", "show", "--property=ActiveState", "--value", unit(s))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// exited reports whether the unit has stopped for good (mysqld gave up), so
// there is nothing left to wait for.
func (m *Server) exited(ctx context.Context, s domain.Server) bool {
	// is-active exits non-zero for a stopped unit, and the runner then
	// returns no output; show prints the state whatever it is.
	st, err := m.activeState(ctx, s)
	return err == nil && (st == "failed" || st == "inactive")
}

// Running reports whether the unit is active.
func (m *Server) Running(ctx context.Context, s domain.Server) (bool, error) {
	out, _ := m.Run.Run(ctx, "systemctl", "is-active", unit(s))
	return strings.TrimSpace(string(out)) == "active", nil
}

// Stop stops the server. StopClean makes InnoDB finish purge and change-buffer
// merges first and then checks the shutdown really completed, so a snapshot
// taken afterwards needs no crash recovery when a branch starts from it.
func (m *Server) Stop(ctx context.Context, s domain.Server, mode domain.StopMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := m.activeState(ctx, s)
	if err != nil {
		return fmt.Errorf("check %s: %w", s.ID, err)
	}
	if state == "inactive" || state == "failed" {
		if mode == domain.StopImmediate {
			return nil
		}
		return m.verifyStopped(ctx, s)
	}
	if mode == domain.StopImmediate {
		_, _ = m.Run.Run(ctx, "systemctl", "kill", "--signal=SIGKILL", unit(s))
		_, _ = m.Run.Run(ctx, "systemctl", "stop", unit(s))
		_, _ = m.Run.Run(ctx, "systemctl", "reset-failed", unit(s))
		return nil
	}
	if err := m.Exec(ctx, s, "SET GLOBAL innodb_fast_shutdown = 0"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	offset := m.logSize(s)
	if _, err := m.Run.Run(ctx, "systemctl", "stop", unit(s)); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("stop %s: %w", s.ID, ctx.Err())
		}
		return fmt.Errorf("stop %s: %w", s.ID, err)
	}
	res, err := m.unitResult(ctx, s)
	if err != nil {
		return err
	}
	logged := m.tailLog(s, offset)
	if res != "success" || !strings.Contains(logged, "Shutdown complete") {
		return fmt.Errorf("%w: %s (result=%s): %s", domain.ErrUncleanShutdown, s.ID, res, logged)
	}
	return nil
}

func (m *Server) unitResult(ctx context.Context, s domain.Server) (string, error) {
	result, err := m.Run.Run(ctx, "systemctl", "show", "--property=Result", "--value", unit(s))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("check %s shutdown result: %w", s.ID, err)
	}
	return strings.TrimSpace(string(result)), nil
}

// verifyStopped confirms an already-stopped unit finished a clean shutdown.
func (m *Server) verifyStopped(ctx context.Context, s domain.Server) error {
	res, err := m.unitResult(ctx, s)
	if err != nil {
		return err
	}
	if res != "success" {
		return fmt.Errorf("%w: %s (result=%s): %s", domain.ErrUncleanShutdown, s.ID, res, m.tailLog(s, 0))
	}
	return m.verifyShutdown(ctx, s)
}

// localHost is how this node reaches a server listening on bind.
func localHost(bind string) string {
	if bind == "" || bind == "0.0.0.0" || bind == "::" {
		return "127.0.0.1"
	}
	return bind
}

// Admin is root over the instance's socket.
func (m *Server) Admin(s domain.Server) domain.AdminAccess {
	rt := m.RuntimeDir(s.Runtime)
	engine := s.Runtime.Engine
	if engine == "" {
		engine = domain.MySQL
	}
	return domain.AdminAccess{Engine: engine, Host: localHost(m.Bind), Socket: m.socket(s), Port: s.Port, User: "root",
		BinDir: filepath.Join(rt, "bin"), LibDir: filepath.Join(rt, "lib")}
}

// Exec runs sql as root over the local socket, passing the SQL on stdin so
// passwords or large statements never appear on the command line or in errors.
func (m *Server) Exec(ctx context.Context, s domain.Server, sql string) error {
	return m.runUserSQL(ctx, s, strings.NewReader(sql))
}

// runUserSQL feeds in to the mysql client as the service user (ClientRun), never
// as the agent's user.
func (m *Server) runUserSQL(ctx context.Context, s domain.Server, in io.Reader) error {
	if m.ClientRun == nil {
		return errors.New("mysql: no unprivileged runner for user SQL")
	}
	_, err := m.ClientRun.RunInput(ctx, in, m.bin(s, "mysql"), "--socket="+m.socket(s), "-uroot", "--batch")
	return err
}

// execNoBinlog runs agent management SQL as root in a fresh mysql CLI session
// (via Exec) with sql_log_bin = 0 so internal account/privilege housekeeping is
// not recorded in the branch binlog.
func (m *Server) execNoBinlog(ctx context.Context, s domain.Server, sql string) error {
	return m.Exec(ctx, s, "SET SESSION sql_log_bin = 0; "+sql)
}

// allowBackslashEscapes resets NO_BACKSLASH_ESCAPES on the session before
// running SQL built with quoteMySQL, so server sql_mode overrides in my.cnf
// cannot corrupt escaped literals.
const allowBackslashEscapes = "SET SESSION sql_mode = REPLACE(@@SESSION.sql_mode, 'NO_BACKSLASH_ESCAPES', ''); "

var mysqlLiteralReplacer = strings.NewReplacer(
	`\`, `\\`,
	`'`, `''`,
	"\x00", `\0`,
	"\n", `\n`,
	"\r", `\r`,
	"\x1a", `\Z`,
)

// quoteMySQL quotes s as a MySQL single-quoted string literal.
func quoteMySQL(s string) string {
	return "'" + mysqlLiteralReplacer.Replace(s) + "'"
}

func validateLogin(user, password string) error {
	if user == "" {
		return errors.New("mysql login user cannot be empty")
	}
	if strings.ContainsRune(user, 0) || strings.ContainsRune(password, 0) {
		return errors.New("mysql login and password cannot contain NUL bytes")
	}
	return nil
}

// clientPrivileges is what a branch login may do: read and change the data
// and the objects in it. Not FILE (read and write files as the server's OS
// user), SUPER, SHUTDOWN, RELOAD, PROCESS, CREATE USER, the replication
// privileges, or GRANT OPTION.
const clientPrivileges = "SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, REFERENCES, INDEX, ALTER, " +
	"CREATE TEMPORARY TABLES, LOCK TABLES, EXECUTE, CREATE VIEW, SHOW VIEW, CREATE ROUTINE, ALTER ROUTINE, EVENT, TRIGGER"

func validateHost(host string) error {
	if host == "" {
		return errors.New("mysql login host cannot be empty")
	}
	if strings.ContainsRune(host, 0) {
		return errors.New("mysql login host cannot contain NUL bytes")
	}
	return nil
}

// CreateUser makes a client account that may connect from anywhere with
// clientPrivileges, syncs its password, and takes back any extra privileges
// an older branch account may have had.
func (m *Server) CreateUser(ctx context.Context, s domain.Server, user, password string) error {
	return m.CreateUserForHost(ctx, s, user, password, "%")
}

// CreateUserForHost creates a client account scoped to host (e.g. "127.0.0.1")
// without writing credentials or grants to the binary log.
func (m *Server) CreateUserForHost(ctx context.Context, s domain.Server, user, password, host string) error {
	if err := validateLogin(user, password); err != nil {
		return err
	}
	if err := validateHost(host); err != nil {
		return err
	}
	var schemas []string
	if isMariaDB(s) {
		var err error
		if schemas, err = m.existingSchemas(ctx, s); err != nil {
			return err
		}
	}
	if err := m.createUserForHost(ctx, s, user, password, host, schemas); err != nil {
		return err
	}
	if isMariaDB(s) || !partialRevokes(s.Runtime.Version) {
		return nil
	}
	// INSERT on the mysql schema is enough to CREATE USER, and with UPDATE on it a login
	// could rewrite the grant tables: the login gets nothing in that schema.
	if err := m.Exec(ctx, s, "SET GLOBAL partial_revokes = ON"); err != nil {
		return err
	}
	return m.execNoBinlog(ctx, s, fmt.Sprintf(allowBackslashEscapes+"REVOKE %s ON mysql.* FROM %s@%s",
		clientPrivileges, quoteMySQL(user), quoteMySQL(host)))
}

// partialRevokes says whether the runtime can take a privilege away on one
// schema while it is granted on all (MySQL 8.0.16 and later).
func partialRevokes(version string) bool {
	series := domain.MySQLSeries(version)
	if !seriesAtLeast(series, "8.0") {
		return false
	}
	if series != "8.0" {
		return true
	}
	base, _, _ := strings.Cut(version, "-")
	parts := strings.Split(base, ".")
	if len(parts) < 3 {
		return false
	}
	patch, err := strconv.Atoi(parts[2])
	return err == nil && patch >= 16
}

func (m *Server) createUserForHost(ctx context.Context, s domain.Server, user, password, host string, schemas []string) error {
	u, pw, h := quoteMySQL(user), quoteMySQL(password), quoteMySQL(host)
	series := domain.MySQLSeries(s.Runtime.Version)
	if !isMariaDB(s) && !seriesAtLeast(series, "5.7") {
		// 5.6: no CREATE USER IF NOT EXISTS (GRANT ... IDENTIFIED BY makes the account), and the
		// install script left anonymous accounts and root for other hosts without a password.
		return m.execNoBinlog(ctx, s, fmt.Sprintf(allowBackslashEscapes+
			"DELETE FROM mysql.user WHERE User = '' OR (User = 'root' AND Host <> 'localhost'); FLUSH PRIVILEGES; "+
			"GRANT USAGE ON *.* TO %[1]s@%[4]s IDENTIFIED BY %[2]s; "+
			"REVOKE ALL PRIVILEGES, GRANT OPTION FROM %[1]s@%[4]s; "+
			"GRANT %[3]s ON *.* TO %[1]s@%[4]s", u, pw, clientPrivileges, h))
	}
	// On 8.4 without mysql_native_password and on 9.x, ALTER USER without a
	// plugin fails (Error 1524) if an existing account still uses the unloaded
	// plugin; switching to caching_sha2_password avoids that.
	alterAuth := "IDENTIFIED BY " + pw
	if isMariaDB(s) {
		// ProxySQL logs in to a branch by mysql_native_password only: say so
		// rather than rely on the series' default.
		alterAuth = "IDENTIFIED VIA mysql_native_password USING PASSWORD(" + pw + ")"
	}
	if !isMariaDB(s) && (seriesAtLeast(series, "9.0") || (series == "8.4" && !s.LegacyAuth)) {
		alterAuth = "IDENTIFIED WITH caching_sha2_password BY " + pw
	}
	grants := fmt.Sprintf("GRANT %s ON *.* TO %s@%s", clientPrivileges, u, h)
	if isMariaDB(s) {
		// No privileges ON *.*: see mariadb_grant.go.
		grants = fmt.Sprintf("GRANT USAGE ON *.* TO %s@%s", u, h) + mariaDBGrants(u, h, schemas)
	}
	return m.execNoBinlog(ctx, s, fmt.Sprintf(allowBackslashEscapes+
		"CREATE USER IF NOT EXISTS %[1]s@%[5]s IDENTIFIED BY %[2]s; "+
		"ALTER USER %[1]s@%[5]s %[3]s; "+
		"REVOKE ALL PRIVILEGES, GRANT OPTION FROM %[1]s@%[5]s; %[4]s", u, pw, alterAuth, grants, h))
}

// LoginPlugins lists the authentication plugins the accounts named user use
// (domain.LoginPluginReader). The proxy needs mysql_native_password.
func (m *Server) LoginPlugins(ctx context.Context, s domain.Server, user string) ([]string, error) {
	rows, err := m.query(ctx, s, fmt.Sprintf(allowBackslashEscapes+"SELECT plugin FROM mysql.user WHERE user = %s ORDER BY host, plugin", quoteMySQL(user)))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		out = append(out, r[0])
	}
	return out, nil
}

// ExecAs runs sql as the branch login over the local socket. The client runs
// with --binary-mode, which switches off its own commands (system, \!,
// source): they would run on the node as the agent. DELIMITER still works.
// The password goes in the process environment and the SQL on stdin, so
// neither appears on the command line or in error messages.
func (m *Server) ExecAs(ctx context.Context, s domain.Server, user, password, sql string) error {
	if err := validateLogin(user, password); err != nil {
		return err
	}
	// --binary-mode disables \r\n -> \n normalization in the mysql client,
	// which would leave a trailing \r inside DELIMITER directives.
	normalized := strings.ReplaceAll(sql, "\r\n", "\n")
	args := []string{"--socket=" + m.socket(s), "--binary-mode"}
	if isMariaDB(s) {
		args = append(args, "--sandbox")
	}
	args = append(args, "--batch", "--user="+user)
	_, err := m.Run.RunInputEnv(ctx, []string{"MYSQL_PWD=" + password}, strings.NewReader(normalized),
		m.bin(s, "mysql"), args...)
	return err
}

// Load streams a SQL dump (plain or .gz) into the mysql client.
func (m *Server) Load(ctx context.Context, s domain.Server, dumpPath string) error {
	f, err := os.Open(dumpPath)
	if err != nil {
		return err
	}
	defer f.Close()
	var in io.Reader = f
	if strings.HasSuffix(dumpPath, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return fmt.Errorf("%s: %w", dumpPath, err)
		}
		defer gz.Close()
		in = gz
	}
	return m.runUserSQL(ctx, s, in)
}

// Remove stops the unit and deletes the instance configuration and logs.
func (m *Server) Remove(ctx context.Context, s domain.Server) error {
	_, _ = m.Run.Run(ctx, "systemctl", "stop", unit(s))
	_, _ = m.Run.Run(ctx, "systemctl", "reset-failed", unit(s))
	return os.RemoveAll(m.dir(s))
}

// startOutput is what the server wrote while starting: its error log since
// offset, or, when mysqld never got as far as writing to it (the binary is
// missing or not executable), the unit's own output from the journal.
func (m *Server) startOutput(ctx context.Context, s domain.Server, offset int64, max int) string {
	if logged := m.tailLogN(s, offset, max); logged != "" {
		return logged
	}
	out, _ := m.Run.Run(ctx, "journalctl", "-u", unit(s), "-n", "10", "--no-pager", "-o", "cat")
	return strings.TrimSpace(string(out))
}

// tailLog returns the error log written after offset (last 2 KiB at most).
func (m *Server) tailLog(s domain.Server, offset int64) string { return m.tailLogN(s, offset, 2048) }

// tailLogN is tailLog with a limit of max bytes.
func (m *Server) tailLogN(s domain.Server, offset int64, max int) string {
	b := m.readLogFrom(s, offset)
	if len(b) > max {
		b = b[len(b)-max:]
	}
	return strings.TrimSpace(string(b))
}

// UpdateStats runs ANALYZE TABLE on every table (mysqlcheck --analyze).
func (m *Server) UpdateStats(ctx context.Context, s domain.Server) error {
	_, err := m.Run.Run(ctx, m.bin(s, "mysqlcheck"), "--socket="+m.socket(s), "-uroot", "--analyze", "--all-databases", "--silent")
	return err
}

// ResetCloneHistory clears inherited binary logs and GTID history on a freshly
// forked branch so a recorded child begins its own history cleanly.
func (m *Server) ResetCloneHistory(ctx context.Context, s domain.Server) error {
	if !isMariaDB(s) && seriesAtLeast(domain.MySQLSeries(s.Runtime.Version), "8.4") {
		return m.Exec(ctx, s, "RESET BINARY LOGS AND GTIDS")
	}
	return m.Exec(ctx, s, "RESET MASTER")
}

// DropUser removes an inherited branch login from a cloned server so the
// parent's credentials cannot reach a forked child.
func (m *Server) DropUser(ctx context.Context, s domain.Server, user string) error {
	return m.DropUserForHost(ctx, s, user, "%")
}

// DropUserForHost removes user@host without recording to the binary log.
func (m *Server) DropUserForHost(ctx context.Context, s domain.Server, user, host string) error {
	if err := validateLogin(user, ""); err != nil {
		return err
	}
	if err := validateHost(host); err != nil {
		return err
	}
	if user == "root" {
		return errors.New("mysql cannot drop root login")
	}
	u, h := quoteMySQL(user), quoteMySQL(host)
	if !isMariaDB(s) && !seriesAtLeast(domain.MySQLSeries(s.Runtime.Version), "5.7") {
		return m.execNoBinlog(ctx, s, fmt.Sprintf(allowBackslashEscapes+
			"DELETE FROM mysql.user WHERE User = %s AND Host = %s; FLUSH PRIVILEGES", u, h))
	}
	return m.execNoBinlog(ctx, s, fmt.Sprintf(allowBackslashEscapes+"DROP USER IF EXISTS %s@%s", u, h))
}

// KillUser terminates every active MySQL/MariaDB session running as user.
func (m *Server) KillUser(ctx context.Context, s domain.Server, user string) error {
	if err := validateLogin(user, ""); err != nil {
		return err
	}
	rows, err := m.query(ctx, s, fmt.Sprintf(allowBackslashEscapes+
		"SELECT ID FROM information_schema.PROCESSLIST WHERE USER = %s", quoteMySQL(user)))
	if err != nil {
		return err
	}
	for _, r := range rows {
		id, err := strconv.ParseUint(strings.TrimSpace(r[0]), 10, 64)
		if err != nil {
			continue
		}
		if err := m.Exec(ctx, s, fmt.Sprintf("KILL %d", id)); err != nil &&
			!strings.Contains(err.Error(), "Unknown thread id") &&
			!strings.Contains(err.Error(), "1094") {
			return err
		}
	}
	return nil
}

// ActiveClientConnections counts non-management, non-replication, non-daemon
// sessions in information_schema.PROCESSLIST.
func (m *Server) ActiveClientConnections(ctx context.Context, s domain.Server) (int, error) {
	rows, err := m.query(ctx, s, "SELECT COUNT(*) FROM information_schema.PROCESSLIST "+
		"WHERE ID <> CONNECTION_ID() "+
		"AND USER NOT IN ('root', 'system user', 'event_scheduler') "+
		"AND COMMAND NOT IN ('Daemon', 'Binlog Dump', 'Binlog Dump GTID')")
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return 0, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(rows[0][0]))
	if err != nil {
		return 0, fmt.Errorf("parse active connection count %q: %w", rows[0][0], err)
	}
	return n, nil
}

// DropUsersByPrefix kills and drops all accounts whose username begins with prefix
// unless present in activeUsers. Uses LEFT(User, N) so SQL wildcard characters are literal.
func (m *Server) DropUsersByPrefix(ctx context.Context, s domain.Server, prefix string, activeUsers map[string]bool) error {
	if err := validateLogin(prefix, ""); err != nil {
		return err
	}
	q := fmt.Sprintf(allowBackslashEscapes+
		"SELECT HEX(User), HEX(Host) FROM mysql.user WHERE LEFT(User, %d) = %s",
		len([]rune(prefix)), quoteMySQL(prefix))
	rows, err := m.query(ctx, s, q)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range rows {
		if len(r) < 2 {
			continue
		}
		uBytes, errU := hex.DecodeString(r[0])
		hBytes, errH := hex.DecodeString(r[1])
		if errU != nil || errH != nil {
			continue
		}
		user, host := string(uBytes), string(hBytes)
		if user == "root" || activeUsers[user] {
			continue
		}
		if err := m.KillUser(ctx, s, user); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := m.DropUserForHost(ctx, s, user, host); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// logReadLimit bounds what is read of the error log: the service user can grow
// the file as it likes and the agent reads it in memory.
const logReadLimit = 16 << 20

// openLog opens the error log. The service user owns the log directory, so
// the agent (root) must not follow a link it may have put in place of the
// file: only a regular file is opened. A log not yet moved from beside my.cnf
// (an earlier layout) is opened from there. Nil if there is none.
func (m *Server) openLog(s domain.Server) (*os.File, int64) {
	for _, path := range []string{m.errLog(s), m.legacyErrLog(s)} {
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
			return f, info.Size()
		}
		_ = f.Close()
	}
	return nil, 0
}

// logSize is the size of the error log (0 if there is none).
func (m *Server) logSize(s domain.Server) int64 {
	f, size := m.openLog(s)
	if f != nil {
		_ = f.Close()
	}
	return size
}

// readLogFrom returns the error log from offset on, at most the last
// logReadLimit bytes.
func (m *Server) readLogFrom(s domain.Server, offset int64) []byte {
	f, size := m.openLog(s)
	if f == nil {
		return nil
	}
	defer f.Close()
	offset = max(offset, size-logReadLimit, 0)
	if offset >= size {
		return nil
	}
	b := make([]byte, size-offset)
	n, _ := f.ReadAt(b, offset)
	return b[:n]
}
