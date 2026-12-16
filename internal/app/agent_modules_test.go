package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/arccap"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/module"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"github.com/db-branch/db-branch/internal/usecase/settings"
	"github.com/db-branch/db-branch/internal/usecase/token"
	"github.com/db-branch/db-branch/internal/usecase/usage"
	"github.com/db-branch/db-branch/pkg/ext"
	"github.com/db-branch/db-branch/pkg/ext/plugin"
)

func TestWireModulesAndSettings_backupDirの危険なパスを拒否する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	// Pre-populate an invalid backup.dir as if upgraded from an older version.
	if err := st.PutSettings(ctx, settings.CoreScope, map[string]string{"backup.dir": "/etc"}); err != nil {
		t.Fatal(err)
	}

	svc := &dbbranch.Service{Store: st}
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	backupPath.Store("")
	t.Cleanup(func() { backupPath.Store("") })

	wire := func() {
		wCtx, wCancel := context.WithCancel(ctx)
		_ = wireModulesAndSettings(wCtx, cfg, svc, srv, nil, nil, nil, nil,
			func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
		wCancel()
	}

	wire()

	// Pre-existing invalid setting must not be applied to backupPath.
	if got, _ := backupPath.Load().(string); got != "" {
		t.Errorf("backupPath = %q after invalid stored setting, want empty", got)
	}

	// Putting a dangerous path through settings service must be rejected.
	for _, bad := range []string{"/", "/etc", "/var/lib", "/var/run/db-branch", "/root/.ssh", "relative/path", "/var/backups/../etc"} {
		if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"backup.dir": bad}); !errors.Is(err, settings.ErrInvalid) {
			t.Errorf("Put(backup.dir=%q) = %v, want ErrInvalid", bad, err)
		}
	}

	// Putting a valid path succeeds and is picked up by wireModulesAndSettings.
	valid := filepath.Join(t.TempDir(), "backups")
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"backup.dir": valid}); err != nil {
		t.Fatalf("Put valid backup.dir: %v", err)
	}
	wire()
	if got, _ := backupPath.Load().(string); got != valid {
		t.Errorf("backupPath = %q, want %q", got, valid)
	}

	// Clearing resets back to default empty.
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"backup.dir": ""}); err != nil {
		t.Fatalf("Put empty backup.dir: %v", err)
	}
	wire()
	if got, _ := backupPath.Load().(string); got != "" {
		t.Errorf("backupPath after clear = %q, want empty", got)
	}
}

func TestResourceLimits_設定値がサービスの上限に変換され既定は無制限(t *testing.T) {
	refQuotaGB.Store(0)
	maxPerUser.Store(0)
	maxBranchTTL.Store(0)
	quotaBranchGB.Store(0)
	quotaUserGB.Store(0)
	quotaTeamGB.Store(0)
	quotaWarnPercent.Store(domain.DefaultQuotaWarnPercent)
	quotaHardLimit.Store(false)
	quotaUserLimits.Store(map[string]uint64(nil))
	quotaTeamLimits.Store(map[string]uint64(nil))

	defaultWant := dbbranch.Limits{Disk: domain.DiskLimits{WarnPercent: domain.DefaultQuotaWarnPercent}}
	if got := resourceLimits(); !reflect.DeepEqual(got, defaultWant) {
		t.Errorf("default = %+v, want %+v", got, defaultWant)
	}
	refQuotaGB.Store(2)
	maxPerUser.Store(5)
	maxBranchTTL.Store(int64(48 * time.Hour))
	quotaBranchGB.Store(10)
	quotaUserGB.Store(20)
	quotaTeamGB.Store(30)
	quotaWarnPercent.Store(85)
	quotaHardLimit.Store(true)
	quotaUserLimits.Store(map[string]uint64{"alice": 50 << 30})
	quotaTeamLimits.Store(map[string]uint64{"pay": 80 << 30})
	t.Cleanup(func() {
		refQuotaGB.Store(0)
		maxPerUser.Store(0)
		maxBranchTTL.Store(0)
		quotaBranchGB.Store(0)
		quotaUserGB.Store(0)
		quotaTeamGB.Store(0)
		quotaWarnPercent.Store(domain.DefaultQuotaWarnPercent)
		quotaHardLimit.Store(false)
		quotaUserLimits.Store(map[string]uint64(nil))
		quotaTeamLimits.Store(map[string]uint64(nil))
	})
	want := dbbranch.Limits{
		RefQuotaBytes:      2 << 30,
		MaxBranchesPerUser: 5,
		MaxTTL:             48 * time.Hour,
		Disk: domain.DiskLimits{
			BranchBytes:   10 << 30,
			UserBytes:     20 << 30,
			TeamBytes:     30 << 30,
			UserOverrides: map[string]uint64{"alice": 50 << 30},
			TeamOverrides: map[string]uint64{"pay": 80 << 30},
			WarnPercent:   85,
			HardLimit:     true,
		},
	}
	if got := resourceLimits(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	keys := map[string]string{}
	for _, s := range coreSettings(config.Default()) {
		keys[s.Key] = s.Default
	}
	for _, k := range []string{
		"base.refresh_max_gb", "branch.refquota_gb", "branch.max_per_user", "branch.max_ttl", "cluster.join_token_ttl",
		"quota.branch_gb", "quota.user_gb", "quota.team_gb", "quota.user_limits", "quota.team_limits", "quota.warn_percent", "quota.hard_limit", "usage.collect_interval",
	} {
		if _, ok := keys[k]; !ok {
			t.Errorf("setting %s is not declared", k)
		}
	}
}

func TestWireModulesAndSettings_clusterJoinTokenTTLを検証し反映する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	svc := &dbbranch.Service{Store: st}
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	prev := clusterJoinTokenTTL.Load()
	t.Cleanup(func() { clusterJoinTokenTTL.Store(prev) })

	wCtx, wCancel := context.WithCancel(ctx)
	_ = wireModulesAndSettings(wCtx, cfg, svc, srv, nil, nil, nil, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
	wCancel()

	if got := time.Duration(clusterJoinTokenTTL.Load()); got != 24*time.Hour {
		t.Fatalf("default clusterJoinTokenTTL = %v, want 24h", got)
	}
	for _, bad := range []string{"0s", "-1h", "soon"} {
		if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"cluster.join_token_ttl": bad}); !errors.Is(err, settings.ErrInvalid) {
			t.Errorf("Put(cluster.join_token_ttl=%q) = %v, want ErrInvalid", bad, err)
		}
	}
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"cluster.join_token_ttl": "2h"}); err != nil {
		t.Fatalf("Put valid cluster.join_token_ttl: %v", err)
	}
	wCtx2, wCancel2 := context.WithCancel(ctx)
	_ = wireModulesAndSettings(wCtx2, cfg, svc, srv, nil, nil, nil, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
	wCancel2()
	if got := time.Duration(clusterJoinTokenTTL.Load()); got != 2*time.Hour {
		t.Errorf("updated clusterJoinTokenTTL = %v, want 2h", got)
	}
}

func TestWireModulesAndSettings_エンジン別メモリ固定分を検証しサービスへ反映する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	svc := &dbbranch.Service{
		Store: st, Node: "node1", Clock: time.Now,
		HostMemory: func() (uint64, uint64) { return 1024, 0 }, // 768 MiB budget
	}
	pgName, _ := domain.ParseName("pg")
	b1Name, _ := domain.ParseName("b1")
	b2Name, _ := domain.ParseName("b2")
	_ = st.PutBase(ctx, domain.Base{
		Name: pgName, Node: "node1", Status: domain.BaseReady,
		Runtime:   domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"},
		Snapshots: []domain.BaseSnapshot{{Name: "s1", CreatedAt: time.Now()}},
	})
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	wCtx, wCancel := context.WithCancel(ctx)
	_ = wireModulesAndSettings(wCtx, cfg, svc, srv, nil, nil, nil, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
	wCancel()

	for _, key := range []string{"branch.mysql_overhead_mb", "branch.mariadb_overhead_mb", "branch.postgres_overhead_mb"} {
		if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{key: "-1"}); !errors.Is(err, settings.ErrInvalid) {
			t.Errorf("Put(%s=-1) = %v, want ErrInvalid", key, err)
		}
	}
	// Default postgres overhead is 64 MiB -> 128+64 = 192 MiB fits in 768 MiB.
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: b1Name, Base: pgName}); err != nil {
		t.Fatalf("default postgres overhead should fit: %v", err)
	}
	// Override postgres overhead to 700 MiB -> 128+700 = 828 > 768 -> ErrNoCapacity.
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"branch.postgres_overhead_mb": "700"}); err != nil {
		t.Fatal(err)
	}
	wCtx2, wCancel2 := context.WithCancel(ctx)
	_ = wireModulesAndSettings(wCtx2, cfg, svc, srv, nil, nil, nil, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
	wCancel2()
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: b2Name, Base: pgName}); !errors.Is(err, domain.ErrNoCapacity) {
		t.Fatalf("overridden postgres overhead should reject: %v", err)
	}

	// Also verify mysql and mariadb overhead overrides apply to placement.
	myName, _ := domain.ParseName("my")
	mdbName, _ := domain.ParseName("mdb")
	bMy, _ := domain.ParseName("bmy")
	bMdb, _ := domain.ParseName("bmdb")
	_ = st.PutBase(ctx, domain.Base{
		Name: myName, Node: "node1", Status: domain.BaseReady,
		Runtime:   domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"},
		Snapshots: []domain.BaseSnapshot{{Name: "s1", CreatedAt: time.Now()}},
	})
	_ = st.PutBase(ctx, domain.Base{
		Name: mdbName, Node: "node1", Status: domain.BaseReady,
		Runtime:   domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.2"},
		Snapshots: []domain.BaseSnapshot{{Name: "s1", CreatedAt: time.Now()}},
	})
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{
		"branch.mysql_overhead_mb":   "700",
		"branch.mariadb_overhead_mb": "700",
	}); err != nil {
		t.Fatal(err)
	}
	wCtx3, wCancel3 := context.WithCancel(ctx)
	_ = wireModulesAndSettings(wCtx3, cfg, svc, srv, nil, nil, nil, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
	wCancel3()
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMy, Base: myName}); !errors.Is(err, domain.ErrNoCapacity) {
		t.Fatalf("overridden mysql overhead should reject: %v", err)
	}
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMdb, Base: mdbName}); !errors.Is(err, domain.ErrNoCapacity) {
		t.Fatalf("overridden mariadb overhead should reject: %v", err)
	}
}

func TestWireModulesAndSettings_mysqlProfileを検証し既定固定分と上書きを切り替える(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	// Budget: 512 * 0.75 = 384 MiB (or enough for 128+light, less than 128+448=576).
	perLight := uint64(128 + domain.DefaultMySQLOverheadMB)
	hostMB := (perLight*4 + 3) / 3
	if hostMB*3/4 >= 576 {
		t.Fatalf("test assumes light (%d) < standard (448)", domain.DefaultMySQLOverheadMB)
	}
	svc := &dbbranch.Service{
		Store: st, Node: "node1", Clock: time.Now,
		HostMemory: func() (uint64, uint64) { return hostMB, 0 },
	}
	myName, _ := domain.ParseName("my")
	mdbName, _ := domain.ParseName("mdb")
	bMy, _ := domain.ParseName("bmy")
	bMdb, _ := domain.ParseName("bmdb")
	_ = st.PutBase(ctx, domain.Base{
		Name: myName, Node: "node1", Status: domain.BaseReady,
		Runtime:   domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"},
		Snapshots: []domain.BaseSnapshot{{Name: "s1", CreatedAt: time.Now()}},
	})
	_ = st.PutBase(ctx, domain.Base{
		Name: mdbName, Node: "node1", Status: domain.BaseReady,
		Runtime:   domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"},
		Snapshots: []domain.BaseSnapshot{{Name: "s1", CreatedAt: time.Now()}},
	})
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	applyNow := func() {
		wCtx, wCancel := context.WithCancel(ctx)
		_ = wireModulesAndSettings(wCtx, cfg, svc, srv, nil, nil, nil, nil,
			func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
		wCancel()
	}
	applyNow()

	vals, err := srv.Settings.Values(ctx, settings.CoreScope)
	if err != nil {
		t.Fatal(err)
	}
	if vals["branch.mysql_profile"] != domain.MySQLProfileLight {
		t.Fatalf("default branch.mysql_profile = %q, want %q", vals["branch.mysql_profile"], domain.MySQLProfileLight)
	}
	if vals["branch.mysql_performance_schema"] != "false" {
		t.Fatalf("default branch.mysql_performance_schema = %q, want %q", vals["branch.mysql_performance_schema"], "false")
	}
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"branch.mysql_profile": "fast"}); !errors.Is(err, settings.ErrInvalid) {
		t.Fatalf("Put(branch.mysql_profile=fast) = %v, want ErrInvalid", err)
	}
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"branch.mysql_performance_schema": "maybe"}); !errors.Is(err, settings.ErrInvalid) {
		t.Fatalf("Put(branch.mysql_performance_schema=maybe) = %v, want ErrInvalid", err)
	}

	// Default light (performance_schema=false) fits in hostMB.
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMy, Base: myName}); err != nil {
		t.Fatalf("light MySQL should fit: %v", err)
	}
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMdb, Base: mdbName}); err != nil {
		t.Fatalf("light MariaDB should fit: %v", err)
	}

	// Turning on branch.mysql_performance_schema on light adds performance_schema overhead -> rejected.
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"branch.mysql_performance_schema": "true"}); err != nil {
		t.Fatal(err)
	}
	applyNow()
	wantLightPS := fmt.Sprintf("%d MiB needed (mysql)", 128+domain.DefaultMySQLOverheadMB+domain.DefaultMySQLPerfSchemaOverheadMB)
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMy, Base: myName}); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), wantLightPS) {
		t.Fatalf("light MySQL with PS=true err = %v, want %q", err, wantLightPS)
	}
	wantMariaPS := fmt.Sprintf("%d MiB needed (mariadb)", 128+domain.DefaultMariaDBOverheadMB+domain.DefaultMariaDBPerfSchemaOverheadMB)
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMdb, Base: mdbName}); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), wantMariaPS) {
		t.Fatalf("light MariaDB with PS=true err = %v, want %q", err, wantMariaPS)
	}

	// Switch to standard with PS=true -> 576 MiB needed -> rejected for both MySQL and MariaDB.
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"branch.mysql_profile": domain.MySQLProfileStandard}); err != nil {
		t.Fatal(err)
	}
	applyNow()
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMy, Base: myName}); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "576 MiB needed (mysql)") {
		t.Fatalf("standard MySQL should reject with 576 MiB: %v", err)
	}
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMdb, Base: mdbName}); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "576 MiB needed (mariadb)") {
		t.Fatalf("standard MariaDB should reject with 576 MiB: %v", err)
	}

	// Switch PS=false on standard -> uses DefaultMySQLStandardNoPSOverheadMB.
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"branch.mysql_performance_schema": "false"}); err != nil {
		t.Fatal(err)
	}
	applyNow()
	wantStdNoPS := fmt.Sprintf("%d MiB needed (mysql)", 128+domain.DefaultMySQLStandardNoPSOverheadMB)
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMy, Base: myName}); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), wantStdNoPS) {
		t.Fatalf("standard MySQL PS=false err = %v, want %q", err, wantStdNoPS)
	}

	// Explicit overhead override beats profile + performance_schema.
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"branch.mysql_overhead_mb": "100", "branch.mysql_performance_schema": "true"}); err != nil {
		t.Fatal(err)
	}
	applyNow()
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMy, Base: myName}); err != nil {
		t.Fatalf("explicit mysql_overhead_mb=100 should fit even on standard+PS: %v", err)
	}

	// Clearing explicit overhead returns to standard+PS (576 -> rejected).
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{"branch.mysql_overhead_mb": ""}); err != nil {
		t.Fatal(err)
	}
	applyNow()
	if _, err := svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: bMy, Base: myName}); !errors.Is(err, domain.ErrNoCapacity) {
		t.Fatalf("cleared mysql_overhead_mb on standard+PS should reject: %v", err)
	}
}

type fakeAppPackages struct {
	search map[string]string
}

func (f fakeAppPackages) Installed(context.Context, string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (f fakeAppPackages) Candidate(context.Context, string) (string, error) { return "", nil }
func (f fakeAppPackages) Search(context.Context, string) (map[string]string, error) {
	return f.search, nil
}
func (f fakeAppPackages) Install(context.Context, string, string) error { return nil }
func (f fakeAppPackages) Remove(context.Context, string) error          { return nil }

func TestWireModulesAndSettings_modulesListedを検証しModuleAdminの一覧に反映する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	svc := &dbbranch.Service{Store: st}
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	wCtx, wCancel := context.WithCancel(ctx)
	_ = wireModulesAndSettings(wCtx, cfg, svc, srv, nil, nil, nil, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
	defer wCancel()

	vals, err := srv.Settings.Values(ctx, settings.CoreScope)
	if err != nil {
		t.Fatal(err)
	}
	if vals[domain.ModulesListedSetting] != domain.DefaultListedModulesSetting {
		t.Fatalf("default %s = %q, want %q", domain.ModulesListedSetting, vals[domain.ModulesListedSetting], domain.DefaultListedModulesSetting)
	}

	for _, bad := range []string{"   ", "audit,", "Bad", "rt-clickhouse"} {
		if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{domain.ModulesListedSetting: bad}); !errors.Is(err, settings.ErrInvalid) {
			t.Errorf("Put(%s=%q) = %v, want ErrInvalid", domain.ModulesListedSetting, bad, err)
		}
	}

	mgr, ok := srv.ModuleAdmin.(*module.Service)
	if !ok {
		t.Fatalf("ModuleAdmin type = %T, want *module.Service", srv.ModuleAdmin)
	}
	// The wired service is shared with background goroutines started by
	// wireModulesAndSettings, so do not swap its Packages (a data race):
	// probe a copy that keeps the wired Listed setting.
	mgr = &module.Service{Listed: mgr.Listed, Packages: fakeAppPackages{search: map[string]string{
		"db-branch-audit":    "Audit",
		"db-branch-auth":     "Auth",
		"db-branch-history":  "History",
		"db-branch-proxysql": "ProxySQL",
		"db-branch-diff":     "Diff",
		"db-branch-masking":  "Masking",
	}}}

	// Default listed: 4 modules; Available (for licensing) still sees all 6 (a discontinued module is dropped from the list shown).
	listed, err := mgr.ListedAvailable(ctx)
	if err != nil || len(listed) != 4 || listed["diff"] != "" {
		t.Fatalf("default ListedAvailable = %v %v", listed, err)
	}
	allAvail, err := mgr.Available(ctx)
	if err != nil || len(allAvail) != 6 || allAvail["diff"] != "Diff" {
		t.Fatalf("Available = %v %v", allAvail, err)
	}

	// Updating modules.listed takes effect immediately.
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{domain.ModulesListedSetting: "audit, history, diff"}); err != nil {
		t.Fatalf("Put custom modules.listed: %v", err)
	}
	listed, err = mgr.ListedAvailable(ctx)
	if err != nil || len(listed) != 2 || listed["audit"] == "" || listed["history"] == "" || listed["diff"] != "" {
		t.Fatalf("custom ListedAvailable = %v %v", listed, err)
	}

	// Wildcard "*" shows all offered modules (discontinued ones stay hidden).
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{domain.ModulesListedSetting: "*"}); err != nil {
		t.Fatalf("Put wildcard modules.listed: %v", err)
	}
	listed, err = mgr.ListedAvailable(ctx)
	if err != nil || len(listed) != 4 {
		t.Fatalf("wildcard ListedAvailable = %v %v", listed, err)
	}

	// Empty resets back to default.
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{domain.ModulesListedSetting: ""}); err != nil {
		t.Fatalf("Reset modules.listed: %v", err)
	}
	listed, err = mgr.ListedAvailable(ctx)
	if err != nil || len(listed) != 4 {
		t.Fatalf("reset ListedAvailable = %v %v", listed, err)
	}
}

func TestModuleSyncer_連続失敗で上限つき指数バックオフし継続時にイベントと問題を出し復旧で消す(t *testing.T) {
	ctx := context.Background()
	bus := operation.NewBus(16)
	sub := bus.Subscribe(0)
	defer sub.Close()

	var changeCalls int
	problems := &moduleProblems{m: map[string]string{}, onChange: func() { changeCalls++ }}

	var mu sync.Mutex
	var notices []string
	var syncErr error
	var syncRes module.SyncResult

	syncer := &moduleSyncer{
		adopt:         func(context.Context) error { return nil },
		sync:          func(context.Context) (module.SyncResult, error) { return syncRes, syncErr },
		problems:      problems,
		node:          "node1",
		bus:           bus,
		log:           discardLog(),
		baseDelay:     30 * time.Second,
		maxBackoff:    30 * time.Minute,
		kickDelay:     time.Millisecond,
		failThreshold: 2,
		notify: func(_ context.Context, event, level, subject, text string) {
			mu.Lock()
			defer mu.Unlock()
			notices = append(notices, event+":"+level+":"+subject+":"+text)
		},
	}

	syncErr = errors.New("apt exit 100")
	syncRes = module.SyncResult{
		Failed: []module.FailedModule{{Name: "proxysql", Package: "db-branch-proxysql", Op: "install", Err: syncErr}},
	}

	// 1st failure: backs off to 1m, no persistent-failure problem/event yet.
	if w := syncer.step(ctx); w != 1*time.Minute {
		t.Fatalf("1st failure wait = %v, want 1m", w)
	}
	if p := problems.all(); len(p) != 0 {
		t.Fatalf("1st failure set problem prematurely: %v", p)
	}

	// Expected exponential backoff sequence capped at 30m.
	wantWaits := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, want := range wantWaits {
		if w := syncer.step(ctx); w != want {
			t.Fatalf("failure %d wait = %v, want %v", i+2, w, want)
		}
	}

	// Persistent failure recorded in moduleProblems (for /v1/modules & dbbranch_module_problem) and emitted once.
	p := problems.all()
	if !strings.Contains(p["proxysql"], "install failed") {
		t.Fatalf("problems = %v, want proxysql sync failure", p)
	}
	// Configure succeeding must not wipe sync problem.
	problems.set("proxysql", "")
	if p2 := problems.all(); !strings.Contains(p2["proxysql"], "install failed") {
		t.Fatalf("configure cleared sync problem: %v", p2)
	}

	mu.Lock()
	if len(notices) != 1 || !strings.HasPrefix(notices[0], "module.sync_failed:error:proxysql:") {
		t.Errorf("notices = %v, want single module.sync_failed", notices)
	}
	mu.Unlock()

	var sseTypes []string
	for len(sub.Events()) > 0 {
		ev := <-sub.Events()
		sseTypes = append(sseTypes, ev.Type)
	}
	if len(sseTypes) != 1 || sseTypes[0] != "module.sync_failed" {
		t.Errorf("SSE events = %v, want [module.sync_failed]", sseTypes)
	}

	// Recovery resets backoff to baseDelay and clears the sync problem.
	syncErr = nil
	syncRes = module.SyncResult{}
	if w := syncer.step(ctx); w != 30*time.Second {
		t.Fatalf("recovery wait = %v, want 30s", w)
	}
	if p := problems.all(); len(p) != 0 {
		t.Fatalf("problems after recovery = %v, want empty", p)
	}
	if changeCalls == 0 {
		t.Error("onChange was not called")
	}
}

func TestModuleSyncer_先行版はバックオフせず警告とイベントと問題で知らせ解決で消す(t *testing.T) {
	ctx := context.Background()
	bus := operation.NewBus(16)
	sub := bus.Subscribe(0)
	defer sub.Close()

	problems := &moduleProblems{m: map[string]string{}}
	var notices []string
	res := module.SyncResult{
		Ahead: []module.AheadModule{{
			Name:      "proxysql",
			Package:   "db-branch-proxysql",
			Installed: "0.3.0",
			Recorded:  "0.0.0~dev20261122011940.854bd9e",
		}},
	}

	syncer := &moduleSyncer{
		adopt:         func(context.Context) error { return nil },
		sync:          func(context.Context) (module.SyncResult, error) { return res, nil },
		problems:      problems,
		node:          "node1",
		bus:           bus,
		log:           discardLog(),
		baseDelay:     30 * time.Second,
		maxBackoff:    30 * time.Minute,
		kickDelay:     time.Millisecond,
		failThreshold: 2,
		notify: func(_ context.Context, event, level, subject, text string) {
			notices = append(notices, event+":"+level+":"+subject)
		},
	}

	// Ahead does not back off and emits event once across repeated steps.
	for range 3 {
		if w := syncer.step(ctx); w != 30*time.Second {
			t.Fatalf("ahead wait = %v, want 30s", w)
		}
	}
	if p := problems.all(); !strings.Contains(p["proxysql"], "0.3.0") || !strings.Contains(p["proxysql"], "0.0.0~dev") {
		t.Fatalf("problems = %v", p)
	}
	if len(notices) != 1 || notices[0] != "module.version_ahead:warning:proxysql" {
		t.Errorf("notices = %v, want single module.version_ahead", notices)
	}
	if len(sub.Events()) != 1 || (<-sub.Events()).Type != "module.version_ahead" {
		t.Errorf("expected single module.version_ahead SSE event")
	}

	// Once cluster record aligns, problem clears.
	res.Ahead = nil
	syncer.step(ctx)
	if p := problems.all(); len(p) != 0 {
		t.Errorf("problems after aligned = %v, want empty", p)
	}
}

func TestModuleSyncer_kickでバックオフをリセットして即座に再実行する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls sync.WaitGroup
	calls.Add(2)
	var count int
	var mu sync.Mutex
	timers := make(chan chan time.Time, 4)

	syncer := &moduleSyncer{
		adopt: func(context.Context) error { return nil },
		sync: func(context.Context) (module.SyncResult, error) {
			mu.Lock()
			count++
			c := count
			mu.Unlock()
			calls.Done()
			if c == 1 {
				return module.SyncResult{}, errors.New("apt failed")
			}
			return module.SyncResult{}, nil
		},
		problems:      &moduleProblems{m: map[string]string{}},
		log:           discardLog(),
		baseDelay:     30 * time.Second,
		maxBackoff:    30 * time.Minute,
		kickDelay:     0,
		failThreshold: 2,
		after: func(time.Duration) <-chan time.Time {
			ch := make(chan time.Time, 1)
			timers <- ch
			return ch
		},
	}

	kick := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		syncer.run(ctx, kick)
		close(done)
	}()

	// Wait for 1st step (failed -> waiting on timer).
	<-timers
	kick <- struct{}{}
	// Kick triggers immediate kickDelay timer, then 2nd step runs.
	ch := <-timers
	ch <- time.Now()
	calls.Wait()
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if syncer.backoffFailures != 0 || count < 2 {
		t.Errorf("backoffFailures=%d count=%d, want reset and >=2 runs", syncer.backoffFailures, count)
	}
}

func TestModuleSyncer_kick後も継続失敗はフラッピングせずモジュール別に数えBusyと混在時も維持する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	problems := &moduleProblems{m: map[string]string{}}
	var notifyCount int
	var syncRes module.SyncResult
	var syncErr error

	syncer := &moduleSyncer{
		adopt:         func(context.Context) error { return nil },
		sync:          func(context.Context) (module.SyncResult, error) { return syncRes, syncErr },
		problems:      problems,
		node:          "node1",
		log:           discardLog(),
		baseDelay:     30 * time.Second,
		maxBackoff:    30 * time.Minute,
		kickDelay:     0,
		failThreshold: 2,
		notify:        func(context.Context, string, string, string, string) { notifyCount++ },
	}

	// 1. Module A fails once, then recovers while B fails once -> B must not fire failThreshold on its 1st failure.
	syncErr = errors.New("err A")
	syncRes = module.SyncResult{Failed: []module.FailedModule{{Name: "a", Op: "install", Err: syncErr}}}
	syncer.step(ctx)
	syncErr = errors.New("err B")
	syncRes = module.SyncResult{Failed: []module.FailedModule{{Name: "b", Op: "install", Err: syncErr}}}
	syncer.step(ctx)
	if p := problems.all(); len(p) != 0 {
		t.Fatalf("B fired on its 1st failure: %v", p)
	}

	// 2. B fails 2nd time with Ahead module also present -> both B and Ahead appear, single notification.
	syncErr = errors.New("err B run 2") // different error text on same op must not re-notify
	syncRes = module.SyncResult{
		Ahead:  []module.AheadModule{{Name: "proxysql", Package: "db-branch-proxysql", Installed: "0.3.0", Recorded: "0.2.7"}},
		Failed: []module.FailedModule{{Name: "b", Op: "install", Err: syncErr}},
	}
	syncer.step(ctx)
	p := problems.all()
	if !strings.Contains(p["b"], "failed after 2 attempts") || !strings.Contains(p["proxysql"], "0.3.0") {
		t.Fatalf("mixed Ahead + Failed problems = %v", p)
	}
	if notifyCount != 2 { // 1 for proxysql ahead + 1 for b sync_failed
		t.Fatalf("notifyCount = %d, want 2", notifyCount)
	}

	// 3. Simulating kick reset (backoffFailures = 0) while B still fails must NOT clear B's problem or re-notify.
	syncer.backoffFailures = 0
	syncErr = errors.New("err B run 3")
	syncRes = module.SyncResult{
		Ahead:  []module.AheadModule{{Name: "proxysql", Package: "db-branch-proxysql", Installed: "0.3.0", Recorded: "0.2.7"}},
		Failed: []module.FailedModule{{Name: "b", Op: "install", Err: syncErr}},
	}
	if w := syncer.step(ctx); w != 1*time.Minute {
		t.Fatalf("wait after kick backoff reset = %v, want 1m", w)
	}
	if p := problems.all(); !strings.Contains(p["b"], "failed after 3 attempts") {
		t.Fatalf("problem flapped after kick: %v", p)
	}
	if notifyCount != 2 {
		t.Fatalf("re-notified on ongoing failure with varying error text: %d", notifyCount)
	}

	// 4. Busy (Skipped: true) preserves all problems and failure counts.
	syncErr = nil
	syncRes = module.SyncResult{Skipped: true}
	syncer.step(ctx)
	if p := problems.all(); !strings.Contains(p["b"], "failed after 3 attempts") || !strings.Contains(p["proxysql"], "0.3.0") {
		t.Fatalf("Busy cleared problems: %v", p)
	}

	// 5. Store-level failure (res.Failed empty) records under _sync after threshold.
	syncErr = errors.New("raft unavailable")
	syncRes = module.SyncResult{}
	syncer.step(ctx) // count 1
	syncer.step(ctx) // count 2
	if p := problems.all(); !strings.Contains(p["_sync"], "raft unavailable") {
		t.Fatalf("_sync fallback missing: %v", p)
	}
}

func TestModuleKicks_moduleUpdatedイベントだけで起動する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := operation.NewBus(10)
	var once sync.Once
	var kicked sync.WaitGroup
	kicked.Add(1)
	moduleKicks(ctx, bus, func() { once.Do(func() { kicked.Done() }) })
	bus.Publish("module.sync_failed", nil)
	bus.Publish("module.updated", map[string]string{"name": "proxysql"})
	done := make(chan struct{})
	go func() { kicked.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("module.updated did not trigger kick")
	}
}

func TestModuleStore_authモジュールがuser削除時に個人トークンを失効させる(t *testing.T) {
	ctx := context.Background()
	st := &filestore.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	toks := &token.Service{Store: st, Clock: time.Now}
	alice := ext.Principal{ID: "user:alice@example.com", Name: "alice@example.com"}
	bob := ext.Principal{ID: "user:bob@example.com", Name: "bob@example.com"}
	if _, _, err := toks.CreatePersonal(ctx, alice, "mcp", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := toks.CreatePersonal(ctx, bob, "mcp", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := toks.Create(ctx, "ci", domain.ScopeBranches, 0); err != nil {
		t.Fatal(err)
	}

	var released []string
	authStore := moduleStoreFor("auth", st, toks, discardLog(), func(_ context.Context, id string) { released = append(released, id) })
	auditStore := moduleStoreFor("audit", st, toks, discardLog(), func(_ context.Context, id string) { released = append(released, id) })
	_ = authStore.Put(ctx, "user/alice@example.com", []byte("{}"))
	_ = authStore.Put(ctx, "team/devs", []byte("{}"))
	_ = auditStore.Put(ctx, "user/bob@example.com", []byte("{}"))

	// Deleting from audit or deleting a non-user key in auth leaves tokens untouched.
	if err := auditStore.Delete(ctx, "user/bob@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := authStore.Delete(ctx, "team/devs"); err != nil {
		t.Fatal(err)
	}
	if list, _ := toks.List(ctx); len(list) != 3 {
		t.Fatalf("unexpected revoke: %+v", list)
	}

	// Deleting user/alice@example.com from auth revokes only Alice's personal tokens.
	if err := authStore.Delete(ctx, "user/alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(released) != 1 || released[0] != "user:alice@example.com" {
		t.Errorf("deleting an auth user releases their seat, and only theirs: %v", released)
	}
	aliceToks, _ := toks.ListOwned(ctx, alice.ID)
	bobToks, _ := toks.ListOwned(ctx, bob.ID)
	svcToks, _ := toks.ListService(ctx)
	if len(aliceToks) != 0 || len(bobToks) != 1 || len(svcToks) != 1 {
		t.Errorf("after auth user delete: alice=%d bob=%d svc=%d", len(aliceToks), len(bobToks), len(svcToks))
	}
	atomicAuth, ok := authStore.(ext.AtomicStore)
	if !ok {
		t.Fatal("authUserDeleteStore must implement ext.AtomicStore")
	}
	if _, _, err := atomicAuth.Get(ctx, "missing"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if putOK, err := atomicAuth.PutIfAbsent(ctx, "sso/t1", []byte("1")); err != nil || !putOK {
		t.Fatalf("PutIfAbsent: %v %v", putOK, err)
	}
	if v, ok, err := atomicAuth.Get(ctx, "sso/t1"); err != nil || !ok || string(v) != "1" {
		t.Fatalf("Get sso/t1: %q %v %v", v, ok, err)
	}
	if got, ok, err := atomicAuth.Take(ctx, "sso/t1"); err != nil || !ok || string(got) != "1" {
		t.Fatalf("Take: %q %v %v", got, ok, err)
	}
	// Take on a user/<email> key must also revoke personal API tokens.
	_ = authStore.Put(ctx, "user/bob@example.com", []byte(`{"email":"bob@example.com"}`))
	if got, ok, err := atomicAuth.Take(ctx, "user/bob@example.com"); err != nil || !ok || len(got) == 0 {
		t.Fatalf("Take user/bob: %q %v %v", got, ok, err)
	}
	if bobAfter, _ := toks.ListOwned(ctx, bob.ID); len(bobAfter) != 0 {
		t.Errorf("Take on user/bob did not revoke personal tokens: %+v", bobAfter)
	}
	stamper, ok := authStore.(interface{ Stamp(context.Context) (string, error) })
	if !ok {
		t.Fatal("authUserDeleteStore must implement Stamp")
	}
	s0, err := stamper.Stamp(ctx)
	if err != nil || s0 == "" {
		t.Fatalf("Stamp = (%q, %v)", s0, err)
	}
	if err := authStore.Put(ctx, "user/carol@example.com", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if s1, err := stamper.Stamp(ctx); err != nil || s1 == s0 {
		t.Fatalf("Stamp after Put = (%q, %v), want != %q", s1, err, s0)
	}
}

func TestSweepExpiredTokens_クラスタではリーダーだけがGCを実行する(t *testing.T) {
	ctx := context.Background()
	st := &filestore.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	toks := &token.Service{Store: st, Clock: func() time.Time { return now }}
	if _, _, err := toks.Create(ctx, "short", domain.ScopeBranches, time.Hour); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)

	// Follower does not sweep.
	sweepExpiredTokens(ctx, toks, func() bool { return false }, discardLog())
	if list, _ := toks.List(ctx); len(list) != 1 {
		t.Fatalf("follower swept tokens: %+v", list)
	}

	// Leader sweeps expired tokens.
	sweepExpiredTokens(ctx, toks, func() bool { return true }, discardLog())
	if list, _ := toks.List(ctx); len(list) != 0 {
		t.Fatalf("leader did not sweep tokens: %+v", list)
	}
}

type stubStarter struct {
	fn func(context.Context, ext.Host) error
}

func (s stubStarter) Start(ctx context.Context, h ext.Host) error { return s.fn(ctx, h) }

type stubConfigurable struct {
	fn func(context.Context, map[string]string) error
}

func (c stubConfigurable) Configure(ctx context.Context, v map[string]string) error {
	return c.fn(ctx, v)
}

func TestModuleStarter_1つのモジュールがStartでハングや失敗しても他モジュールと起動は止まらず問題を出し再試行で復旧する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	unblock := make(chan struct{})
	var failA atomicBool
	failA.Set(true)

	aStarted := make(chan struct{}, 2)
	bStarted := make(chan struct{}, 1)
	var changed atomicInt

	reg := &moduleRegistry{}
	reg.add("proxysql", "0.4.3") // no Starter -> active immediately
	problems := &moduleProblems{m: map[string]string{}, onChange: func() { changed.Add(1) }}

	mods := []*plugin.Loaded{
		{
			Info: plugin.Info{Name: "a", Version: "0.1.4", Starter: true},
			Module: ext.Module{Name: "a", Version: "0.1.4", Starter: stubStarter{fn: func(ctx context.Context, _ ext.Host) error {
				if failA.Load() {
					<-unblock
					return errors.New("transient start err")
				}
				aStarted <- struct{}{}
				return nil
			}}},
		},
		{
			Info: plugin.Info{Name: "b", Version: "0.1.4", Starter: true},
			Module: ext.Module{Name: "b", Version: "0.1.4", Starter: stubStarter{fn: func(context.Context, ext.Host) error {
				bStarted <- struct{}{}
				return nil
			}}},
		},
	}

	starter := &moduleStarter{
		mods:     mods,
		hostOf:   func(name string) ext.Host { return ext.Host{Node: "n1", DataDir: filepath.Join(t.TempDir(), name)} },
		reg:      reg,
		problems: problems,
		timeout:  50 * time.Millisecond,
		log:      discardLog(),
	}

	start := time.Now()
	starter.startAll(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("startAll blocked for %v", elapsed)
	}

	// Module B and proxysql are reported; A is missing and has a start problem.
	select {
	case <-bStarted:
	default:
		t.Fatal("module B did not start")
	}
	gotMods := reg.list()
	if strings.Join(gotMods, ",") != "proxysql 0.4.3,b 0.1.4" {
		t.Errorf("active modules = %v, want [proxysql 0.4.3 b 0.1.4]", gotMods)
	}
	if p := problems.all(); !strings.Contains(p["a"], "timed out") {
		t.Errorf("problems = %v, want timeout problem for a", p)
	}

	// Unblock first attempt (returns error), then allow retry to succeed.
	failA.Set(false)
	close(unblock)
	deadline := time.Now().Add(2 * time.Second)
	for starter.isInFlight("a") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	starter.retryDue(ctx, true)
	select {
	case <-aStarted:
	case <-time.After(time.Second):
		t.Fatal("module A did not recover on retry")
	}
	if p := problems.all(); len(p) != 0 {
		t.Errorf("problems after recovery = %v, want empty", p)
	}
	if got := reg.list(); len(got) != 3 {
		t.Errorf("active modules after recovery = %v, want 3", got)
	}
}

func TestWireModulesAndSettings_1つのモジュールがConfigureでハングしても他モジュールが設定され止まらない(t *testing.T) {
	prev := moduleCallTimeout
	moduleCallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { moduleCallTimeout = prev })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	svc := &dbbranch.Service{Store: st}
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	unblockA := make(chan struct{})
	t.Cleanup(func() { close(unblockA) })
	var bConfigured atomicInt

	mods := []*plugin.Loaded{
		{
			Info: plugin.Info{Name: "a", Version: "0.1.4", Configurable: true},
			Module: ext.Module{Name: "a", Version: "0.1.4", Configurable: stubConfigurable{fn: func(ctx context.Context, _ map[string]string) error {
				select {
				case <-unblockA:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}},
		},
		{
			Info: plugin.Info{Name: "b", Version: "0.4.3", Configurable: true},
			Module: ext.Module{Name: "b", Version: "0.4.3", Configurable: stubConfigurable{fn: func(context.Context, map[string]string) error {
				bConfigured.Add(1)
				return nil
			}}},
		},
	}

	start := time.Now()
	_ = wireModulesAndSettings(ctx, cfg, svc, srv, mods, nil, []string{"a", "b"}, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("wireModulesAndSettings blocked for %v", elapsed)
	}
	if bConfigured.Load() != 1 {
		t.Errorf("b configured %d times, want 1", bConfigured.Load())
	}
	if p := problems.all(); !strings.Contains(p["a"], "deadline exceeded") && !strings.Contains(p["a"], "timed out") {
		t.Errorf("problems = %v, want timeout for a", p)
	}
}

func TestRecordLoadErrors_LoadErrorをmoduleProblemsへ記録する(t *testing.T) {
	problems := &moduleProblems{m: map[string]string{}}
	err := errors.Join(
		&plugin.LoadError{Name: "auth", Path: "/usr/lib/db-branch/modules/auth", Err: errors.New("start timeout")},
		errors.New("generic err"),
	)
	recordLoadErrors(problems, err)
	p := problems.all()
	if !strings.Contains(p["auth"], "start timeout") {
		t.Errorf("problems = %v, want auth load error", p)
	}
}

func TestWireModulesAndSettings_audit_fail_closedがモジュールConfigureへ渡る(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	if err := st.PutSettings(ctx, "core", map[string]string{"audit.fail_closed": "true"}); err != nil {
		t.Fatal(err)
	}
	svc := &dbbranch.Service{Store: st}
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	var mu sync.Mutex
	var got map[string]string
	mods := []*plugin.Loaded{{
		Info: plugin.Info{Name: "audit", Version: "0.1.5", Configurable: true},
		Module: ext.Module{Name: "audit", Version: "0.1.5", Configurable: stubConfigurable{fn: func(_ context.Context, v map[string]string) error {
			mu.Lock()
			got = v
			mu.Unlock()
			return nil
		}}},
	}}
	_ = wireModulesAndSettings(ctx, cfg, svc, srv, mods, nil, []string{"audit"}, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)
	mu.Lock()
	first := got[ext.AuditFailClosedKey]
	mu.Unlock()
	if first != "true" {
		t.Errorf("%s = %q, want true", ext.AuditFailClosedKey, first)
	}

	// Dynamic setting update must re-configure the module with the new _audit_fail_closed value.
	if err := st.PutSettings(ctx, "core", map[string]string{"audit.fail_closed": "false"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(7 * time.Second)
	var second string
	for time.Now().Before(deadline) {
		mu.Lock()
		second = got[ext.AuditFailClosedKey]
		mu.Unlock()
		if second == "false" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if second != "false" {
		t.Errorf("after dynamic update %s = %q, want false", ext.AuditFailClosedKey, second)
	}
}

type atomicBool struct {
	v sync.Mutex
	b bool
}

func (a *atomicBool) Set(v bool) { a.v.Lock(); a.b = v; a.v.Unlock() }
func (a *atomicBool) Load() bool { a.v.Lock(); defer a.v.Unlock(); return a.b }

type atomicInt struct {
	v sync.Mutex
	n int
}

func (a *atomicInt) Add(d int) { a.v.Lock(); a.n += d; a.v.Unlock() }
func (a *atomicInt) Load() int { a.v.Lock(); defer a.v.Unlock(); return a.n }

func TestModuleServiceUser_モジュールのサービスユーザーはデータベースのサービスユーザーと同じ(t *testing.T) {
	if plugin.ServiceUser != ServiceUser {
		t.Fatalf("plugin.ServiceUser = %q, app.ServiceUser = %q", plugin.ServiceUser, ServiceUser)
	}
}

func TestModuleUserPrefix_ドメインの前置きとプラグインの前置きが一致する(t *testing.T) {
	if domain.ModuleUserPrefix != plugin.ServiceUserPrefix {
		t.Fatalf("domain.ModuleUserPrefix = %q, plugin.ServiceUserPrefix = %q", domain.ModuleUserPrefix, plugin.ServiceUserPrefix)
	}
}

func TestModuleAccount_ドメインの規則とプラグインの規則が一致する(t *testing.T) {
	for _, name := range []string{"audit", "10-test", "greenmask-mysql", "", "Audit", "a_b", "-x", "a.b", "this-name-is-far-too-long", "012345678901234567", "0123456789012345678"} {
		_, err := plugin.ServiceUserFor(name)
		if (err == nil) != domain.ValidModuleAccount(name) {
			t.Errorf("%q: plugin accepts = %v, domain accepts = %v", name, err == nil, domain.ValidModuleAccount(name))
		}
	}
}

func TestWireModulesAndSettings_Configure失敗後に元の設定へ戻してもSyncSettingsで再適用される(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	if err := st.PutSettings(ctx, "core", map[string]string{"license.key": "biz-key"}); err != nil {
		t.Fatal(err)
	}
	svc := &dbbranch.Service{Store: st}
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	var mu sync.Mutex
	var licensed bool
	mods := []*plugin.Loaded{{
		Info: plugin.Info{Name: "audit", Version: "0.1.9", Configurable: true},
		Module: ext.Module{Name: "audit", Version: "0.1.9", Configurable: stubConfigurable{fn: func(_ context.Context, v map[string]string) error {
			mu.Lock()
			defer mu.Unlock()
			if v[ext.LicenseKey] == "biz-key" {
				licensed = true
				return nil
			}
			licensed = false
			return errors.New("not recording: the audit log comes with the Business plan")
		}}},
	}}
	_ = wireModulesAndSettings(ctx, cfg, svc, srv, mods, nil, []string{"audit"}, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)

	mu.Lock()
	got := licensed
	mu.Unlock()
	if !got {
		t.Fatal("initial biz-key did not enable module")
	}

	// Transition to an unlicensed key (Configure fails).
	if err := st.PutSettings(ctx, "core", map[string]string{"license.key": "team-key"}); err != nil {
		t.Fatal(err)
	}
	srv.SyncSettings()
	mu.Lock()
	got = licensed
	mu.Unlock()
	if got {
		t.Fatal("team-key should set licensed=false")
	}

	// Revert to the original biz-key; Configure must be called again despite having succeeded earlier.
	if err := st.PutSettings(ctx, "core", map[string]string{"license.key": "biz-key"}); err != nil {
		t.Fatal(err)
	}
	srv.SyncSettings()
	mu.Lock()
	got = licensed
	mu.Unlock()
	if !got {
		t.Fatalf("after reverting to biz-key, licensed = false, problems = %v", problems.all())
	}
}

func TestWireModulesAndSettings_エンジン既定設定の検証と同期が動く(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	svc := &dbbranch.Service{Store: st}
	srv := &httpapi.Server{Auth: &auth.Service{}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	wCtx, wCancel := context.WithCancel(ctx)
	defer wCancel()
	_ = wireModulesAndSettings(wCtx, cfg, svc, srv, nil, nil, nil, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)

	// Forbidden key in engine setting must be rejected with ErrInvalid.
	for _, tc := range []struct {
		key string
		val string
	}{
		{"config.mysql", "port = 3307"},
		{"config.mariadb", "datadir = /tmp/x"},
		{"config.postgres", "shared_preload_libraries = 'evil'"},
	} {
		err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{tc.key: tc.val})
		if !errors.Is(err, settings.ErrInvalid) {
			t.Errorf("Put(%s=%q) = %v, want ErrInvalid", tc.key, tc.val, err)
		}
	}

	// Valid engine settings must succeed and sync into svc.EngineConfig on SyncSettings().
	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{
		"config.mysql":    "sql_mode = STRICT_TRANS_TABLES",
		"config.mariadb":  "max_connections = 200",
		"config.postgres": "work_mem = '32MB'",
	}); err != nil {
		t.Fatalf("Put valid engine configs: %v", err)
	}
	srv.SyncSettings()

	if got := svc.EngineConfig(domain.MySQL); got != "sql_mode = STRICT_TRANS_TABLES" {
		t.Errorf("EngineConfig(mysql) = %q", got)
	}
	if got := svc.EngineConfig(domain.MariaDB); got != "max_connections = 200" {
		t.Errorf("EngineConfig(mariadb) = %q", got)
	}
	if got := svc.EngineConfig(domain.Postgres); got != "work_mem = '32MB'" {
		t.Errorf("EngineConfig(postgres) = %q", got)
	}
}

type fakeUsageReader struct {
	branches map[string]domain.Usage
}

func (f fakeUsageReader) DetailedUsage(_ context.Context, parent string) (map[string]domain.Usage, error) {
	if strings.HasSuffix(parent, "/branches") {
		return f.branches, nil
	}
	return map[string]domain.Usage{}, nil
}

type sinkRecorder struct {
	events []ext.Event
}

func (s *sinkRecorder) Record(_ context.Context, e ext.Event) error {
	s.events = append(s.events, e)
	return nil
}

func TestWireModulesAndSettings_diskQuota設定を検証し反映し警告監査を記録する(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	st := &filestore.Store{Path: filepath.Join(cfg.DataDir, "state.json")}
	svc := &dbbranch.Service{Store: st, Clock: time.Now, ResourceLimits: resourceLimits}
	sink := &sinkRecorder{}
	srv := &httpapi.Server{Auth: &auth.Service{}, Ext: ext.Module{AuditSink: sink}}
	arc := &arcNode{ctl: &arccap.Controller{}}
	problems := &moduleProblems{m: map[string]string{}}

	t.Cleanup(func() {
		quotaBranchGB.Store(0)
		quotaUserGB.Store(0)
		quotaTeamGB.Store(0)
		quotaWarnPercent.Store(domain.DefaultQuotaWarnPercent)
		quotaHardLimit.Store(false)
		usageCollectEvery.Store(int64(60 * time.Second))
		quotaUserLimits.Store(map[string]uint64(nil))
		quotaTeamLimits.Store(map[string]uint64(nil))
	})

	wCtx, wCancel := context.WithCancel(ctx)
	defer wCancel()
	_ = wireModulesAndSettings(wCtx, cfg, svc, srv, nil, nil, nil, nil,
		func() int { return 1 }, problems, arc, nil, nil, func() bool { return true }, discardLog(), nil)

	for _, tc := range []struct{ key, val string }{
		{"quota.branch_gb", "-1"},
		{"quota.branch_gb", "17179869184"},
		{"quota.user_gb", "17179869184"},
		{"quota.user_limits", "alice=0"},
		{"quota.team_limits", "badentry"},
		{"quota.warn_percent", "101"},
		{"quota.hard_limit", "maybe"},
		{"usage.collect_interval", "0s"},
		{"auto_pause.idle_after", "-5m"},
		{"auto_pause.idle_after", "bogus"},
		{"auto_pause.check_interval", "100ms"},
	} {
		if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{tc.key: tc.val}); !errors.Is(err, settings.ErrInvalid) {
			t.Errorf("Put(%s=%q) = %v, want ErrInvalid", tc.key, tc.val, err)
		}
	}

	if err := srv.Settings.Put(ctx, settings.CoreScope, map[string]string{
		"quota.branch_gb":      "10",
		"quota.user_gb":        "20",
		"quota.team_gb":        "30",
		"quota.user_limits":    "user:alice@example.com=50",
		"quota.team_limits":    "payments=80",
		"quota.warn_percent":   "75",
		"quota.hard_limit":     "true",
		"usage.collect_interval": "30s",
		"auto_pause.idle_after":  "15m",
	}); err != nil {
		t.Fatalf("Put valid quota settings: %v", err)
	}
	srv.SyncSettings()

	got := resourceLimits().Disk
	if got.BranchBytes != 10<<30 || got.UserBytes != 20<<30 || got.TeamBytes != 30<<30 ||
		got.UserOverrides["user:alice@example.com"] != 50<<30 || got.TeamOverrides["payments"] != 80<<30 ||
		got.WarnPercent != 75 || !got.HardLimit || time.Duration(usageCollectEvery.Load()) != 30*time.Second {
		t.Fatalf("applied disk limits = %+v, interval = %v", got, time.Duration(usageCollectEvery.Load()))
	}

	bName, _ := domain.ParseName("b1")
	pName, _ := domain.ParseName("prod")
	_ = st.PutBranch(ctx, domain.Branch{Name: bName, Base: pName, Owner: "user:bob@example.com", OwnerTeam: "core", CreatedAt: time.Now()})
	col := &usage.Collector{
		Pool:   "tank",
		Reader: fakeUsageReader{branches: map[string]domain.Usage{"b1": {Used: 8 << 30, Written: 8 << 30}}},
		Clock:  time.Now,
	}
	svc.CachedUsage = col.Snapshot
	collectAndAuditUsage(ctx, col, svc, srv, nil, "n1", discardLog())
	if len(sink.events) == 0 || sink.events[0].Action != "quota.warning" {
		t.Fatalf("expected quota.warning audit event, got %+v", sink.events)
	}
}


