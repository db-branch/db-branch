// Package app is the composition root: it builds use cases from real infrastructure.
package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/artifact"
	"github.com/db-branch/db-branch/internal/infrastructure/catalog"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/infrastructure/elfcheck"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
	"github.com/db-branch/db-branch/internal/infrastructure/execx"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
	"github.com/db-branch/db-branch/internal/infrastructure/modstorage"
	"github.com/db-branch/db-branch/internal/infrastructure/mysql"
	"github.com/db-branch/db-branch/internal/infrastructure/osrelease"
	"github.com/db-branch/db-branch/internal/infrastructure/postgres"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimeprovider"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimestore"
	"github.com/db-branch/db-branch/internal/infrastructure/sqlmerge"
	"github.com/db-branch/db-branch/internal/infrastructure/sqlquery"
	"github.com/db-branch/db-branch/internal/infrastructure/srcdump"
	"github.com/db-branch/db-branch/internal/infrastructure/svcids"
	"github.com/db-branch/db-branch/internal/infrastructure/uploads"
	"github.com/db-branch/db-branch/internal/infrastructure/zfs"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/runtime"
)

// ErrNotInitialized is returned before `db-branch init` has chosen a pool.
var ErrNotInitialized = errors.New("not initialized: run `db-branch init --pool <pool>`")

// ServiceUser runs the database servers.
const ServiceUser = "db-branch"

// MySQLRunRoot must match RuntimeDirectory= of db-branch-mysqld@.service.
const MySQLRunRoot = "/run/db-branch-mysqld"

// PostgresRunRoot must match RuntimeDirectory= of db-branch-postgres@.service.
const PostgresRunRoot = "/run/db-branch-postgres"

// App holds the wired use cases.
type App struct {
	Config    config.Config
	Runtimes  runtime.Service
	Upstream  *upstream.Catalog
	branches  *dbbranch.Service
	providers domain.ProviderSet
	nodeName  string
	// modStorage is set when the node runs on a module's storage.
	modStorage *modstorage.Storage
}

type node struct {
	Pool string `json:"pool"`
	// Storage names the module whose storage replaces the pool.
	Storage string `json:"storage,omitempty"`
}

func nodeFile(cfg config.Config) string { return filepath.Join(cfg.DataDir, "node.json") }

// SetPool records the pool chosen by `db-branch init`.
func SetPool(cfg config.Config, pool string) error {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return err
	}
	b, _ := json.Marshal(node{Pool: pool, Storage: cfg.Storage})
	return os.WriteFile(nodeFile(cfg), b, 0o644)
}

// loadNode reads what `db-branch init` chose; the config file overrides it.
func loadNode(cfg config.Config) (node, error) {
	var n node
	b, err := os.ReadFile(nodeFile(cfg))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return n, err
	default:
		if err := json.Unmarshal(b, &n); err != nil {
			return n, fmt.Errorf("%s: %w", nodeFile(cfg), err)
		}
	}
	if cfg.Storage != "" {
		n.Storage, n.Pool = cfg.Storage, cfg.Storage
	}
	if cfg.Pool != "" {
		n.Pool = cfg.Pool
	}
	return n, nil
}

func artifactHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Hour,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" {
				return errors.New("refusing non-https redirect")
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		},
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

// New wires everything for cfg.
func New(cfg config.Config) (*App, error) {
	nd, err := loadNode(cfg)
	if err != nil {
		return nil, err
	}
	pool := nd.Pool
	cfg.Storage = nd.Storage
	// Unknown when /etc/os-release is unreadable: runtimes that link the
	// system libraries then fail to install with an error saying so.
	distro, _ := osrelease.Distro(osrelease.Path)
	emb, err := catalog.Default()
	if err != nil {
		return nil, err
	}
	artClient := artifactHTTPClient()
	artDir := filepath.Join(cfg.DataDir, "artifacts")
	pgdg, err := upstream.NewPGDGClient(artClient, supportedPGMajors(emb))
	if err != nil {
		return nil, err
	}
	mysqlUp, err := upstream.NewMySQLClient(artClient, artDir)
	if err != nil {
		return nil, err
	}
	mariadbUp, err := upstream.NewMariaDBClient(artClient, artDir)
	if err != nil {
		return nil, err
	}
	cat := &upstream.Catalog{
		Embedded:  emb,
		PGDG:      pgdg,
		MySQL:     mysqlUp,
		MariaDB:   mariadbUp,
		HostGLIBC: func() string { return elfcheck.LoadHost(goruntime.GOARCH, distro).MaxVersions["GLIBC"] },
	}
	run := execx.Runner{}
	mysqlFixup := mysql.Fixup(mysql.SystemLibDirs(goruntime.GOARCH), mysql.NeededLibs)
	a := &App{Config: cfg, nodeName: hostname(), Upstream: cat}
	store := runtimestore.Store{
		Dir: filepath.Join(cfg.DataDir, "runtimes"),
		Run: run,
		Fixups: map[domain.Engine]func(string) error{
			domain.MySQL:    mysqlFixup,
			domain.MariaDB:  mysql.MariaDBFixup,
			domain.Postgres: postgres.Fixup,
		},
		// The runtime modules' PrepareRuntime, added when a module is attached.
		RefFixups: map[domain.Engine]func(context.Context, domain.RuntimeRef, string) error{},
		ExtFixups: map[domain.Engine]func(context.Context, domain.RuntimeRef, domain.InstalledExtension, string, string) error{
			domain.Postgres: postgres.FixupExtension,
		},
		Check: func(_ context.Context, ref domain.RuntimeRef, dir string) error {
			host := elfcheck.LoadHost(goruntime.GOARCH, distro)
			return elfcheck.CheckDir(ref, dir, host, elfcheck.Options{
				Node:         a.nodeName,
				ExtraLibDirs: elfcheck.EngineExtraLibDirs(ref.Engine),
				SkipNames:    elfcheck.EngineSkipNames(ref.Engine),
			})
		},
		ExtCheck: func(_ context.Context, ref domain.RuntimeRef, stagingDir, runtimeDir string) error {
			host := elfcheck.LoadHost(goruntime.GOARCH, distro)
			extra := append([]string(nil), elfcheck.EngineExtraLibDirs(ref.Engine)...)
			if matches, _ := filepath.Glob(filepath.Join(stagingDir, "usr", "lib", "*-linux-gnu")); len(matches) > 0 {
				extra = append(extra, matches...)
			}
			if runtimeDir != "" {
				if rtLib := filepath.Join(runtimeDir, "lib"); dirExists(rtLib) {
					extra = append(extra, rtLib)
				}
			}
			var serverBin string
			if runtimeDir != "" {
				candidate := filepath.Join(runtimeDir, "bin", "postgres")
				if _, err := os.Stat(candidate); err == nil {
					serverBin = candidate
				}
			}
			return elfcheck.CheckDir(ref, stagingDir, host, elfcheck.Options{
				Node:         a.nodeName,
				ExtraLibDirs: extra,
				SkipNames:    elfcheck.EngineSkipNames(ref.Engine),
				ServerBinary: serverBin,
			})
		},
	}
	a.Runtimes = runtime.Service{
		Catalog: cat,
		Cache:   artifact.Cache{Dir: artDir, Client: artClient},
		Store:   store,
		Arch:    goruntime.GOARCH,
		Distro:  distro,
	}
	if pool == "" {
		return a, nil
	}
	var storage domain.Storage = zfs.New(run)
	if cfg.Storage != "" {
		a.modStorage = &modstorage.Storage{Module: cfg.Storage}
		storage = a.modStorage
	}
	// The clients that run SQL an administrator or an outside source wrote
	// (psql, mysql) run as the service user, never as the agent's root.
	userSQL := execx.AsUser{User: ServiceUser}
	mysqlServer := &mysql.Server{
		Run:          run,
		ClientRun:    userSQL,
		RuntimeDir:   store.Path,
		StateRoot:    filepath.Join(cfg.DataDir, "instances"),
		RunRoot:      MySQLRunRoot,
		Bind:         cfg.Bind,
		Chown:        ChownTo(ServiceUser),
		ChownConfig:  ChownRootGroup(ServiceUser),
		CheckOwner:   svcids.OwnerCheck(serviceUID),
		StartTimeout: 2 * time.Minute,
		PollInterval: 200 * time.Millisecond,
	}
	postgresServer := &postgres.Server{
		Run:          run,
		ClientRun:    userSQL,
		RuntimeDir:   store.Path,
		StateRoot:    filepath.Join(cfg.DataDir, "instances"),
		RunRoot:      PostgresRunRoot,
		Bind:         cfg.Bind,
		User:         ServiceUser,
		Chown:        ChownTo(ServiceUser),
		ChownConfig:  ChownRootGroup(ServiceUser),
		CheckOwner:   svcids.OwnerCheck(serviceUID),
		StartTimeout: 2 * time.Minute,
		PollInterval: 200 * time.Millisecond,
	}

	// Each engine is run through its runtime provider where the core asks for
	// SQL or a source dump; the servers themselves are shared.
	queries := sqlquery.Runner{}
	a.providers = domain.ProviderSet{
		domain.MySQL:    mysql.NewProvider(mysqlServer, runtimeprovider.Hooks{PrepareRuntime: mysqlFixup, Query: queries.QueryHook(), DumpSource: srcdump.MySQLDump(run.StreamEnv)}),
		domain.MariaDB:  mysql.NewMariaDBProvider(mysqlServer, runtimeprovider.Hooks{PrepareRuntime: mysql.MariaDBFixup, Query: queries.QueryHook(), DumpSource: srcdump.MariaDBDump(run.StreamEnv)}),
		domain.Postgres: postgres.NewProvider(postgresServer, runtimeprovider.Hooks{Query: queries.QueryHook(), DumpSource: srcdump.PostgresDump(run.StreamEnv)}),
	}
	a.branches = &dbbranch.Service{
		Store:   &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")},
		Storage: storage,
		Servers: map[domain.Engine]domain.DBServer{
			domain.MySQL:    mysqlServer,
			domain.MariaDB:  mysqlServer,
			domain.Postgres: postgresServer,
		},
		Runtimes:  store,
		Providers: a.providers,
		// Scheduled refreshes: dumps (unmasked data) live here only while loading.
		Dumper: srcdump.Dumper{WorkDir: filepath.Join(cfg.DataDir, "refresh"), Providers: a.providers,
			MaxBytes: func() int64 { return refreshMaxGB.Load() << 30 }, Free: uploads.DiskFree, Reserve: uploads.DefaultReserve},
		Merger:    sqlmerge.New(),
		AutoPrune: pruneSnapshots.Load,
		// Checkpoints rename, promote and label ZFS datasets: only this node's own ZFS.
		MaxCheckpoints: func() int { return int(maxCheckpoints.Load()) },
		ResourceLimits: resourceLimits,
		PoolSpace: func(ctx context.Context) (uint64, uint64, error) {
			size, free := poolStats(ctx, pool)
			if size == 0 && pool != "" {
				return 0, 0, fmt.Errorf("cannot read the space of ZFS pool %s", pool)
			}
			return size, free, nil
		},
		Pool:     pool,
		Node:     hostname(),
		Distro:   distro,
		Ports:    dbbranch.PortRange{Min: cfg.Ports.Min, Max: cfg.Ports.Max},
		MemoryMB: cfg.Branch.MemoryMB,
		Clock:    time.Now,
		Password: Password,
	}
	if cfg.Storage == "" {
		a.branches.Lineage = zfs.New(run)
	}
	return a, nil
}

// Providers returns the engines' runtime providers, or nil on a node that is not initialized.
func (a *App) Providers() domain.RuntimeProviders {
	if a.providers == nil {
		return nil
	}
	return a.providers
}

// Branches returns the base/branch service, or ErrNotInitialized.
func (a *App) Branches() (*dbbranch.Service, error) {
	if a.branches == nil {
		return nil, ErrNotInitialized
	}
	return a.branches, nil
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// Password returns 24 random letters and digits (~142 bits).
func Password() string {
	b := make([]byte, 24)
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet)))) // crypto/rand does not fail on Linux
		b[i] = alphabet[n.Int64()]
	}
	return string(b)
}

// ChownTo returns a function that gives a path to the named user and its primary group.
func ChownTo(name string) func(string) error {
	return func(path string) error {
		u, err := user.Lookup(name)
		if err != nil {
			return err
		}
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		return os.Chown(path, uid, gid)
	}
}

// ChownRootGroup returns a function that makes a path root's and gives it to
// the named user's primary group (root:group), so that the group can read it
// but not change it or replace it.
func ChownRootGroup(name string) func(string) error {
	return func(path string) error {
		u, err := user.Lookup(name)
		if err != nil {
			return err
		}
		gid, _ := strconv.Atoi(u.Gid)
		return os.Chown(path, 0, gid)
	}
}

func supportedPGMajors(emb domain.RuntimeCatalog) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range []string{"amd64/ubuntu-24.04", "amd64/ubuntu-22.04", "amd64/debian-12", "amd64/debian-13"} {
		for _, ref := range emb.Available(domain.Postgres, p) {
			maj := ref.Version
			for i := 0; i < len(maj); i++ {
				if maj[i] == '.' {
					maj = maj[:i]
					break
				}
			}
			if maj != "" && !seen[maj] {
				seen[maj] = true
				out = append(out, maj)
			}
		}
	}
	return out
}
