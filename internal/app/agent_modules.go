package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/apt"
	"github.com/db-branch/db-branch/internal/infrastructure/artifact"
	"github.com/db-branch/db-branch/internal/infrastructure/backupdir"
	"github.com/db-branch/db-branch/internal/infrastructure/clusterpki"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/infrastructure/execx"
	"github.com/db-branch/db-branch/internal/infrastructure/fsutil"
	"github.com/db-branch/db-branch/internal/infrastructure/licenseclient"
	"github.com/db-branch/db-branch/internal/infrastructure/modmask"
	"github.com/db-branch/db-branch/internal/infrastructure/notifier"
	"github.com/db-branch/db-branch/internal/infrastructure/portreserve"
	"github.com/db-branch/db-branch/internal/infrastructure/retry"
	"github.com/db-branch/db-branch/internal/infrastructure/sysuser"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/arccap"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/licensing"
	"github.com/db-branch/db-branch/internal/usecase/seats"
	"github.com/db-branch/db-branch/internal/usecase/module"
	"github.com/db-branch/db-branch/internal/usecase/moduledata"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"github.com/db-branch/db-branch/internal/usecase/settings"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/internal/usecase/token"
	"github.com/db-branch/db-branch/pkg/ext"
	"github.com/db-branch/db-branch/pkg/ext/plugin"
)

// coreSettings are db-branch's own cluster-wide settings (Settings page).
func coreSettings(cfg config.Config) []ext.Setting {
	return []ext.Setting{
		{Key: "branch.memory_mb", Label: "Branch memory (MB)", Type: "int", Default: strconv.Itoa(cfg.Branch.MemoryMB),
			Help: "InnoDB buffer pool / shared_buffers of each branch server. Branches started from now on use it."},
		{Key: "branch.mysql_profile", Label: "MySQL profile", Type: "string", Default: domain.DefaultMySQLProfile,
			Help: "Memory profile for MySQL and MariaDB servers started from now on: light (16 MB log buffer, smaller table/thread caches; default) or standard (engine defaults)."},
		{Key: "branch.mysql_performance_schema", Label: "MySQL performance_schema", Type: "bool", Default: "false",
			Help: "Turns MySQL and MariaDB performance_schema on or off for branches started from now on (overrides branch.mysql_profile). Turning it on adds about 200 MB per branch; use it for sys schema diagnostics."},
		{Key: "branch.mysql_overhead_mb", Label: "MySQL overhead (MB)", Type: "int", Default: "",
			Help: "Estimated non-buffer memory per running MySQL branch (connections, threads, server binary), added to branch.memory_mb when placing branches. Empty: automatic from branch.mysql_profile."},
		{Key: "branch.mariadb_overhead_mb", Label: "MariaDB overhead (MB)", Type: "int", Default: "",
			Help: "Estimated non-buffer memory per running MariaDB branch (connections, threads, server binary), added to branch.memory_mb when placing branches. Empty: automatic from branch.mysql_profile."},
		{Key: "branch.postgres_overhead_mb", Label: "PostgreSQL overhead (MB)", Type: "int", Default: strconv.Itoa(domain.DefaultPostgresOverheadMB),
			Help: "Estimated non-buffer memory per running PostgreSQL branch (proportional shared memory and backends), added to branch.memory_mb when placing branches."},
		{Key: "config.mysql", Label: "MySQL config override", Type: "text", Default: "",
			Help: "Extra [mysqld] key=value lines applied after profile settings for MySQL servers started from now on. Forbidden keys (paths, ports, security options) are rejected."},
		{Key: "config.mariadb", Label: "MariaDB config override", Type: "text", Default: "",
			Help: "Extra [mysqld] key=value lines applied after profile settings for MariaDB servers started from now on. Forbidden keys (paths, ports, security options) are rejected."},
		{Key: "config.postgres", Label: "PostgreSQL config override", Type: "text", Default: "",
			Help: "Extra postgresql.conf key = value lines applied for PostgreSQL servers started from now on. Forbidden keys (paths, ports, preload libraries, commands) are rejected."},
		{Key: "branch.max_checkpoints", Label: "Checkpoints per branch", Type: "int", Default: strconv.Itoa(domain.DefaultMaxCheckpoints),
			Help: "The most checkpoints you take yourself that one branch may hold, over all its lines of history. Automatic checkpoints such as before-upgrade-* (or legacy before-restore-*) are not counted: the newest five are kept, older ones are deleted. Each checkpoint keeps the data it protects, so it uses disk space as the branch changes. 0: none."},
		{Key: "branch.default_ttl", Label: "Default TTL", Type: "duration", Default: "",
			Help: "Expiry for branches created without one, e.g. 72h. Empty: no expiry."},
		{Key: "branch.refquota_gb", Label: "Largest branch size (GB)", Type: "int", Default: "0",
			Help: "Most data one branch may reference (ZFS refquota), set on branches created from now on. A branch that reaches it gets write errors; the others and the pool are unaffected. 0: no limit."},
		{Key: "quota.branch_gb", Label: "Branch disk quota (GiB)", Type: "int", Default: "0",
			Help: "Maximum disk space (written + snapshots) per branch before new checkpoints or forks are refused (409 quota_exceeded). Does not stop writes on running databases unless quota.hard_limit is enabled. 0: no limit."},
		{Key: "quota.user_gb", Label: "User disk quota (GiB)", Type: "int", Default: "0",
			Help: "Default total disk space (written + snapshots) per user across all nodes before new branches, forks, or checkpoints are refused. 0: no limit."},
		{Key: "quota.team_gb", Label: "Team disk quota (GiB)", Type: "int", Default: "0",
			Help: "Default total disk space (written + snapshots) per team across all nodes before new branches, forks, or checkpoints are refused. 0: no limit."},
		{Key: "quota.user_limits", Label: "Per-user disk quota overrides", Type: "text", Default: "",
			Help: "Override quota.user_gb for specific users as user=GiB lines (or comma-separated), e.g. user:alice@example.com=100."},
		{Key: "quota.team_limits", Label: "Per-team disk quota overrides", Type: "text", Default: "",
			Help: "Override quota.team_gb for specific teams as team=GiB lines (or comma-separated), e.g. payments=200."},
		{Key: "quota.warn_percent", Label: "Quota warning threshold (%)", Type: "int", Default: strconv.Itoa(domain.DefaultQuotaWarnPercent),
			Help: "Percentage of a disk quota at which warnings appear in the console, API headers, and audit log (1-100)."},
		{Key: "quota.hard_limit", Label: "Enforce branch quota with ZFS refquota", Type: "bool", Default: "false",
			Help: "Opt-in: also enforce quota.branch_gb with ZFS refquota on newly created branches. Warning: reaching refquota fails database writes and may crash or corrupt a running MySQL/PostgreSQL instance."},
		{Key: "usage.collect_interval", Label: "Disk usage collection interval", Type: "duration", Default: "60s",
			Help: "How often each node refreshes cached ZFS written and snapshot usage (e.g. 60s)."},
		{Key: "branch.max_per_user", Label: "Branches per user", Type: "int", Default: "0",
			Help: "The most branches one signed-in user may have at once. 0: no limit."},
		{Key: "branch.max_ttl", Label: "Longest branch TTL", Type: "duration", Default: "",
			Help: "No branch may live longer than this from creation or extension; a branch created without a TTL gets it. e.g. 168h. Empty: no limit."},
		{Key: "auto_pause.idle_after", Label: "Auto-pause after idle", Type: "duration", Default: "",
			Help: "Automatically pause ready branches after this duration with zero DB client connections and zero tunnel sessions, e.g. 30m. Empty or 0s: disabled."},
		{Key: "auto_pause.check_interval", Label: "Auto-pause check interval", Type: "duration", Default: "1m",
			Help: "How often each node checks local ready branches for idle auto-pause, e.g. 1m."},
		{Key: "base.refresh_max_gb", Label: "Largest refresh dump (GB)", Type: "int", Default: "0",
			Help: "A scheduled refresh whose source dump grows past this is stopped and the dump deleted. A refresh is also stopped when the node's disk would drop below 1 GiB free. 0: only the disk check."},
		{Key: "ports.min", Label: "First branch port", Type: "int", Default: strconv.Itoa(cfg.Ports.Min)},
		{Key: "ports.max", Label: "Last branch port", Type: "int", Default: strconv.Itoa(cfg.Ports.Max)},
		{Key: "console.session_ttl", Label: "Console session", Type: "duration", Default: auth.DefaultSessionTTL.String(),
			Help: "How long a console login lasts without use."},
		{Key: domain.PublicOriginSetting, Label: "Public console URL", Type: "string", Default: cfg.Console.PublicURL,
			Help: "External https:// URL for this console and MCP OAuth (when behind a reverse proxy or load balancer), e.g. https://db.example.com. Empty: use the validated request host."},
		{Key: "license.key", Label: "License key", Type: "secret", Default: "",
			Help: "Unlocks the paid modules below. Every node gets it."},
		{Key: licensing.AutoRenewSetting, Label: "Renew the license automatically", Type: "bool", Default: "true",
			Help: "A license bought as a monthly or yearly subscription is renewed by the cluster itself: shortly before it runs out, the leader asks the license service over HTTPS for the new key, sending only the current key, and saves it. Turn this off on air-gapped clusters and paste the new key by hand (Modules, License); then nothing contacts the network."},
		{Key: "branch.open_password", Label: "Open branch password", Type: "secret", Default: "dbbranch",
			Help: "Shared password of branches anyone may connect to. Letters and digits only."},
		{Key: "branch.anonymous_ttl", Label: "Anonymous branch TTL", Type: "duration", Default: "24h",
			Help: "Longest life of a branch created without logging in (from a public snapshot)."},
		{Key: "branch.anonymous_max", Label: "Anonymous branches", Type: "int", Default: "10",
			Help: "How many branches created without logging in may exist at once, over all bases. A base can lower this for itself (Bases page, Without sign-in). 0: none."},
		{Key: "branch.anonymous_rate", Label: "Anonymous creations per IP per hour", Type: "int", Default: "5",
			Help: "How many branches one client address may create per hour without logging in. Counted on each node in memory, never stored. Behind a reverse proxy every client shares the proxy's address. 0: no limit."},
		{Key: "upload.max_mb", Label: "Largest dump upload (MB)", Type: "int", Default: "20480",
			Help: "Dumps sent from the console (or POST /v1/uploads) larger than this are refused. They are also refused when the node lacks the disk space."},
		{Key: "zfs.arc_max", Label: "ZFS ARC max", Type: "string", Default: "",
			Help: "Most memory ZFS may use to cache reads on each node: a percentage of its memory (50%) or a size (8GB). Raising it can speed up branch creation for large bases but leaves less memory for branch servers. Empty: the value chosen at db-branch init."},
		{Key: "backup.interval", Label: "Backup interval", Type: "duration", Default: "6h",
			Help: "Every node saves the cluster state (settings, users, tokens, module data) this often. 0: never."},
		{Key: "backup.keep", Label: "Backups kept", Type: "int", Default: "14", Help: "Newest backups each node keeps."},
		{Key: "backup.dir", Label: "Backup directory", Type: "string", Default: "",
			Help: "Where each node writes them (readable by root only). Empty: /var/lib/db-branch/backups. Mount shared or off-site storage here."},
		{Key: "notify.slack_url", Label: "Slack webhook URL", Type: "secret", Default: "",
			Help: "An incoming webhook (https://hooks.slack.com/...). Gets branches about to expire, failed operations and nodes going down or coming back. Empty: off."},
		{Key: "notify.webhook_url", Label: "Webhook URL", Type: "string", Default: "",
			Help: "Gets the same notices as JSON (event, level, subject, text, time, owner). Empty: off."},
		{Key: "notify.webhook_secret", Label: "Webhook secret", Type: "secret", Default: "",
			Help: "Signs each webhook body: X-Db-Branch-Signature: sha256=<HMAC-SHA256 hex>."},
		{Key: "notify.expiry_warning", Label: "Warn before expiry", Type: "duration", Default: "1h",
			Help: "How long before a branch expires to warn. 0: no expiry warnings."},
		{Key: "audit.fail_closed", Label: "Refuse changes that cannot be audited", Type: "bool", Default: "false",
			Help: "Off (default): if the audit sink fails, the change goes ahead and the failure is only logged. On: every change is first recorded in the audit log and refused with 503 audit_unavailable when that fails. Reads that are not audited are unaffected."},
		{Key: "update.auto_check", Label: "Check for updates daily", Type: "bool", Default: "false",
			Help: "The leader asks the package repository once a day for newer db-branch versions. Off: the repository is contacted only when an admin clicks Check for updates."},
		{Key: "base.prune_snapshots", Label: "Prune old snapshots", Type: "bool", Default: "true",
			Help: "Delete a base's older snapshots once a newer one exists and no branch uses them."},
		{Key: "cluster.join_token_ttl", Label: "Join token TTL", Type: "duration", Default: clusterpki.DefaultJoinTokenTTL.String(),
			Help: "How long a single-use cluster join token stays valid before expiring, e.g. 24h."},
		{Key: domain.ModulesListedSetting, Label: "Listed modules", Type: "string", Default: domain.DefaultListedModulesSetting,
			Help: "Comma-separated module names shown on the Modules page, or * for every module offered by the package repositories. Installed or recorded modules are always shown, and CLI commands still accept any module name. Empty restores the default."},
	}
}

func positiveDuration(v string) error {
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return fmt.Errorf("must be a positive duration such as 24h")
	}
	return nil
}

func minOneSecondDuration(v string) error {
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d < time.Second {
		return fmt.Errorf("must be a duration of at least 1s (e.g. 1m)")
	}
	return nil
}

func nonNegativeOrEmptyDuration(v string) error {
	s := strings.TrimSpace(v)
	if s == "" {
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return fmt.Errorf("must be empty or a non-negative duration such as 30m (0s disables)")
	}
	return nil
}

const maxQuotaGiB = math.MaxInt64 >> 30

func validateQuotaGiB(v string) error {
	s := strings.TrimSpace(v)
	if s == "" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > maxQuotaGiB {
		return fmt.Errorf("must be a non-negative integer up to %d GiB", maxQuotaGiB)
	}
	return nil
}

func validateQuotaOverrides(v string) error {
	_, err := domain.ParseQuotaOverrides(v)
	return err
}

func validateWarnPercent(v string) error {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 || n > 100 {
		return fmt.Errorf("must be an integer between 1 and 100")
	}
	return nil
}

func validateBoolSetting(v string) error {
	s := strings.TrimSpace(v)
	if s == "" || s == "true" || s == "false" {
		return nil
	}
	return fmt.Errorf("must be true or false")
}
// wireModulesAndSettings sets up cluster-wide modules and settings and keeps
// this node in line with them. It returns a function to call when the
// recorded modules change.
func wireModulesAndSettings(ctx context.Context, cfg config.Config, svc *dbbranch.Service, srv *httpapi.Server,
	mods []*plugin.Loaded, moduleSettings map[string][]ext.Setting, loadedNames []string, loadedRuntimes map[string]string, nodes func() int,
	problems *moduleProblems, arc *arcNode, rolled func(context.Context) map[string]string, rolling func(context.Context) bool, leading func() bool, log *slog.Logger,
	fetchModuleArt func(context.Context, string, string, string) (io.ReadCloser, error)) func() {
	set := newCoreSettingsService(cfg, moduleSettings, arc, svc)
	if st, ok := svc.Store.(domain.SettingsStore); ok {
		set.Store = st
		srv.Settings = set
		srv.Preferences = st
	}
	applier := newSettingsApplier(ctx, cfg, svc, srv, set, mods, nodes, problems, arc, log)
	// The licence service exists before the modules are managed.
	lic := &licensing.Service{Root: licenseRoot(), Clock: time.Now, Nodes: nodes, Settings: set}
	applier.apply()
	srv.SyncSettings = applier.apply
	go every(ctx, 5*time.Second, applier.apply)

	store, ok := svc.Store.(domain.ModuleStore)
	if !ok {
		return func() {}
	}
	mgr := newClusterModuleService(cfg, svc, set, store, rolled, rolling, fetchModuleArt)
	srv.ModuleAdmin = mgr
	notifyFn := wireLicensingAndSeats(ctx, cfg, svc, srv, lic, mgr, leading, log)
	srv.PendingModules = pendingModulesFunc(store, srv, loadedNames, loadedRuntimes)
	return startModuleSyncer(ctx, mgr, problems, srv, notifyFn, log)
}

func newCoreSettingsService(cfg config.Config, moduleSettings map[string][]ext.Setting, arc *arcNode, svc *dbbranch.Service) *settings.Service {
	checkNotifyURL := func(v string) error {
		return notifier.ValidateURL(v, cfg.Notify.AllowPrivateIPs)
	}
	checkEngineConfig := func(eng domain.Engine) func(string) error {
		return func(v string) error {
			if svc != nil {
				_, err := svc.ValidateEngineConfig(context.Background(), eng, v)
				return err
			}
			return domain.ValidateConfigOverride(eng, v)
		}
	}
	return &settings.Service{
		Core:    coreSettings(cfg),
		Modules: func() map[string][]ext.Setting { return moduleSettings },
		Checks: map[string]func(string) error{
			"zfs.arc_max":                 arc.ctl.Check,
			"branch.mysql_profile":        domain.ValidateMySQLProfile,
			"branch.mysql_overhead_mb":    settings.NonNegativeInt,
			"branch.mariadb_overhead_mb":  settings.NonNegativeInt,
			"branch.postgres_overhead_mb": settings.NonNegativeInt,
			"config.mysql":                checkEngineConfig(domain.MySQL),
			"config.mariadb":              checkEngineConfig(domain.MariaDB),
			"config.postgres":             checkEngineConfig(domain.Postgres),
			"branch.max_checkpoints":      settings.NonNegativeInt,
			"branch.refquota_gb":          validateQuotaGiB,
			"quota.branch_gb":             validateQuotaGiB,
			"quota.user_gb":               validateQuotaGiB,
			"quota.team_gb":               validateQuotaGiB,
			"quota.user_limits":           validateQuotaOverrides,
			"quota.team_limits":           validateQuotaOverrides,
			"quota.warn_percent":          validateWarnPercent,
			"quota.hard_limit":            validateBoolSetting,
			"usage.collect_interval":      positiveDuration,
			"base.refresh_max_gb":         settings.NonNegativeInt,
			"branch.max_per_user":       settings.NonNegativeInt,
			"backup.dir":                backupdir.ValidatePath,
			"notify.slack_url":          checkNotifyURL,
			"notify.webhook_url":        checkNotifyURL,
			"cluster.join_token_ttl":    positiveDuration,
			"auto_pause.idle_after":     nonNegativeOrEmptyDuration,
			"auto_pause.check_interval": minOneSecondDuration,
			domain.PublicOriginSetting:  func(v string) error { _, err := domain.ValidatePublicOrigin(v); return err },
			domain.ModulesListedSetting: domain.ValidateListedModules,
		},
	}
}

type moduleCfgTask struct {
	mod     *plugin.Loaded
	values  map[string]string
	payload string
}

type settingsApplier struct {
	ctx             context.Context
	cfg             config.Config
	svc             *dbbranch.Service
	tunnels         *tunnel.Manager
	set             *settings.Service
	mods            []*plugin.Loaded
	nodes           func() int
	problems        *moduleProblems
	arc             *arcNode
	log             *slog.Logger
	defaultTTL      atomic.Int64
	sessionTTL      atomic.Int64
	anonTTL         atomic.Int64
	anonMax         atomic.Int64
	anonRate        atomic.Int64
	openPassword    atomic.Value
	auditFailClosed atomic.Bool
	publicOrigin    atomic.Value
	applyMu         sync.Mutex
	cfgMu           sync.Mutex
	applied         map[string]string
	inFlight        map[string]bool
}

func newSettingsApplier(ctx context.Context, cfg config.Config, svc *dbbranch.Service, srv *httpapi.Server, set *settings.Service, mods []*plugin.Loaded, nodes func() int, problems *moduleProblems, arc *arcNode, log *slog.Logger) *settingsApplier {
	a := &settingsApplier{
		ctx:      ctx,
		cfg:      cfg,
		svc:      svc,
		tunnels:  srv.Tunnels,
		set:      set,
		mods:     mods,
		nodes:    nodes,
		problems: problems,
		arc:      arc,
		log:      log,
		applied:  map[string]string{},
		inFlight: map[string]bool{},
	}
	a.openPassword.Store("dbbranch")
	a.anonTTL.Store(int64(24 * time.Hour))
	a.anonMax.Store(10)
	a.anonRate.Store(5)
	a.publicOrigin.Store("")
	svc.OpenPassword = func() string { return a.openPassword.Load().(string) }
	srv.Anonymous = func() (time.Duration, int) { return time.Duration(a.anonTTL.Load()), int(a.anonMax.Load()) }
	srv.AnonymousRate = func() int { return int(a.anonRate.Load()) }
	srv.AuditFailClosed = a.auditFailClosed.Load
	srv.PublicURL = loadString(&a.publicOrigin)
	srv.DefaultTTL = func() time.Duration { return time.Duration(a.defaultTTL.Load()) }
	srv.Auth.TTL = func() time.Duration { return time.Duration(a.sessionTTL.Load()) }
	return a
}

func (a *settingsApplier) apply() {
	a.applyMu.Lock()
	defer a.applyMu.Unlock()
	if a.set.Store == nil {
		return
	}
	if v, err := a.set.Values(a.ctx, settings.CoreScope); err == nil {
		a.applyCoreSettings(v)
	}
	a.applyTunnelSettings()
	a.configureModules()
}

func (a *settingsApplier) applyTunnelSettings() {
	if a.tunnels == nil {
		return
	}
	v, err := a.set.Values(a.ctx, "tunnel")
	if err != nil {
		return
	}
	cfg := tunnel.DefaultConfig()
	cfg.LocalHost = a.tunnels.Config().LocalHost
	if raw := strings.TrimSpace(v["enabled"]); raw != "" {
		cfg.Enabled = raw == "true"
	}
	if d, err := time.ParseDuration(strings.TrimSpace(v["handshake_timeout"])); err == nil && d > 0 {
		cfg.HandshakeTimeout = d
	}
	if d, err := time.ParseDuration(strings.TrimSpace(v["idle_timeout"])); err == nil && d > 0 {
		cfg.IdleTimeout = d
	}
	if d, err := time.ParseDuration(strings.TrimSpace(v["max_ttl"])); err == nil && d > 0 {
		cfg.MaxTTL = d
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v["max_per_node"])); err == nil && n > 0 {
		cfg.MaxPerNode = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v["max_per_user"])); err == nil && n > 0 {
		cfg.MaxPerUser = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v["max_streams"])); err == nil && n > 0 {
		cfg.MaxStreams = n
	}
	a.tunnels.SetConfig(cfg)
}

func (a *settingsApplier) applyCoreSettings(v map[string]string) {
	mem, _ := strconv.Atoi(v["branch.memory_mb"])
	lo, _ := strconv.Atoi(v["ports.min"])
	hi, _ := strconv.Atoi(v["ports.max"])
	if mem > 0 && lo > 0 && hi >= lo {
		a.svc.SetLimits(mem, dbbranch.PortRange{Min: lo, Max: hi})
	}
	profile := v["branch.mysql_profile"]
	if domain.ValidateMySQLProfile(profile) != nil {
		profile = domain.DefaultMySQLProfile
	}
	perfSchema, _ := strconv.ParseBool(v["branch.mysql_performance_schema"])
	a.svc.SetMySQLProfile(profile)
	a.svc.SetMySQLPerformanceSchema(perfSchema)
	a.svc.SetEngineConfigs(map[domain.Engine]string{
		domain.MySQL:    v["config.mysql"],
		domain.MariaDB:  v["config.mariadb"],
		domain.Postgres: v["config.postgres"],
	})
	a.applyEngineOverheads(v, profile, perfSchema)
	a.reserveBranchPorts(lo, hi, v["ports.min"]+"-"+v["ports.max"])
	a.applyCoreAtomics(v)
	a.applyBackupDir(v["backup.dir"])
	a.applyNotifySettings(v)
	a.publicOrigin.Store(a.resolvePublicOrigin(v[domain.PublicOriginSetting]))
	a.arc.sync(v["zfs.arc_max"], a.log)
}

func (a *settingsApplier) applyEngineOverheads(v map[string]string, profile string, perfSchema bool) {
	overheads := map[domain.Engine]int{}
	for eng, key := range map[domain.Engine]string{
		domain.MySQL:    "branch.mysql_overhead_mb",
		domain.MariaDB:  "branch.mariadb_overhead_mb",
		domain.Postgres: "branch.postgres_overhead_mb",
	} {
		if raw := v[key]; raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
				overheads[eng] = n
			}
			continue
		}
		if eng == domain.MySQL || eng == domain.MariaDB {
			overheads[eng] = domain.DefaultMySQLOverheadForProfile(eng, profile, perfSchema)
		}
	}
	a.svc.SetOverheads(overheads)
}

func (a *settingsApplier) reserveBranchPorts(lo, hi int, rangeKey string) {
	a.cfgMu.Lock()
	portsApplied := lo > 0 && hi >= lo && a.applied["core:ports"] != rangeKey
	if portsApplied {
		a.applied["core:ports"] = rangeKey
	}
	a.cfgMu.Unlock()
	if !portsApplied {
		return
	}
	// Keep outgoing connections off the branch ports, or a server
	// started on a port one of them holds fails ("Address already in use").
	if changed, err := portreserve.Reserve(lo, hi); err != nil {
		a.log.Warn("reserving the branch ports", "min", lo, "max", hi, "err", err)
	} else if changed {
		a.log.Info("reserved the branch ports (net.ipv4.ip_local_reserved_ports)", "min", lo, "max", hi)
	}
}

func (a *settingsApplier) applyCoreAtomics(v map[string]string) {
	d, _ := time.ParseDuration(v["branch.default_ttl"])
	a.defaultTTL.Store(int64(d))
	d, _ = time.ParseDuration(v["console.session_ttl"])
	a.sessionTTL.Store(int64(d))
	if pw := v["branch.open_password"]; validOpenPassword(pw) {
		a.openPassword.Store(pw)
	}
	storePositiveDuration(&a.anonTTL, v["branch.anonymous_ttl"])
	storeNonNegativeInt(&a.anonMax, v["branch.anonymous_max"])
	storeNonNegativeInt(&a.anonRate, v["branch.anonymous_rate"])
	storeNonNegativeInt(maxCheckpoints, v["branch.max_checkpoints"])
	storeQuotaGiB(refQuotaGB, v["branch.refquota_gb"])
	storeQuotaGiB(quotaBranchGB, v["quota.branch_gb"])
	storeQuotaGiB(quotaUserGB, v["quota.user_gb"])
	storeQuotaGiB(quotaTeamGB, v["quota.team_gb"])
	if m, err := domain.ParseQuotaOverrides(v["quota.user_limits"]); err == nil {
		quotaUserLimits.Store(m)
	}
	if m, err := domain.ParseQuotaOverrides(v["quota.team_limits"]); err == nil {
		quotaTeamLimits.Store(m)
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v["quota.warn_percent"])); err == nil && n >= 1 && n <= 100 {
		quotaWarnPercent.Store(int64(n))
	} else if strings.TrimSpace(v["quota.warn_percent"]) == "" {
		quotaWarnPercent.Store(domain.DefaultQuotaWarnPercent)
	}
	quotaHardLimit.Store(v["quota.hard_limit"] == "true")
	if d, err := time.ParseDuration(strings.TrimSpace(v["usage.collect_interval"])); err == nil && d > 0 {
		usageCollectEvery.Store(int64(d))
	}
	storeNonNegativeInt(maxPerUser, v["branch.max_per_user"])
	storeNonNegativeInt(refreshMaxGB, v["base.refresh_max_gb"])
	d, _ = time.ParseDuration(v["branch.max_ttl"])
	maxBranchTTL.Store(int64(max(d, 0)))
	d, _ = time.ParseDuration(strings.TrimSpace(v["auto_pause.idle_after"]))
	autoPauseIdleAfter.Store(int64(max(d, 0)))
	prevInterval := autoPauseCheckInterval.Load()
	storePositiveDuration(autoPauseCheckInterval, v["auto_pause.check_interval"])
	if autoPauseCheckInterval.Load() != prevInterval {
		select {
		case autoPauseKick <- struct{}{}:
		default:
		}
	}
	pruneSnapshots.Store(v["base.prune_snapshots"] != "false")
	updateAutoCheck.Store(v["update.auto_check"] == "true")
	closed, _ := strconv.ParseBool(v["audit.fail_closed"])
	a.auditFailClosed.Store(closed)
	if d, err := time.ParseDuration(v["backup.interval"]); err == nil && d >= 0 {
		backupEvery.Store(int64(d))
	}
	if n, err := strconv.Atoi(v["backup.keep"]); err == nil && n > 0 {
		backupKeep.Store(int64(n))
	}
}

func storePositiveDuration(dst *atomic.Int64, raw string) {
	if d, err := time.ParseDuration(strings.TrimSpace(raw)); err == nil && d > 0 {
		dst.Store(int64(d))
	}
}

func storeNonNegativeInt(dst *atomic.Int64, raw string) {
	if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
		dst.Store(int64(n))
	}
}

func storeQuotaGiB(dst *atomic.Int64, raw string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		dst.Store(0)
		return
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n >= 0 && n <= maxQuotaGiB {
		dst.Store(n)
	}
}

func (a *settingsApplier) applyBackupDir(dir string) {
	if dir == "" {
		backupPath.Store("")
		a.cfgMu.Lock()
		delete(a.applied, "core:backup.dir.err")
		a.cfgMu.Unlock()
		return
	}
	if err := backupdir.ValidatePath(dir); err != nil {
		backupPath.Store("")
		a.cfgMu.Lock()
		seenErr := a.applied["core:backup.dir.err"]
		if seenErr != dir {
			a.applied["core:backup.dir.err"] = dir
		}
		a.cfgMu.Unlock()
		if seenErr != dir {
			a.log.Warn("ignoring invalid backup.dir setting", "dir", dir, "err", err)
		}
		return
	}
	backupPath.Store(dir)
	a.cfgMu.Lock()
	delete(a.applied, "core:backup.dir.err")
	a.cfgMu.Unlock()
}

func (a *settingsApplier) applyNotifySettings(v map[string]string) {
	notifySlack.Store(v["notify.slack_url"])
	notifyWebhook.Store(v["notify.webhook_url"])
	notifySecret.Store(v["notify.webhook_secret"])
	if d, err := time.ParseDuration(v["notify.expiry_warning"]); err == nil && d >= 0 {
		notifyWarn.Store(int64(d))
	}
	if mb, err := strconv.ParseInt(v["upload.max_mb"], 10, 64); err == nil && mb > 0 {
		uploadMaxBytes.Store(mb << 20)
	}
	storePositiveDuration(clusterJoinTokenTTL, v["cluster.join_token_ttl"])
}

func (a *settingsApplier) resolvePublicOrigin(rawSetting string) string {
	if pub, err := domain.ValidatePublicOrigin(rawSetting); err == nil && pub != "" {
		return pub
	}
	if p, err := domain.ValidatePublicOrigin(a.cfg.Console.PublicURL); err == nil && p != "" {
		return p
	}
	av, err := a.set.Values(a.ctx, "auth")
	if err != nil {
		return ""
	}
	for _, raw := range []string{av["public_url"], av["sso_public_url"]} {
		if p, serr := domain.ValidatePublicOrigin(raw); serr == nil && p != "" {
			return p
		}
	}
	return ""
}

func (a *settingsApplier) configureModules() {
	core, _ := a.set.Values(a.ctx, settings.CoreScope)
	// Modules older than Free read _trial to run without a key; give them
	// today so they keep working until they are updated. Current modules
	// and the core ignore it.
	trial := time.Now().UTC().Truncate(24 * time.Hour).Format(time.RFC3339)
	tasks := a.collectModuleTasks(core, trial)
	if len(tasks) > 0 {
		a.runModuleTasks(tasks, moduleCallTimeout)
	}
}

func (a *settingsApplier) collectModuleTasks(core map[string]string, trial string) []moduleCfgTask {
	var tasks []moduleCfgTask
	for _, m := range a.mods {
		if m.Module.Configurable == nil {
			continue
		}
		v, err := a.set.Values(a.ctx, m.Info.Name)
		if err != nil {
			v = map[string]string{} // a module without settings still gets the licence
		}
		v[ext.LicenseKey], v[ext.NodesKey], v[ext.TrialKey], v[ext.AuditFailClosedKey] =
			core["license.key"], strconv.Itoa(a.nodes()), trial, strconv.FormatBool(a.auditFailClosed.Load())
		b, _ := json.Marshal(v)
		payload := string(b)
		a.cfgMu.Lock()
		busy := a.inFlight[m.Info.Name]
		donePayload := a.applied[m.Info.Name]
		if !busy && donePayload != payload {
			a.inFlight[m.Info.Name] = true
			tasks = append(tasks, moduleCfgTask{mod: m, values: v, payload: payload})
		}
		a.cfgMu.Unlock()
	}
	return tasks
}

func (a *settingsApplier) runModuleTasks(tasks []moduleCfgTask, timeout time.Duration) {
	var wg sync.WaitGroup
	for _, t := range tasks {
		wg.Add(1)
		go func(t moduleCfgTask) {
			defer wg.Done()
			a.runOneModuleTask(t, timeout)
		}(t)
	}
	if waitGroupTimeout(a.ctx, &wg, timeout+50*time.Millisecond) {
		a.reportModuleTimeouts(tasks, timeout)
	}
}

func (a *settingsApplier) runOneModuleTask(t moduleCfgTask, timeout time.Duration) {
	callCtx, cancel := context.WithTimeout(a.ctx, timeout)
	err := t.mod.Module.Configurable.Configure(callCtx, t.values)
	cancel()
	a.cfgMu.Lock()
	delete(a.inFlight, t.mod.Info.Name)
	if err == nil {
		a.applied[t.mod.Info.Name] = t.payload
	} else {
		delete(a.applied, t.mod.Info.Name)
	}
	a.cfgMu.Unlock()
	if err != nil {
		if a.problems.set(t.mod.Info.Name, err.Error()) {
			a.log.Warn("configuring module", "module", t.mod.Info.Name, "err", err)
		}
		if t.mod.Info.Name == "tunnel" && a.tunnels != nil {
			a.tunnels.CloseAll()
		}
		return
	}
	if a.problems.set(t.mod.Info.Name, "") {
		a.log.Info("module configured", "module", t.mod.Info.Name)
	}
}

func (a *settingsApplier) reportModuleTimeouts(tasks []moduleCfgTask, timeout time.Duration) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	for _, t := range tasks {
		if a.inFlight[t.mod.Info.Name] {
			if a.problems.set(t.mod.Info.Name, fmt.Sprintf("configure timed out after %s", timeout)) {
				a.log.Warn("configuring module timed out", "module", t.mod.Info.Name, "timeout", timeout)
			}
			if t.mod.Info.Name == "tunnel" && a.tunnels != nil {
				a.tunnels.CloseAll()
			}
		}
	}
}

func newClusterModuleService(cfg config.Config, svc *dbbranch.Service, set *settings.Service, store domain.ModuleStore, rolled func(context.Context) map[string]string, rolling func(context.Context) bool, fetchModuleArt func(context.Context, string, string, string) (io.ReadCloser, error)) *module.Service {
	modCache := artifact.Cache{
		Dir:    filepath.Join(cfg.DataDir, "module-artifacts"),
		Client: artifact.NewPublicOnlyClient(),
	}
	if fetchModuleArt != nil {
		modCache.Fetch = func(ctx context.Context, a domain.Artifact) (io.ReadCloser, error) {
			return fetchModuleArt(ctx, domain.RuntimeModuleName(string(a.Ref.Engine)), a.Ref.Version, a.Arch)
		}
	}
	mgr := &module.Service{
		Store:       store,
		Packages:    apt.Packages{Run: execx.Runner{}},
		RuntimeSync: newClusterRuntimeModuleSync(cfg, storeUsageChecker{store: svc.Store}),
		Artifacts:   modCache,
		Usage:       storeUsageChecker{store: svc.Store},
		Rolled:      rolled,
		Busy:        rolling,
		Listed: func(ctx context.Context) string {
			if v, err := set.Values(ctx, settings.CoreScope); err == nil {
				return v[domain.ModulesListedSetting]
			}
			return domain.DefaultListedModulesSetting
		},
	}
	if ns, ok := svc.Store.(domain.NodeStore); ok {
		mgr.Nodes = ns.ListNodes // runtime modules wait until every node knows them
	}
	// A node that has just started holds the last snapshot, older than the
	// cluster's decisions; installing or removing a package from it restarts
	// the agent before it catches up, and so on without end.
	if cs, ok := svc.Store.(interface{ CaughtUp(context.Context) bool }); ok {
		mgr.Ready = cs.CaughtUp
	}
	return mgr
}

func wireLicensingAndSeats(ctx context.Context, cfg config.Config, svc *dbbranch.Service, srv *httpapi.Server, lic *licensing.Service, mgr *module.Service, leading func() bool, log *slog.Logger) func(context.Context, string, string, string, string) {
	notices := newNotifier(nil, cfg.Notify.AllowPrivateIPs, 0)
	notifyFn := func(ctx context.Context, event, level, subject, text string) {
		if err := notices.Publish(ctx, event, level, subject, text); err != nil {
			log.Warn("sending a notice", "event", event, "err", err)
		}
	}
	if srv.Settings == nil {
		return notifyFn
	}
	lic.Modules = mgr
	srv.Licensing = lic
	srv.AuditLicensed = lic.AuditLicensed
	// The people who use the paid modules are counted in the cluster's
	// ledger and limited by the licence's seats (usecase/seats).
	if ledger, ok := svc.Store.(domain.SeatStore); ok {
		seatSvc := &seats.Service{
			Store: ledger, Clock: time.Now, Limit: lic.Seats,
			Paid: func(context.Context) bool { return len(srv.PaidModules) > 0 },
		}
		srv.Seats = seatSvc
		if srv.Auth != nil {
			srv.Auth.AdmitNewUser = seatSvc.AdmitNewUser
			srv.Auth.ReleaseSeat = seatSvc.Release
		}
	}
	// Renewing a subscription's key is the leader's job.
	renewer := &licensing.Renewer{Service: lic, Client: &licenseclient.Client{Version: version}, Leader: leading, Log: log, Notify: notifyFn}
	// The cluster's anonymous id travels with the renewal request.
	if ids, ok := svc.Store.(domain.ClusterIDStore); ok {
		renewer.Cluster = ids
	}
	srv.Renewal = renewer
	go renewer.Run(ctx)
	return notifyFn
}

func pendingModulesFunc(store domain.ModuleStore, srv *httpapi.Server, loadedNames []string, loadedRuntimes map[string]string) func() []string {
	return func() []string {
		specs, err := store.ListModules(context.Background())
		if err != nil {
			return nil
		}
		active := loadedNames
		if srv.ActiveModules != nil {
			entries := srv.ActiveModules()
			active = make([]string, 0, len(entries))
			for _, e := range entries {
				name, _, _ := strings.Cut(e, " ")
				active = append(active, name)
			}
		}
		pending := domain.PendingModules(specs, active)
		for _, engine := range domain.PendingRuntimeModulesVersioned(specs, loadedRuntimes) {
			pending = append(pending, domain.RuntimeModuleName(engine))
		}
		return pending
	}
}

func startModuleSyncer(ctx context.Context, mgr *module.Service, problems *moduleProblems, srv *httpapi.Server, notifyFn func(context.Context, string, string, string, string), log *slog.Logger) func() {
	kick := make(chan struct{}, 1)
	syncer := &moduleSyncer{
		adopt: mgr.Adopt,
		sync:  mgr.SyncReport,
		restartAgent: func(ctx context.Context) error {
			return exec.CommandContext(ctx, "systemctl", "restart", "--no-block", "db-branch.service").Run()
		},
		problems:      problems,
		node:          srv.Node,
		bus:           srv.Bus,
		notify:        notifyFn,
		log:           log,
		baseDelay:     moduleSyncInterval,
		maxBackoff:    moduleSyncMaxBackoff,
		kickDelay:     moduleSyncKickDelay,
		failThreshold: moduleSyncFailThreshold,
	}
	go syncer.run(ctx, kick)
	return func() {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
}

const (
	moduleSyncInterval      = 30 * time.Second
	moduleSyncKickDelay     = 2 * time.Second
	moduleSyncMaxBackoff    = 30 * time.Minute
	moduleSyncFailThreshold = 2
)

type moduleSyncer struct {
	adopt         func(context.Context) error
	sync          func(context.Context) (module.SyncResult, error)
	restartAgent  func(context.Context) error
	problems      *moduleProblems
	node          string
	bus           *operation.Bus
	notify        func(ctx context.Context, event, level, subject, text string)
	log           *slog.Logger
	baseDelay     time.Duration
	maxBackoff    time.Duration
	kickDelay     time.Duration
	failThreshold int
	after         func(time.Duration) <-chan time.Time

	adopted         bool
	pendingRestart  bool
	backoffFailures int
	moduleFailures  map[string]int
	aheadWarned     map[string]string
	failReported    map[string]string
}

func (r *moduleSyncer) afterTimer(d time.Duration) <-chan time.Time {
	if r.after != nil {
		return r.after(d)
	}
	return time.After(d)
}

func (r *moduleSyncer) backoff(failures int) time.Duration {
	return retry.ExponentialDelay(r.baseDelay, r.maxBackoff, failures)
}

func (r *moduleSyncer) run(ctx context.Context, kick <-chan struct{}) {
	for {
		wait := r.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-r.afterTimer(wait):
		case <-kick:
			// Reset backoff wait when the cluster's module record changes,
			// without clearing ongoing per-module failure counts/problems.
			r.backoffFailures = 0
			// Let the request that changed the record answer first: a
			// package change restarts this agent.
			select {
			case <-ctx.Done():
				return
			case <-r.afterTimer(r.kickDelay):
			}
		}
	}
}

func (r *moduleSyncer) step(ctx context.Context) time.Duration {
	// Retried: right after a start the cluster may not accept the
	// record yet (protocol not known to be high enough).
	if !r.adopted {
		if err := r.adopt(ctx); err != nil {
			r.log.Debug("recording installed modules", "err", err)
		} else {
			r.adopted = true
		}
	}
	res, err := r.sync(ctx)
	if ctx.Err() != nil || res.Skipped {
		return r.baseDelay
	}
	keepProblems := r.handleAheadModules(ctx, res.Ahead)
	restartErr := r.maybeRestartAgent(ctx, res.RuntimeChanged)
	if err == nil && restartErr == nil {
		r.handleSyncSuccess(res, keepProblems)
		return r.baseDelay
	}
	if err == nil {
		err = fmt.Errorf("restart agent after runtime module sync: %w", restartErr)
	}
	return r.handleSyncFailure(ctx, res, err, keepProblems)
}

func (r *moduleSyncer) handleAheadModules(ctx context.Context, ahead []module.AheadModule) map[string]bool {
	keepProblems := map[string]bool{}
	seenAhead := map[string]bool{}
	for _, a := range ahead {
		seenAhead[a.Name] = true
		keepProblems[a.Name] = true
		msg := fmt.Sprintf("installed %s is newer than cluster record %s; skipping downgrade (run `db-branch module install %s --version %s` once all nodes are upgraded)", a.Installed, a.Recorded, a.Name, a.Installed)
		r.problems.setSync(a.Name, msg)
		r.warnAheadOnce(ctx, a)
	}
	for k := range r.aheadWarned {
		if !seenAhead[k] {
			delete(r.aheadWarned, k)
		}
	}
	return keepProblems
}

func (r *moduleSyncer) warnAheadOnce(ctx context.Context, a module.AheadModule) {
	sig := a.Installed + "->" + a.Recorded
	if r.aheadWarned == nil {
		r.aheadWarned = map[string]string{}
	}
	if r.aheadWarned[a.Name] == sig {
		return
	}
	r.aheadWarned[a.Name] = sig
	r.log.Warn("installed module is newer than cluster record; skipping downgrade", "module", a.Name, "installed", a.Installed, "recorded", a.Recorded)
	if r.bus != nil {
		r.bus.PublishTo(operation.Audience{Action: "module.read"}, "module.version_ahead", map[string]string{
			"node": r.node, "module": a.Name, "package": a.Package, "installed": a.Installed, "recorded": a.Recorded,
		})
	}
	if r.notify != nil {
		r.notify(ctx, "module.version_ahead", "warning", a.Name,
			fmt.Sprintf("Node %s runs %s %s, newer than cluster record %s; skipping downgrade. Run `db-branch module install %s --version %s` once all nodes are upgraded.", r.node, a.Package, a.Installed, a.Recorded, a.Name, a.Installed))
	}
}

func (r *moduleSyncer) maybeRestartAgent(ctx context.Context, runtimeChanged bool) error {
	if runtimeChanged {
		r.pendingRestart = true
	}
	if !r.pendingRestart || r.restartAgent == nil {
		return nil
	}
	r.log.Info("runtime modules changed; scheduling agent restart to load them")
	if rErr := r.restartAgent(ctx); rErr != nil {
		r.log.Warn("scheduling agent restart after runtime module sync", "err", rErr)
		return rErr
	}
	r.pendingRestart = false
	return nil
}

func (r *moduleSyncer) handleSyncSuccess(res module.SyncResult, keepProblems map[string]bool) {
	if r.backoffFailures > 0 || len(r.moduleFailures) > 0 {
		r.log.Info("module sync recovered", "after_failures", r.backoffFailures)
	}
	r.backoffFailures = 0
	r.moduleFailures = nil
	r.failReported = nil
	r.problems.clearSyncExcept(keepProblems)
	if res.Changed && !res.RuntimeChanged {
		r.log.Info("modules changed; the agent restarts to load them")
	}
}

func (r *moduleSyncer) handleSyncFailure(ctx context.Context, res module.SyncResult, err error, keepProblems map[string]bool) time.Duration {
	r.backoffFailures++
	wait := r.backoff(r.backoffFailures)
	r.log.Warn("installing modules", "err", err, "failures", r.backoffFailures, "retry_in", wait)

	failed := res.Failed
	if len(failed) == 0 {
		failed = []module.FailedModule{{Name: "_sync", Op: "sync", Err: err}}
	}
	if r.moduleFailures == nil {
		r.moduleFailures = map[string]int{}
	}
	if r.failReported == nil {
		r.failReported = map[string]string{}
	}
	seenFailed := map[string]bool{}
	for _, f := range failed {
		seenFailed[f.Name] = true
		r.recordModuleFailure(ctx, f, keepProblems)
	}
	pruneSeenKeys(r.moduleFailures, seenFailed)
	pruneSeenKeys(r.failReported, seenFailed)
	r.problems.clearSyncExcept(keepProblems)
	return wait
}

func (r *moduleSyncer) recordModuleFailure(ctx context.Context, f module.FailedModule, keepProblems map[string]bool) {
	r.moduleFailures[f.Name]++
	count := r.moduleFailures[f.Name]
	if count < r.failThreshold {
		return
	}
	keepProblems[f.Name] = true
	msg := fmt.Sprintf("module %s failed after %d attempts: %v", f.Op, count, f.Err)
	r.problems.setSync(f.Name, msg)
	if r.failReported[f.Name] == f.Op {
		return
	}
	r.failReported[f.Name] = f.Op
	errText := f.Err.Error()
	if r.bus != nil {
		r.bus.PublishTo(operation.Audience{Action: "module.read"}, "module.sync_failed", map[string]any{
			"node": r.node, "module": f.Name, "op": f.Op, "error": errText, "failures": count,
		})
	}
	if r.notify != nil {
		r.notify(ctx, "module.sync_failed", "error", f.Name,
			fmt.Sprintf("Module %s (%s) sync failed on %s after %d attempts: %s", f.Name, f.Op, r.node, count, errText))
	}
}

func pruneSeenKeys[V any](m map[string]V, seen map[string]bool) {
	for k := range m {
		if !seen[k] {
			delete(m, k)
		}
	}
}

// moduleKicks calls kick whenever a module.updated event arrives on bus (used
// in single-node mode where Raft does not drive cl.moduleChanged).
func moduleKicks(ctx context.Context, bus *operation.Bus, kick func()) {
	sub := bus.Subscribe(0)
	go func() {
		for {
			for open := true; open; {
				select {
				case <-ctx.Done():
					sub.Close()
					return
				case ev, ok := <-sub.Events():
					if !ok {
						open = false
					} else if ev.Type == "module.updated" {
						kick()
					}
				}
			}
			kick()
			if ctx.Err() != nil {
				return
			}
			sub = bus.Subscribe(0)
		}
	}()
}

// arcNode applies the ARC cap setting on this node and remembers why it
// could not, for the heartbeat.
type arcNode struct {
	ctl     *arccap.Controller
	problem atomic.Value // string
}

func (a *arcNode) sync(raw string, log *slog.Logger) {
	msg := ""
	if err := a.ctl.Sync(raw); err != nil {
		msg = err.Error()
	}
	if old, _ := a.problem.Load().(string); old != msg {
		a.problem.Store(msg)
		if msg != "" {
			log.Warn("applying the ZFS ARC cap", "problem", msg)
		} else {
			log.Info("ZFS ARC cap applied")
		}
	}
}

// report is the cap in effect (MB) and the problem applying the setting.
func (a *arcNode) report() (uint64, string) {
	p, _ := a.problem.Load().(string)
	return a.ctl.EffectiveMB(), p
}

// moduleProblems are the last Start/Load, Configure, or module-sync errors on
// this node (e.g. "licence expired" or sync failure), shown in the console and metrics.
type moduleProblems struct {
	mu       sync.Mutex
	start    map[string]string
	m        map[string]string
	sync     map[string]string
	onChange func()
}

func (p *moduleProblems) notifyChange() {
	if p.onChange != nil {
		p.onChange()
	}
}

func (p *moduleProblems) setIn(target *map[string]string, name, problem string) bool {
	p.mu.Lock()
	if *target == nil {
		*target = map[string]string{}
	}
	changed := (*target)[name] != problem
	if problem == "" {
		delete(*target, name)
	} else {
		(*target)[name] = problem
	}
	p.mu.Unlock()
	if changed {
		p.notifyChange()
	}
	return changed
}

// set records a module's configure problem ("" when none) and reports whether
// it changed, so it is logged once rather than at every retry.
func (p *moduleProblems) set(name, problem string) bool {
	return p.setIn(&p.m, name, problem)
}

// setStart records a module's load or start problem ("" when none).
func (p *moduleProblems) setStart(name, problem string) bool {
	return p.setIn(&p.start, name, problem)
}

// setSync records a module's sync or version-mismatch problem ("" when none).
func (p *moduleProblems) setSync(name, problem string) bool {
	return p.setIn(&p.sync, name, problem)
}

// clearSyncExcept removes sync problems for modules not in keep.
func (p *moduleProblems) clearSyncExcept(keep map[string]bool) bool {
	p.mu.Lock()
	changed := false
	for k := range p.sync {
		if !keep[k] {
			delete(p.sync, k)
			changed = true
		}
	}
	p.mu.Unlock()
	if changed {
		p.notifyChange()
	}
	return changed
}

func (p *moduleProblems) all() map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]string{}
	appendMap := func(src map[string]string) {
		for k, v := range src {
			if prev, ok := out[k]; ok && prev != "" {
				out[k] = prev + "; " + v
			} else {
				out[k] = v
			}
		}
	}
	appendMap(p.start)
	appendMap(p.m)
	appendMap(p.sync)
	return out
}

// moduleCallTimeout bounds per-module Start and Configure calls so one slow
// or hung module cannot block other modules or agent startup.
var moduleCallTimeout = 10 * time.Second

func waitGroupTimeout(ctx context.Context, wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return false
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// moduleRegistry tracks modules currently active on this node (loaded and, if
// they have a Starter, successfully started).
type moduleRegistry struct {
	mu      sync.RWMutex
	entries []string
	names   []string
	seen    map[string]bool
}

func (r *moduleRegistry) add(name, version string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	if r.seen[name] {
		return false
	}
	r.seen[name] = true
	r.names = append(r.names, name)
	r.entries = append(r.entries, name+" "+version)
	return true
}

func (r *moduleRegistry) list() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.entries...)
}

func recordLoadErrors(problems *moduleProblems, err error) {
	if err == nil || problems == nil {
		return
	}
	var walk func(error)
	walk = func(e error) {
		var le *plugin.LoadError
		if errors.As(e, &le) {
			problems.setStart(le.Name, "load failed: "+le.Err.Error())
			return
		}
		if j, ok := e.(interface{ Unwrap() []error }); ok {
			for _, sub := range j.Unwrap() {
				walk(sub)
			}
		}
	}
	walk(err)
}

type moduleStarter struct {
	mods      []*plugin.Loaded
	hostOf    func(name string) ext.Host
	reg       *moduleRegistry
	problems  *moduleProblems
	onStarted func()
	timeout   time.Duration
	log       *slog.Logger

	mu       sync.Mutex
	started  map[string]bool
	inFlight map[string]bool
	failures map[string]int
	nextTry  map[string]time.Time
}

func (s *moduleStarter) isInFlight(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFlight[name]
}

func (s *moduleStarter) startAll(ctx context.Context) {
	s.runDue(ctx, true)
}

func (s *moduleStarter) retryDue(ctx context.Context, force bool) {
	s.runDue(ctx, force)
}

func (s *moduleStarter) runDue(ctx context.Context, force bool) {
	var due []*plugin.Loaded
	now := time.Now()
	for _, m := range s.mods {
		if m.Module.Starter == nil {
			continue
		}
		s.mu.Lock()
		ok := !s.started[m.Info.Name] && !s.inFlight[m.Info.Name] && (force || now.After(s.nextTry[m.Info.Name]))
		if ok {
			if s.inFlight == nil {
				s.inFlight = map[string]bool{}
			}
			s.inFlight[m.Info.Name] = true
			due = append(due, m)
		}
		s.mu.Unlock()
	}
	if len(due) == 0 {
		return
	}
	timeout := s.timeout
	if timeout <= 0 {
		timeout = moduleCallTimeout
	}
	var wg sync.WaitGroup
	for _, m := range due {
		wg.Add(1)
		go func(m *plugin.Loaded) {
			defer wg.Done()
			h := s.hostOf(m.Info.Name)
			// A module run as an unprivileged account had its directory made before
			// its process started (plugin.Options.PrepareDir); root's is made here,
			// under the name it gave.
			if h.DataDir != "" && m.Cred == nil {
				if err := prepareModuleDir(filepath.Dir(h.DataDir), filepath.Base(h.DataDir), nil); err != nil {
					s.finishAttempt(m, fmt.Errorf("module directory: %w", err))
					return
				}
			}
			callCtx, cancel := context.WithTimeout(ctx, timeout)
			err := m.Module.Starter.Start(callCtx, h)
			cancel()
			s.finishAttempt(m, err)
		}(m)
	}
	if waitGroupTimeout(ctx, &wg, timeout+50*time.Millisecond) {
		s.mu.Lock()
		for _, m := range due {
			if s.inFlight[m.Info.Name] {
				msg := fmt.Sprintf("start timed out after %s", timeout)
				if s.problems != nil && s.problems.setStart(m.Info.Name, msg) {
					s.log.Warn("starting module timed out", "module", m.Info.Name, "timeout", timeout)
				}
			}
		}
		s.mu.Unlock()
	}
}

func (s *moduleStarter) finishAttempt(m *plugin.Loaded, err error) {
	name := m.Info.Name
	s.mu.Lock()
	delete(s.inFlight, name)
	if err == nil {
		if s.started == nil {
			s.started = map[string]bool{}
		}
		s.started[name] = true
		delete(s.failures, name)
		delete(s.nextTry, name)
		s.mu.Unlock()
		if s.reg != nil {
			s.reg.add(name, m.Info.Version)
		}
		if s.problems != nil && s.problems.setStart(name, "") {
			s.log.Info("module started", "module", name)
		}
		if s.onStarted != nil {
			s.onStarted()
		}
		return
	}
	if s.failures == nil {
		s.failures = map[string]int{}
	}
	if s.nextTry == nil {
		s.nextTry = map[string]time.Time{}
	}
	s.failures[name]++
	base := 5 * time.Second
	if errors.Is(err, context.DeadlineExceeded) {
		base = 30 * time.Second
	}
	delay := retry.ExponentialDelay(base, 5*time.Minute, s.failures[name])
	s.nextTry[name] = time.Now().Add(delay)
	s.mu.Unlock()
	if s.problems != nil && s.problems.setStart(name, "start failed: "+err.Error()) {
		s.log.Error("starting module", "module", name, "err", err)
	}
}

func (s *moduleStarter) retryLoop(ctx context.Context) {
	for {
		s.mu.Lock()
		pending := false
		for _, m := range s.mods {
			if m.Module.Starter != nil && !s.started[m.Info.Name] {
				pending = true
				break
			}
		}
		s.mu.Unlock()
		if !pending {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
			s.retryDue(ctx, false)
		}
	}
}

// wireModuleHooks lets modules configure branch servers (recording) and
// work on a branch right after a restore they started.
func wireModuleHooks(svc *dbbranch.Service, m ext.Module) {
	if o := m.ServerOptioner; o != nil {
		svc.ServerOptions = func(ctx context.Context, br domain.Branch, maintenance bool) ([]string, error) {
			opts, err := o.ServerOptions(ctx, httpapi.ServerBranchOf(br, maintenance))
			return opts.Config, err
		}
		svc.RecordNew = func(ctx context.Context, br domain.Branch) bool {
			b := httpapi.ServerBranchOf(br, false)
			b.Creating = true
			opts, err := o.ServerOptions(ctx, b)
			return err == nil && opts.Record
		}
	}
	if f := m.RestoreFinisher; f != nil {
		svc.AfterRestore = func(ctx context.Context, br domain.Branch, note string) error {
			return f.AfterRestore(ctx, httpapi.ServerBranchOf(br, true), note)
		}
	}
}

// startModules gives each module its host: node-local directory and its
// cluster-wide store (unavailable before `db-branch init`).
func startModules(ctx context.Context, a *App, cfg config.Config, node string, mods []*plugin.Loaded, branches ext.BranchHost, api func(module string) ext.ModuleAPI, users ext.UserStore, release func(context.Context, string), reg *moduleRegistry, problems *moduleProblems, onStarted func(), log *slog.Logger) *moduleStarter {
	var data domain.ModuleDataStore
	var tokens *token.Service
	if svc, err := a.Branches(); err == nil {
		data, _ = svc.Store.(domain.ModuleDataStore)
		if ts, ok := svc.Store.(domain.TokenStore); ok {
			tokens = &token.Service{Store: ts, Clock: time.Now}
		}
	}
	starter := &moduleStarter{
		mods: mods,
		hostOf: func(name string) ext.Host {
			return ext.Host{
				Node:     node,
				DataDir:  filepath.Join(cfg.DataDir, "modules", name),
				Store:    moduleStoreFor(name, data, tokens, log, release),
				Branches: branches,
				API:      api(name),
				Users:    users,
			}
		},
		reg:       reg,
		problems:  problems,
		onStarted: onStarted,
		timeout:   moduleCallTimeout,
		log:       log,
	}
	starter.startAll(ctx)
	return starter
}

func moduleStoreFor(name string, data domain.ModuleDataStore, tokens *token.Service, log *slog.Logger, release func(context.Context, string)) ext.Store {
	st := moduledata.For(data, name)
	if name != "auth" || tokens == nil {
		return st
	}
	return authUserDeleteStore{Store: st, tokens: tokens, log: log, release: release}
}

// authUserDeleteStore revokes a deleted auth-module user's personal tokens as
// soon as their "user/<email>" record is removed from the module's store.
type authUserDeleteStore struct {
	ext.Store
	tokens *token.Service
	log    *slog.Logger
	// release gives the deleted user's seat back (nil: nothing to do).
	release func(context.Context, string)
}

func (s authUserDeleteStore) Delete(ctx context.Context, key string) error {
	if err := s.Store.Delete(ctx, key); err != nil {
		return err
	}
	s.revokeIfUser(ctx, key)
	return nil
}

func (s authUserDeleteStore) revokeIfUser(ctx context.Context, key string) {
	if email, ok := strings.CutPrefix(key, "user/"); ok {
		email = strings.ToLower(strings.TrimSpace(email))
		if email != "" {
			if s.release != nil {
				s.release(ctx, "user:"+email)
			}
			if err := s.tokens.RevokeByOwner(ctx, "user:"+email); err != nil && s.log != nil {
				s.log.Warn("revoking personal tokens for deleted user", "owner", "user:"+email, "err", err)
			}
		}
	}
}

func (s authUserDeleteStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if a, ok := s.Store.(ext.AtomicStore); ok {
		return a.Get(ctx, key)
	}
	all, err := s.Store.List(ctx)
	if err != nil {
		return nil, false, err
	}
	v, ok := all[key]
	return v, ok, nil
}

func (s authUserDeleteStore) PutIfAbsent(ctx context.Context, key string, value []byte) (bool, error) {
	if a, ok := s.Store.(ext.AtomicStore); ok {
		return a.PutIfAbsent(ctx, key, value)
	}
	all, err := s.Store.List(ctx)
	if err != nil {
		return false, err
	}
	if _, exists := all[key]; exists {
		return false, nil
	}
	return true, s.Store.Put(ctx, key, value)
}

func (s authUserDeleteStore) Take(ctx context.Context, key string) ([]byte, bool, error) {
	if a, ok := s.Store.(ext.AtomicStore); ok {
		v, ok, err := a.Take(ctx, key)
		if err == nil && ok {
			s.revokeIfUser(ctx, key)
		}
		return v, ok, err
	}
	all, err := s.Store.List(ctx)
	if err != nil {
		return nil, false, err
	}
	v, ok := all[key]
	if !ok {
		return nil, false, nil
	}
	if err := s.Delete(ctx, key); err != nil {
		return nil, false, err
	}
	return v, true, nil
}

func (s authUserDeleteStore) Stamp(ctx context.Context) (string, error) {
	if sp, ok := s.Store.(interface{ Stamp(context.Context) (string, error) }); ok {
		return sp.Stamp(ctx)
	}
	return "", nil
}

// attachMaskers makes the masker modules available by name, governed by
// the (first) module with a mask policy.
func attachMaskers(a *App, mods []*plugin.Loaded, combined ext.Module, launcher maskLauncher) {
	svc, err := a.Branches()
	if err != nil {
		return
	}
	svc.Maskers = map[string]domain.Masker{}
	for _, m := range mods {
		if m.Module.Masker != nil {
			svc.Maskers[m.Info.Name] = modmask.Masker{M: m.Module.Masker}
		}
	}
	if combined.MaskPolicy != nil {
		svc.MaskPolicy = modmask.Policy{P: combined.MaskPolicy}
	}
	if combined.RefreshFollower != nil {
		launcher.svc = svc
		svc.Follower, svc.Launcher = modmask.Follower{F: combined.RefreshFollower}, launcher
		svc.Logf = func(format string, args ...any) { launcher.log.Warn(fmt.Sprintf(format, args...)) }
	}
}

// maskLauncher starts the mask runs that follow a refresh as base.mask
// operations, like the ones the API starts.
type maskLauncher struct {
	svc       *dbbranch.Service
	ops       *operation.Manager
	log       *slog.Logger
	node      string
	remote    func(ctx context.Context, node string, req dbbranch.MaskRequest) error
	published func(domain.Name)
}

func (l maskLauncher) Busy(target domain.Name) bool {
	_, busy := l.ops.Active("base", target.String())
	return busy
}

func (l maskLauncher) Start(node string, req dbbranch.MaskRequest) error {
	if node != "" && node != l.node {
		return l.remote(context.Background(), node, req) // the target's node runs it
	}
	_, err := l.ops.Start("base.mask", operation.Target{Resource: "base", Name: req.Target.String()},
		func(ctx context.Context, report func(string)) error {
			_, err := l.svc.MaskBase(ctx, req, report)
			if err != nil {
				l.log.Error("mask after a refresh failed", "target", req.Target.String(), "source", req.Source.String(), "err", err)
			}
			l.published(req.Target)
			return err
		})
	return err
}

// attachStorage gives a node set up on a module's storage (db-branch init
// --storage) that module's storage, once it is loaded.
func attachStorage(ctx context.Context, a *App, mods []*plugin.Loaded, log *slog.Logger) {
	if a.modStorage == nil {
		return
	}
	svc, err := a.Branches()
	if err != nil {
		return
	}
	for _, m := range mods {
		if m.Info.Name != a.modStorage.Module || m.Module.Storage == nil {
			continue
		}
		a.modStorage.Attach(m.Module.Storage)
		if m.Module.SharedStorage {
			svc.Shared = a.modStorage
		}
		log.Info("using module storage", "module", m.Info.Name, "shared", m.Module.SharedStorage)
		return
	}
	log.Warn("storage module not loaded: bases and branches are unavailable until it is installed", "module", a.modStorage.Module)
}

// moduleServiceCredential resolves the account of a module declared
// privilege "service" (the database service user, which the package creates)
// or "isolated" (an account of its own, created the first time it is needed:
// a package install does not touch accounts beyond its own). A module whose
// account cannot be had does not start; it is never run as root instead.
func moduleServiceCredential(log *slog.Logger) func(user string) (*syscall.Credential, error) {
	users := &sysuser.Users{}
	return func(user string) (*syscall.Credential, error) {
		if strings.HasPrefix(user, domain.ModuleUserPrefix) {
			created, uid, gid, err := users.EnsureSystemUser(context.Background(), user)
			if err != nil {
				return nil, err
			}
			if created {
				log.Info("created a module account", "user", user, "uid", uid, "gid", gid)
			}
		}
		// No Groups: the module starts with none of the agent's.
		return plugin.LookupCredential(user)
	}
}

// prepareModuleDir gives a module its node-local directory, owned by the
// account the module runs as: the agent's own (root) when cred is nil.
func prepareModuleDir(root, name string, cred *syscall.Credential) error {
	uid, gid := os.Geteuid(), os.Getegid()
	if cred != nil {
		uid, gid = int(cred.Uid), int(cred.Gid)
	}
	return fsutil.EnsureModuleDir(root, name, uid, gid)
}

// seatReleaser gives a deleted module user's seat back to the ledger. srv.Seats
// is wired after the modules start, so it is looked up when a user is deleted.
func seatReleaser(srv *httpapi.Server, log *slog.Logger) func(context.Context, string) {
	return func(ctx context.Context, id string) {
		if r, ok := srv.Seats.(interface {
			Release(context.Context, string) error
		}); ok {
			if err := r.Release(ctx, id); err != nil && log != nil {
				log.Warn("could not give the seat back to the ledger", "user", id, "err", err)
			}
		}
	}
}
