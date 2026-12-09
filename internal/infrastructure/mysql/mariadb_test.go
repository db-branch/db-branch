package mysql_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/mysql"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimeprovider"
)

func mariaFixture(t *testing.T, ver string) fixture {
	t.Helper()
	f := newFixture(t)
	f.spec.Runtime = domain.RuntimeRef{Engine: domain.MariaDB, Version: ver}
	return f
}

func calledWith(f fixture, prefix, substr string) bool {
	for _, c := range f.sys.calls {
		if (prefix == "" || strings.HasPrefix(c, prefix)) && (substr == "" || strings.Contains(c, substr)) {
			return true
		}
	}
	return false
}

func TestNewMariaDBProvider_MariaDB仕様のProviderを返す(t *testing.T) {
	f := mariaFixture(t, "11.4.14")
	wired := runtimeprovider.Hooks{
		Query: func(context.Context, domain.Server, domain.QueryRequest) (domain.QueryResult, error) {
			return domain.QueryResult{}, nil
		},
		DumpSource: func(context.Context, domain.SourceDumpJob, string) error { return nil },
	}
	p := mysql.NewMariaDBProvider(f.srv, wired)
	desc, err := p.Describe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := domain.DefaultRuntimes.Spec(domain.MariaDB)
	if desc.Engine != domain.MariaDB || desc.DisplayName != "MariaDB" || desc.Capabilities != want.Capabilities {
		t.Fatalf("Describe = %+v, want %+v", desc, want)
	}
	inst := domain.InstanceSpec{
		ID: f.spec.ID, Runtime: f.spec.Runtime, DataDir: f.spec.DataDir,
		Ports: map[string]int{"mysql": f.spec.Port}, Limits: domain.ResourceLimits{MemoryMB: f.spec.MemoryMB},
	}
	plan, err := p.PrepareStart(ctx, inst)
	if err != nil {
		t.Fatalf("PrepareStart: %v", err)
	}
	if plan.Command != filepath.Join(f.rtDir, "bin", "mariadbd") {
		t.Errorf("plan.Command = %q", plan.Command)
	}
}

func TestMariaDB_初期化と設定と権限とExecAsとクローンリセットと統計更新(t *testing.T) {
	f := mariaFixture(t, "11.4.14")
	var chownedConfig []string
	f.srv.ChownConfig = func(p string) error {
		chownedConfig = append(chownedConfig, p)
		return nil
	}
	if err := f.srv.Initialize(ctx, f.spec); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	// Config uses secure_file_priv=<dir>/secure and omits MySQL-only options.
	secureDir := filepath.Join(f.state, f.spec.ID, "secure")
	if info, err := os.Stat(secureDir); err != nil || !info.IsDir() {
		t.Fatalf("secure dir missing: %v", err)
	}
	foundSecureChown := false
	for _, p := range chownedConfig {
		if p == secureDir {
			foundSecureChown = true
		}
	}
	if !foundSecureChown {
		t.Errorf("secureDir %q was not passed to ChownConfig: %v", secureDir, chownedConfig)
	}
	cnf := read(t, filepath.Join(f.state, f.spec.ID, "my.cnf"))
	if !strings.Contains(cnf, "secure_file_priv="+secureDir+"\n") {
		t.Errorf("my.cnf missing secure dir:\n%s", cnf)
	}
	for _, forbid := range []string{"secure_file_priv=NULL", "mysqlx=", "partial_revokes", "mysql_native_password="} {
		if strings.Contains(cnf, forbid) {
			t.Errorf("my.cnf must not contain %q for MariaDB:\n%s", forbid, cnf)
		}
	}
	for _, want := range []string{
		"performance_schema=OFF",
		"innodb_log_buffer_size=16M",
		"key_buffer_size=1M",
		"table_open_cache=400",
		"table_definition_cache=400",
		"thread_cache_size=8",
		"aria_pagecache_buffer_size=8M",
	} {
		if !strings.Contains(cnf, want+"\n") {
			t.Errorf("MariaDB light my.cnf lacks %q:\n%s", want, cnf)
		}
	}

	// PerformanceSchema=true turns performance_schema=ON for MariaDB too.
	fPS := mariaFixture(t, "11.4.14")
	fPS.spec.PerformanceSchema = true
	if err := fPS.srv.PrepareClone(ctx, fPS.spec); err != nil {
		t.Fatal(err)
	}
	cnfPS := read(t, filepath.Join(fPS.state, fPS.spec.ID, "my.cnf"))
	if !strings.Contains(cnfPS, "performance_schema=ON\n") || strings.Contains(cnfPS, "performance_schema=OFF") {
		t.Errorf("MariaDB PerformanceSchema=true unexpected my.cnf:\n%s", cnfPS)
	}

	// env runs mariadbd.
	env := read(t, filepath.Join(f.state, f.spec.ID, "env"))
	if env != "MYSQLD="+filepath.Join(f.rtDir, "bin", "mariadbd")+"\n" {
		t.Errorf("env = %q", env)
	}

	// Initialize calls mariadb-install-db with normal auth & skip-test-db.
	if !calledWith(f, "mariadb-install-db", "--auth-root-authentication-method=normal") || !calledWith(f, "mariadb-install-db", "--skip-test-db") {
		t.Errorf("Initialize calls = %q", f.sys.calls)
	}

	// Start/Stop/Health use mariadb-admin.
	f.sys.active = true
	if err := f.srv.Start(ctx, f.spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !calledWith(f, "mariadb-admin --socket=", "") {
		t.Errorf("ping calls = %q", f.sys.calls)
	}

	// CreateUser omits caching_sha2_password and partial_revokes REVOKE.
	if err := f.srv.CreateUser(ctx, f.spec, "app", "pw"); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	lastSQL := f.sys.stdin[len(f.sys.stdin)-1]
	if strings.Contains(lastSQL, "caching_sha2_password") || strings.Contains(lastSQL, "mysql.*") {
		t.Errorf("CreateUser SQL unexpected for MariaDB: %s", lastSQL)
	}

	// ExecAs adds --binary-mode and --sandbox on mariadb CLI.
	if err := f.srv.ExecAs(ctx, f.spec, "app", "pw", "SELECT 1"); err != nil {
		t.Fatalf("ExecAs: %v", err)
	}
	if !calledWith(f, "mariadb --socket=", "--binary-mode --sandbox --batch --user=app") {
		t.Errorf("ExecAs calls = %q", f.sys.calls)
	}

	// ResetCloneHistory uses RESET MASTER (not RESET BINARY LOGS AND GTIDS, even though 11.4 >= 8.4).
	if err := f.srv.ResetCloneHistory(ctx, f.spec); err != nil {
		t.Fatalf("ResetCloneHistory: %v", err)
	}
	if !strings.Contains(f.sys.stdin[len(f.sys.stdin)-1], "RESET MASTER") {
		t.Errorf("ResetCloneHistory SQL = %s", f.sys.stdin[len(f.sys.stdin)-1])
	}

	// UpdateStats uses mariadb-check and DropUser uses DROP USER IF EXISTS.
	if err := f.srv.UpdateStats(ctx, f.spec); err != nil {
		t.Fatalf("UpdateStats: %v", err)
	}
	if !calledWith(f, "mariadb-check --socket=", "") {
		t.Errorf("UpdateStats calls = %q", f.sys.calls)
	}
	if err := f.srv.DropUser(ctx, f.spec, "old"); err != nil {
		t.Fatalf("DropUser: %v", err)
	}
	if !strings.Contains(f.sys.stdin[len(f.sys.stdin)-1], "DROP USER IF EXISTS 'old'@'%'") {
		t.Errorf("DropUser SQL = %s", f.sys.stdin[len(f.sys.stdin)-1])
	}
}

func TestMariaDB_MySQLとMariaDBのデータディレクトリ取り違えを拒否する(t *testing.T) {
	// MySQL datadir markers rejected under MariaDB runtime.
	for _, marker := range []string{"mysql.ibd", "#innodb_redo", "auto.cnf", filepath.Join("mysql", "user.MYD")} {
		f := mariaFixture(t, "11.4.14")
		touch(t, filepath.Join(f.spec.DataDir, marker))
		if err := f.srv.Start(ctx, f.spec); err == nil || !strings.Contains(strings.ToLower(err.Error()), "mysql") {
			t.Errorf("Start MariaDB on MySQL marker %s = %v, want rejection", marker, err)
		}
		if err := f.srv.PrepareClone(ctx, f.spec); err == nil {
			t.Errorf("PrepareClone MariaDB on MySQL marker %s succeeded", marker)
		}
	}

	// MariaDB datadir markers rejected under MySQL runtime.
	for _, marker := range []string{"aria_log_control", "mariadb_upgrade_info", filepath.Join("mysql", "global_priv.frm"), filepath.Join("mysql", "global_priv.MAD")} {
		fMy := newFixture(t)
		touch(t, filepath.Join(fMy.spec.DataDir, marker))
		if err := fMy.srv.Start(ctx, fMy.spec); err == nil || !strings.Contains(strings.ToLower(err.Error()), "mariadb") {
			t.Errorf("Start MySQL on MariaDB marker %s = %v, want rejection", marker, err)
		}
		if err := fMy.srv.PrepareClone(ctx, fMy.spec); err == nil {
			t.Errorf("PrepareClone MySQL on MariaDB marker %s succeeded", marker)
		}
	}

	// MariaDB 10.11 writes mysql_upgrade_info containing "<ver>-MariaDB"; allowed for MariaDB, rejected for MySQL.
	f1011 := mariaFixture(t, "10.11.20")
	if err := os.WriteFile(filepath.Join(f1011.spec.DataDir, "mysql_upgrade_info"), []byte("10.11.20-MariaDB"), 0o644); err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(f1011.spec.DataDir, "aria_log_control"))
	if err := f1011.srv.PrepareClone(ctx, f1011.spec); err != nil {
		t.Errorf("PrepareClone MariaDB 10.11 on MariaDB 10.11 datadir = %v, want nil", err)
	}
	fMyInfo := newFixture(t)
	if err := os.WriteFile(filepath.Join(fMyInfo.spec.DataDir, "mysql_upgrade_info"), []byte("10.11.20-MariaDB"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fMyInfo.srv.Start(ctx, fMyInfo.spec); err == nil || !strings.Contains(strings.ToLower(err.Error()), "mariadb") {
		t.Errorf("Start MySQL on MariaDB 10.11 mysql_upgrade_info = %v, want rejection", err)
	}

	// MySQL mysql_upgrade_info without "-MariaDB" rejected under MariaDB and allowed under MySQL.
	fMariaOnMySQLInfo := mariaFixture(t, "11.4.14")
	if err := os.WriteFile(filepath.Join(fMariaOnMySQLInfo.spec.DataDir, "mysql_upgrade_info"), []byte("5.7.44\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fMariaOnMySQLInfo.srv.Start(ctx, fMariaOnMySQLInfo.spec); err == nil || !strings.Contains(strings.ToLower(err.Error()), "mysql") {
		t.Errorf("Start MariaDB on MySQL mysql_upgrade_info = %v, want rejection", err)
	}
	fMyAllowed := newFixture(t)
	if err := os.WriteFile(filepath.Join(fMyAllowed.spec.DataDir, "mysql_upgrade_info"), []byte("5.7.44\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fMyAllowed.srv.PrepareClone(ctx, fMyAllowed.spec); err != nil {
		t.Errorf("PrepareClone MySQL on MySQL mysql_upgrade_info = %v, want nil", err)
	}

	// Empty mysql_upgrade_info is not misclassified as an opposing engine.
	fEmpty := mariaFixture(t, "11.4.14")
	if err := os.WriteFile(filepath.Join(fEmpty.spec.DataDir, "mysql_upgrade_info"), []byte(" \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fEmpty.srv.PrepareClone(ctx, fEmpty.spec); err != nil {
		t.Errorf("PrepareClone MariaDB on empty mysql_upgrade_info = %v, want nil", err)
	}

	// Unreadable mysql_upgrade_info or blocked stat surfaces error instead of ignoring it.
	if os.Geteuid() != 0 {
		fUnreadable := mariaFixture(t, "11.4.14")
		p := filepath.Join(fUnreadable.spec.DataDir, "mysql_upgrade_info")
		if err := os.WriteFile(p, []byte("5.7.44\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		if err := fUnreadable.srv.Start(ctx, fUnreadable.spec); err == nil {
			t.Errorf("Start MariaDB on unreadable mysql_upgrade_info = nil, want error")
		}

		fStatErr := mariaFixture(t, "11.4.14")
		if err := os.WriteFile(filepath.Join(fStatErr.spec.DataDir, "mysql"), []byte("not-a-dir"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := fStatErr.srv.Start(ctx, fStatErr.spec); err == nil {
			t.Errorf("Start MariaDB when datadir/mysql is not a directory = nil, want error")
		}
	}
}

func TestMariaDB_アップグレード事前検査とmariadbUpgrade実行とログ解析(t *testing.T) {
	f := mariaFixture(t, "10.11.20")
	to := domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"}
	plan, err := f.srv.CheckUpgrade(ctx, f.spec, to, domain.Login{User: "app", Password: "pw"})
	if err != nil {
		t.Fatalf("CheckUpgrade: %v", err)
	}
	if domain.HasErrors(plan.Findings) || plan.LegacyAuth {
		t.Errorf("unexpected plan: %+v", plan)
	}
	// Config check must use mariadbd --help --verbose (not --validate-config).
	if !calledWith(f, "mariadbd --defaults-file=", "--user=db-branch --help --verbose") || calledWith(f, "", "--validate-config") {
		t.Errorf("CheckUpgrade calls = %q", f.sys.calls)
	}
	// No MySQL-only user/partition queries run.
	for _, sql := range f.sys.stdin {
		if strings.Contains(sql, "mysql_old_password") || strings.Contains(sql, "mysql_native_password") {
			t.Errorf("unexpected MySQL query on MariaDB CheckUpgrade: %s", sql)
		}
	}

	// StartUpgraded runs mariadb-upgrade, clean stop, and restart, and parses MariaDB log format.
	upgraded := f.spec
	upgraded.Runtime = to
	f.sys.active = true
	f.sys.shutdownOK = true
	f.sys.onStart = "2026-12-02 12:00:00 0 [Warning] Sample MariaDB warning\n" +
		"2026-12-02 12:00:01 0 [Note] InnoDB: upgrade of undo tablespaces done\n" +
		"2026-12-02 12:00:02 0 [Note] mariadbd: ready for connections.\n"

	ulog, err := f.srv.StartUpgraded(ctx, upgraded, domain.Login{User: "app", Password: "pw"})
	if err != nil {
		t.Fatalf("StartUpgraded: %v", err)
	}
	if !f.sys.called("mariadb-upgrade --socket=") {
		t.Errorf("expected mariadb-upgrade call, got %q", f.sys.calls)
	}
	var sawWarn, sawProg bool
	for _, finding := range ulog.Findings {
		if finding.Level == domain.LevelWarning && strings.Contains(finding.Message, "Sample MariaDB warning") {
			sawWarn = true
		}
		if finding.Level == domain.LevelInfo && strings.Contains(finding.Message, "upgrade") {
			sawProg = true
		}
	}
	if !sawWarn || !sawProg {
		t.Errorf("MariaDB log findings = %+v", ulog.Findings)
	}

	// Config rejection via mariadbd --help --verbose produces CodeConfigInvalid error.
	fBadCfg := mariaFixture(t, "10.11.20")
	fBadCfg.sys.failOn = "--help --verbose"
	badPlan, err := fBadCfg.srv.CheckUpgrade(ctx, fBadCfg.spec, to, domain.Login{User: "app", Password: "pw"})
	if err != nil || !domain.HasErrors(badPlan.Findings) {
		t.Errorf("failing config check = %+v, %v", badPlan, err)
	}

	// Failing mariadb-upgrade returns error from StartUpgraded.
	fBadUpg := mariaFixture(t, "11.4.14")
	fBadUpg.sys.active = true
	fBadUpg.sys.shutdownOK = true
	fBadUpg.sys.failOn = "mariadb-upgrade"
	if _, err := fBadUpg.srv.StartUpgraded(ctx, fBadUpg.spec, domain.Login{User: "app", Password: "pw"}); err == nil || !strings.Contains(err.Error(), "mariadb-upgrade") {
		t.Errorf("StartUpgraded mariadb-upgrade failure = %v", err)
	}
}

func TestMariaDB_AdminがMariaDBエンジンを返す(t *testing.T) {
	f := mariaFixture(t, "10.11.20")
	a := f.srv.Admin(f.spec)
	if a.Engine != domain.MariaDB {
		t.Errorf("Admin.Engine = %q, want %q", a.Engine, domain.MariaDB)
	}
	// Empty Runtime.Engine still defaults to MySQL for backwards-compatible fixtures.
	empty := f.spec
	empty.Runtime.Engine = ""
	if got := f.srv.Admin(empty).Engine; got != domain.MySQL {
		t.Errorf("Admin.Engine (empty runtime engine) = %q, want %q", got, domain.MySQL)
	}
	// Empty DataDir returns nil cleanly in checkDataDirEngine (reached via Start).
	emptyDir := f.spec
	emptyDir.DataDir = ""
	if err := f.srv.Start(ctx, emptyDir); err != nil {
		t.Errorf("Start with empty DataDir = %v, want nil", err)
	}
}

func TestMariaDB_ブランチのログインはmysql_native_passwordで作る(t *testing.T) {
	f := mariaFixture(t, "11.4.14")
	if err := f.srv.CreateUser(ctx, f.spec, "feature-x", "pw1"); err != nil {
		t.Fatal(err)
	}
	sql := strings.Join(f.sys.stdin, "\n")
	if !strings.Contains(sql, "ALTER USER 'feature-x'@'%' IDENTIFIED VIA mysql_native_password USING PASSWORD('pw1')") {
		t.Errorf("sql = %s", sql)
	}
}

func TestMariaDB_LoginPluginsはユーザーのプラグインを返す(t *testing.T) {
	f := mariaFixture(t, "11.4.14")
	f.sys.outputs = map[string]string{"FROM mysql.user WHERE user = 'app'": "mysql_native_password\ned25519\n"}
	got, err := f.srv.LoginPlugins(ctx, f.spec, "app")
	if err != nil || len(got) != 2 || got[0] != "mysql_native_password" || got[1] != "ed25519" {
		t.Errorf("plugins = %v, %v", got, err)
	}
	if got, err := f.srv.LoginPlugins(ctx, f.spec, "nobody"); err != nil || len(got) != 0 {
		t.Errorf("unknown user = %v, %v", got, err)
	}
}
