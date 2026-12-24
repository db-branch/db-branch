package mysql_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

func mysqlRT(v string) domain.RuntimeRef { return domain.RuntimeRef{Engine: domain.MySQL, Version: v} }

func finding(fs []domain.Finding, code string) (domain.Finding, bool) {
	for _, f := range fs {
		if f.Code == code {
			return f, true
		}
	}
	return domain.Finding{}, false
}

func TestConfig_8_4でレガシー認証が必要なブランチにはnative_passwordを有効にする(t *testing.T) {
	f := newFixture(t)
	f.spec.LegacyAuth = true
	for version, want := range map[string]bool{"8.0.46": false, "8.4.13": true, "9.6.0": false} {
		f.spec.Runtime = mysqlRT(version)
		if err := f.srv.PrepareClone(ctx, f.spec); err != nil {
			t.Fatal(err)
		}
		cnf := read(t, filepath.Join(f.state, f.spec.ID, "my.cnf"))
		if got := strings.Contains(cnf, "mysql_native_password=ON\n"); got != want {
			t.Errorf("%s: native password option = %v, want %v", version, got, want)
		}
	}
}

func TestConfig_新しいバージョンで消えたオプションを落とすか書き換える(t *testing.T) {
	f := newFixture(t)
	f.spec.Extra = []string{"default-authentication-plugin=mysql_native_password", "expire_logs_days=2", "binlog_format=ROW", "innodb_log_file_size=48M", "master_info_repository=TABLE"}

	f.spec.Runtime = mysqlRT("8.0.46")
	_ = f.srv.PrepareClone(ctx, f.spec)
	old := read(t, filepath.Join(f.state, f.spec.ID, "my.cnf"))
	for _, want := range []string{"default-authentication-plugin=mysql_native_password", "expire_logs_days=2", "innodb_log_file_size=48M"} {
		if !strings.Contains(old, want) {
			t.Errorf("8.0 config lost %q:\n%s", want, old)
		}
	}

	f.spec.Runtime = mysqlRT("8.4.13")
	_ = f.srv.PrepareClone(ctx, f.spec)
	cnf := read(t, filepath.Join(f.state, f.spec.ID, "my.cnf"))
	for _, gone := range []string{"default-authentication-plugin", "expire_logs_days", "master_info_repository"} {
		if strings.Contains(cnf, gone) {
			t.Errorf("8.4 config still has %q:\n%s", gone, cnf)
		}
	}
	for _, want := range []string{"binlog_expire_logs_seconds=172800\n", "binlog_format=ROW\n", "innodb_log_file_size=48M\n"} {
		if !strings.Contains(cnf, want) {
			t.Errorf("8.4 config lacks %q:\n%s", want, cnf)
		}
	}

	f.spec.Runtime = mysqlRT("9.6.0")
	_ = f.srv.PrepareClone(ctx, f.spec)
	if cnf := read(t, filepath.Join(f.state, f.spec.ID, "my.cnf")); strings.Contains(cnf, "innodb_log_file_size") {
		t.Errorf("9.6 config still has innodb_log_file_size:\n%s", cnf)
	}
}

func TestConfig_binlog_expire_logs_secondsがあればexpire_logs_daysは足さない(t *testing.T) {
	f := newFixture(t)
	f.spec.Runtime = mysqlRT("8.4.13")
	f.spec.Extra = []string{"expire_logs_days=2", "binlog_expire_logs_seconds=60", "expire_logs_days=x"}
	_ = f.srv.PrepareClone(ctx, f.spec)
	cnf := read(t, filepath.Join(f.state, f.spec.ID, "my.cnf"))
	if strings.Count(cnf, "\nbinlog_expire_logs_seconds") != 1 || !strings.Contains(cnf, "binlog_expire_logs_seconds=60") {
		t.Errorf("config:\n%s", cnf)
	}
}

func TestCheckUpgrade_8_4へはnative_passwordのユーザーを警告してプラグインを残す(t *testing.T) {
	f := newFixture(t)
	f.sys.outputs = map[string]string{"FROM mysql.user": "app\t%\nbranch-x\t%\n"}

	plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.4.13"), domain.Login{User: "branch-x"})
	if err != nil {
		t.Fatal(err)
	}
	w, ok := finding(plan.Findings, domain.CodeNativePassword)
	if !ok || w.Level != domain.LevelWarning || !strings.Contains(w.Message, "'app'@'%'") || !plan.LegacyAuth {
		t.Errorf("plan = %+v", plan)
	}
	if !calledWith(f, "mysqld --defaults-file=", "--validate-config --user=db-branch") {
		t.Errorf("config was not validated: %q", f.sys.calls)
	}
}

func TestCheckUpgrade_9へはnative_passwordのユーザーをエラーにしブランチのユーザーは自動で直す(t *testing.T) {
	f := newFixture(t)
	f.sys.outputs = map[string]string{"FROM mysql.user": "app\t%\nbranch-x\t%\n"}

	plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("9.6.0"), domain.Login{User: "branch-x"})
	if err != nil {
		t.Fatal(err)
	}
	e, ok := finding(plan.Findings, domain.CodeNativePasswordGone)
	if !ok || e.Level != domain.LevelError || !strings.Contains(e.Message, "'app'@'%'") || strings.Contains(e.Message, "branch-x") {
		t.Errorf("findings = %+v", plan.Findings)
	}
	if i, ok := finding(plan.Findings, domain.CodeBranchUser); !ok || i.Level != domain.LevelInfo || plan.LegacyAuth {
		t.Errorf("findings = %+v", plan.Findings)
	}
}

func TestCheckUpgrade_ブランチのユーザーだけなら9へもエラーにしない(t *testing.T) {
	f := newFixture(t)
	f.sys.outputs = map[string]string{"FROM mysql.user": "branch-x\t%\n"}
	plan, _ := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("9.6.0"), domain.Login{User: "branch-x"})
	if domain.HasErrors(plan.Findings) {
		t.Errorf("findings = %+v", plan.Findings)
	}
	// Backslash in user name is escaped as \\ in mysql --batch output; query must unescape it,
	// including literal \t encoded as \\t (escaped backslash followed by 't'), trailing spaces/\r,
	// and empty leading columns (anonymous user "\tlocalhost\n") without panicking.
	f2 := newFixture(t)
	f2.sys.outputs = map[string]string{"FROM mysql.user": "branch\\\\tx \r\t%\n"}
	plan2, _ := f2.srv.CheckUpgrade(ctx, f2.spec, mysqlRT("9.6.0"), domain.Login{User: "branch\\tx \r"})
	if domain.HasErrors(plan2.Findings) {
		t.Errorf("backslash/space/CR user findings = %+v", plan2.Findings)
	}
	f3 := newFixture(t)
	f3.sys.outputs = map[string]string{"FROM mysql.user": "\tlocalhost\n"}
	plan3, err := f3.srv.CheckUpgrade(ctx, f3.spec, mysqlRT("9.6.0"), domain.Login{User: ""})
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := finding(plan3.Findings, domain.CodeNativePasswordGone); !ok || !strings.Contains(e.Message, "''@'localhost'") {
		t.Errorf("anonymous user findings = %+v", plan3.Findings)
	}
}

func TestCheckUpgrade_該当ユーザーがなければ何も言わない(t *testing.T) {
	f := newFixture(t)
	plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.4.13"), domain.Login{User: "branch-x"})
	if err != nil || len(plan.Findings) != 0 || plan.LegacyAuth {
		t.Errorf("plan = %+v, err = %v", plan, err)
	}
}

func TestCheckUpgrade_8_0から8_2のようなバージョンではユーザーを調べない(t *testing.T) {
	f := newFixture(t)
	f.sys.failOn = "FROM mysql.user"
	if _, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.2.0"), domain.Login{}); err != nil {
		t.Errorf("accounts were queried: %v", err)
	}
}

func TestCheckUpgrade_ユーザーを読めなければエラー(t *testing.T) {
	f := newFixture(t)
	f.sys.failOn = "FROM mysql.user"
	if _, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.4.13"), domain.Login{}); err == nil {
		t.Error("want error")
	}
}

func TestCheckUpgrade_新しいmysqldが設定を拒否したらエラーにする(t *testing.T) {
	f := newFixture(t)
	f.sys.failOn = "--validate-config"
	f.spec.Extra = []string{"default_authentication_plugin=mysql_native_password"}
	plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.4.13"), domain.Login{})
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := finding(plan.Findings, domain.CodeConfigInvalid); !ok || e.Level != domain.LevelError || !strings.Contains(e.Message, "injected failure") {
		t.Errorf("findings = %+v", plan.Findings)
	}
	if a, ok := finding(plan.Findings, domain.CodeConfigAdapted); !ok || !strings.Contains(a.Message, "default_authentication_plugin") {
		t.Errorf("findings = %+v", plan.Findings)
	}
}

func TestStartUpgraded_起動中のログから警告とアップグレードの進行を拾う(t *testing.T) {
	f := newFixture(t)
	f.sys.onStart = "2026-11-13T05:00:00.000000Z 0 [System] [MY-013381] [Server] Server upgrade from '80046' to '80413' started.\n" +
		"2026-11-13T05:00:01.000000Z 0 [Warning] [MY-010068] [Server] CA certificate ca.pem is self signed.\n" +
		"2026-11-13T05:00:01.000000Z 0 [Warning] [MY-010068] [Server] CA certificate ca.pem is self signed.\n" +
		"2026-11-13T05:00:02.000000Z 0 [Note] [MY-000000] [Server] unrelated note\n" +
		"2026-11-13T05:00:03.000000Z 0 [ERROR] [MY-012345] [InnoDB] something broke\n" +
		"not a log line\n"
	f.spec.Runtime = mysqlRT("8.4.13")

	got, err := f.srv.StartUpgraded(ctx, f.spec, domain.Login{User: "branch-x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Findings) != 3 {
		t.Fatalf("findings = %+v", got.Findings)
	}
	want := []domain.FindingLevel{domain.LevelInfo, domain.LevelWarning, domain.LevelError}
	for i, w := range want {
		if got.Findings[i].Level != w {
			t.Errorf("finding %d = %+v, want level %s", i, got.Findings[i], w)
		}
	}
	if !strings.Contains(got.Excerpt, "something broke") {
		t.Errorf("excerpt = %q", got.Excerpt)
	}
}

func TestStartUpgraded_起動に失敗してもログの抜粋を返す(t *testing.T) {
	f := newFixture(t)
	f.sys.onStart = "2026-11-13T05:00:03.000000Z 0 [ERROR] [MY-013170] [InnoDB] Upgrade failed.\n"
	f.sys.crashes = true
	f.sys.pingFails = 1 << 30
	got, err := f.srv.StartUpgraded(ctx, f.spec, domain.Login{})
	if err == nil || !strings.Contains(got.Excerpt, "Upgrade failed") || len(got.Findings) != 1 {
		t.Errorf("log = %+v, err = %v", got, err)
	}
}

func TestStartUpgraded_待ち時間はUpgradeTimeoutまで(t *testing.T) {
	f := newFixture(t)
	f.sys.pingFails = 1 << 30
	f.srv.StartTimeout = time.Millisecond
	f.srv.UpgradeTimeout = 30 * time.Millisecond
	start := time.Now()
	_, err := f.srv.StartUpgraded(ctx, f.spec, domain.Login{})
	if err == nil || !strings.Contains(err.Error(), "did not become ready within 30ms") || time.Since(start) < 25*time.Millisecond {
		t.Errorf("err = %v after %v", err, time.Since(start))
	}
}

func TestStartUpgraded_9では起動後にブランチのユーザーをcaching_sha2へ直す(t *testing.T) {
	f := newFixture(t)
	f.spec.Runtime = mysqlRT("9.6.0")
	f.sys.outputs = map[string]string{"AND plugin = 'mysql_native_password'": "%\n"}
	if _, err := f.srv.StartUpgraded(ctx, f.spec, domain.Login{User: "branch-x", Password: "pw1"}); err != nil {
		t.Fatal(err)
	}
	if !f.sys.called("mysql --socket=") {
		t.Fatal("no client call")
	}
	found := false
	for _, s := range f.sys.stdin {
		if strings.Contains(s, "ALTER USER 'branch-x'@'%' IDENTIFIED WITH caching_sha2_password BY 'pw1'") {
			found = true
		}
	}
	if !found {
		t.Errorf("stdin = %q", f.sys.stdin)
	}
}

func TestStartUpgraded_ユーザーを直せなければ失敗にする(t *testing.T) {
	f := newFixture(t)
	f.spec.Runtime = mysqlRT("9.6.0")
	f.sys.outputs = map[string]string{"AND plugin = 'mysql_native_password'": "%\n"}
	f.sys.failOn = "ALTER USER"
	if _, err := f.srv.StartUpgraded(ctx, f.spec, domain.Login{User: "branch-x"}); err == nil || !strings.Contains(err.Error(), "caching_sha2_password") {
		t.Errorf("err = %v", err)
	}
	f.sys.failOn = "AND plugin"
	if _, err := f.srv.StartUpgraded(ctx, f.spec, domain.Login{User: "branch-x"}); err == nil {
		t.Error("want error when the accounts cannot be read")
	}
}

func TestUpgradeFindings_多すぎる行は件数にまとめる(t *testing.T) {
	f := newFixture(t)
	var b strings.Builder
	for i := 0; i < 60; i++ {
		b.WriteString("2026-11-13T05:00:00.000000Z 0 [Warning] [MY-0" + strings.Repeat("1", 1) + "] [Server] warning number " + string(rune('A'+i%26)) + string(rune('a'+i/26)) + "\n")
	}
	f.sys.onStart = b.String()
	got, _ := f.srv.StartUpgraded(ctx, f.spec, domain.Login{})
	last := got.Findings[len(got.Findings)-1]
	if len(got.Findings) != 41 || !strings.Contains(last.Message, "20 more") {
		t.Errorf("%d findings, last = %+v", len(got.Findings), last)
	}
}

// from gives the fixture's running server a runtime of another version.
func (f fixture) running(version string) fixture {
	f.spec.Runtime = mysqlRT(version)
	return f
}

func TestCheckUpgrade_5_6から5_7へは旧パスワード方式のユーザーをエラーにする(t *testing.T) {
	f := newFixture(t).running("5.6.51")
	f.sys.outputs = map[string]string{"mysql_old_password": "legacy\t%\nold2\tlocalhost\n"}

	plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("5.7.44"), domain.Login{User: "branch-x"})
	if err != nil {
		t.Fatal(err)
	}
	e, ok := finding(plan.Findings, domain.CodeOldPassword)
	if !ok || e.Level != domain.LevelError || !strings.Contains(e.Message, "'legacy'@'%'") || !strings.Contains(e.Message, "'old2'@'localhost'") || !domain.HasErrors(plan.Findings) {
		t.Errorf("findings = %+v", plan.Findings)
	}
	// 5.6 has no native password issue and no partition check for 5.7.
	if strings.Contains(strings.Join(f.sys.stdin, "\n"), "information_schema.partitions") || plan.LegacyAuth {
		t.Errorf("stdin = %q legacy = %v", f.sys.stdin, plan.LegacyAuth)
	}
}

func TestCheckUpgrade_5_7から8_0へはInnoDB以外のパーティションをエラーにする(t *testing.T) {
	f := newFixture(t).running("5.7.44")
	f.sys.outputs = map[string]string{"information_schema.partitions": "shop\torders\nshop\tlog\n"}

	plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.0.46"), domain.Login{User: "branch-x"})
	if err != nil {
		t.Fatal(err)
	}
	e, ok := finding(plan.Findings, domain.CodePartitionEngine)
	if !ok || e.Level != domain.LevelError || !strings.Contains(e.Message, "`shop`.`orders`") || !strings.Contains(e.Message, "`shop`.`log`") {
		t.Errorf("findings = %+v", plan.Findings)
	}
	if strings.Contains(strings.Join(f.sys.stdin, "\n"), "mysql_old_password") {
		t.Errorf("5.7 has no old passwords: %q", f.sys.stdin)
	}
}

func TestCheckUpgrade_5系で該当がなければ何も言わず_設定の確認はする(t *testing.T) {
	f := newFixture(t).running("5.7.44")
	plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.0.46"), domain.Login{User: "branch-x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Findings) != 0 {
		t.Errorf("findings = %+v", plan.Findings)
	}
	if !calledWith(f, "mysqld --defaults-file=", "--validate-config") {
		t.Errorf("config was not validated: %q", f.sys.calls)
	}
}

func TestCheckUpgrade_5系の検査のSQLが失敗したらエラー(t *testing.T) {
	f := newFixture(t).running("5.7.44")
	f.sys.failOn = "information_schema.partitions"
	if _, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.0.46"), domain.Login{User: "branch-x"}); err == nil {
		t.Error("a check that cannot run must not pass silently")
	}
}

func TestCheckUpgrade_8_0より前の新しいバージョンには_validate_configがないので_help_verboseで設定を確かめる(t *testing.T) {
	f := newFixture(t).running("5.6.51")
	if _, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("5.7.44"), domain.Login{User: "branch-x"}); err != nil {
		t.Fatal(err)
	}
	if !calledWith(f, "mysqld --defaults-file=", "--user=db-branch --help --verbose") {
		t.Errorf("5.7 should check its options with --help --verbose: %q", f.sys.calls)
	}
	if f.sys.called("--validate-config") {
		t.Errorf("5.7 does not know --validate-config (it would start the server): %q", f.sys.calls)
	}
	// 8.0.16 and later keep the exact check.
	g := newFixture(t).running("5.7.44")
	if _, err := g.srv.CheckUpgrade(ctx, g.spec, mysqlRT("8.0.46"), domain.Login{User: "branch-x"}); err != nil {
		t.Fatal(err)
	}
	if !calledWith(g, "mysqld --defaults-file=", "--validate-config --user=db-branch") {
		t.Errorf("8.0: %q", g.sys.calls)
	}
}

func TestStartUpgraded_5_7へは起動後にmysql_upgradeを流して再起動する_8系では流さない(t *testing.T) {
	f := newFixture(t).with("5.7.44")
	f.sys.shutdownOK = true
	if _, err := f.srv.StartUpgraded(ctx, f.spec, domain.Login{User: "branch-x"}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(f.runDir, f.spec.ID, "mysqld.sock")
	if !f.sys.called("mysql_upgrade --socket=" + sock + " -uroot") {
		t.Fatalf("mysql_upgrade did not run: %q", f.sys.calls)
	}
	// The server is restarted after it: a start, the upgrade, a stop, another start.
	var order []string
	for _, c := range f.sys.calls {
		switch {
		case strings.HasPrefix(c, "systemctl start"):
			order = append(order, "start")
		case strings.HasPrefix(c, "mysql_upgrade"):
			order = append(order, "upgrade")
		case strings.HasPrefix(c, "systemctl stop"):
			order = append(order, "stop")
		}
	}
	if strings.Join(order, " ") != "start upgrade stop start" {
		t.Errorf("order = %v", order)
	}
	g := newFixture(t).with("8.0.46")
	if _, err := g.srv.StartUpgraded(ctx, g.spec, domain.Login{User: "branch-x"}); err != nil {
		t.Fatal(err)
	}
	if g.sys.called("mysql_upgrade") {
		t.Errorf("8.0 upgrades its own data dictionary: %q", g.sys.calls)
	}
}

func TestStartUpgraded_mysql_upgradeが失敗したらエラーにする(t *testing.T) {
	f := newFixture(t).with("5.7.44")
	f.sys.failOn = "mysql_upgrade --socket"
	if _, err := f.srv.StartUpgraded(ctx, f.spec, domain.Login{User: "branch-x"}); err == nil || !strings.Contains(err.Error(), "mysql_upgrade") {
		t.Errorf("err = %v", err)
	}
}

type captureCheckConfigRunner struct {
	inner      *fakeSystem
	checkPath  string
	checkCnf   string
}

func (r *captureCheckConfigRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	for _, a := range args {
		if strings.HasPrefix(a, "--defaults-file=") {
			r.checkPath = strings.TrimPrefix(a, "--defaults-file=")
			b, _ := os.ReadFile(r.checkPath)
			r.checkCnf = string(b)
		}
	}
	return r.inner.Run(ctx, name, args...)
}

func (r *captureCheckConfigRunner) RunInput(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	return r.inner.RunInput(ctx, in, name, args...)
}

func (r *captureCheckConfigRunner) RunInputEnv(ctx context.Context, env []string, in io.Reader, name string, args ...string) ([]byte, error) {
	return r.inner.RunInputEnv(ctx, env, in, name, args...)
}

func TestCheckUpgrade_設定検査は一時ディレクトリを使いインスタンスディレクトリに書かない_MariaDBのsecure_file_privも書き換える(t *testing.T) {
	f := mariaFixture(t, "10.11.20")
	cap := &captureCheckConfigRunner{inner: f.sys}
	f.srv.Run = cap

	plan, err := f.srv.CheckUpgrade(ctx, f.spec, domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"}, domain.Login{})
	if err != nil {
		t.Fatalf("CheckUpgrade: %v", err)
	}
	if domain.HasErrors(plan.Findings) {
		t.Fatalf("unexpected error findings: %+v", plan.Findings)
	}
	if cap.checkPath == "" {
		t.Fatal("expected --defaults-file to be passed")
	}
	if strings.HasPrefix(cap.checkPath, f.state) {
		t.Errorf("check file %q must be in a temp dir, not instance dir %q", cap.checkPath, f.state)
	}
	if _, err := os.Stat(filepath.Join(f.state, f.spec.ID, "my.cnf.check")); !os.IsNotExist(err) {
		t.Errorf("my.cnf.check should not exist in instance dir, stat err = %v", err)
	}
	if _, err := os.Stat(cap.checkPath); !os.IsNotExist(err) {
		t.Errorf("temp check file %q was not cleaned up", cap.checkPath)
	}
	wantSecure := "secure_file_priv=" + filepath.Dir(cap.checkPath)
	if !strings.Contains(cap.checkCnf, wantSecure+"\n") {
		t.Errorf("MariaDB check config missing %q:\n%s", wantSecure, cap.checkCnf)
	}
	if strings.Contains(cap.checkCnf, "log-error=") {
		t.Errorf("check config should strip log-error:\n%s", cap.checkCnf)
	}
}

func TestCheckUpgrade_validateExactOptionsで未知キーや省略形を拒否し_adaptConfigEntriesが扱う廃止オプションは通知のみで通す(t *testing.T) {
	helpOut := strings.Join([]string{
		"mysqld  Ver 8.4.13 for Linux on x86_64",
		"  --max-connections=# The number of simultaneous clients allowed",
		"  --binlog-expire-logs-seconds=# Expire seconds",
	}, "\n")

	// Abbreviated option in BaseConfig must still be rejected by validateExactOptions.
	fAbbr := newFixture(t)
	fAbbr.srv.Run = &helpRunner{fakeSystem: fAbbr.sys, helpOut: helpOut}
	fAbbr.spec.BaseConfig = "max-connect=200\n"
	planAbbr, err := fAbbr.srv.CheckUpgrade(ctx, fAbbr.spec, mysqlRT("8.4.13"), domain.Login{})
	if err != nil {
		t.Fatalf("CheckUpgrade: %v", err)
	}
	if e, ok := finding(planAbbr.Findings, domain.CodeConfigInvalid); !ok || e.Level != domain.LevelError || !strings.Contains(e.Message, "max-connect") {
		t.Errorf("expected abbreviated option to be rejected, got %+v", planAbbr.Findings)
	}

	// Removed options in EngineConfig/BaseConfig handled (dropped) by adaptConfigEntries must pass CheckUpgrade with CodeConfigAdapted only.
	for _, tc := range []struct {
		name string
		from string
		to   string
		eng  string
		base string
		want string
	}{
		{
			name: "8.4 dropped options",
			from: "8.0.46",
			to:   "8.4.13",
			eng:  "default_authentication_plugin=mysql_native_password\nmaster_info_repository=TABLE\n",
			base: "relay_log_info_repository=TABLE\ntransaction_write_set_extraction=XXHASH64\n",
			want: "default_authentication_plugin",
		},
		{
			name: "8.4 expire_logs_days dropped when binlog_expire_logs_seconds already set",
			from: "8.0.46",
			to:   "8.4.13",
			base: "expire_logs_days=2\nbinlog_expire_logs_seconds=60\n",
			want: "expire_logs_days",
		},
		{
			name: "9.6 dropped innodb_log options",
			from: "8.4.13",
			to:   "9.6.0",
			base: "innodb_log_file_size=48M\ninnodb_log_files_in_group=2\n",
			want: "innodb_log_file_size",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t).running(tc.from)
			f.srv.Run = &helpRunner{fakeSystem: f.sys, helpOut: helpOut}
			f.spec.EngineConfig = tc.eng
			f.spec.BaseConfig = tc.base
			plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT(tc.to), domain.Login{})
			if err != nil {
				t.Fatalf("CheckUpgrade: %v", err)
			}
			if domain.HasErrors(plan.Findings) {
				t.Errorf("expected adapted/dropped options to pass CheckUpgrade, got %+v", plan.Findings)
			}
			if a, ok := finding(plan.Findings, domain.CodeConfigAdapted); !ok || !strings.Contains(a.Message, tc.want) {
				t.Errorf("expected CodeConfigAdapted finding mentioning %q, got %+v", tc.want, plan.Findings)
			}
		})
	}

	// Adapted option whose target option exists in 8.4 passes alongside valid non-adapted options.
	fAdapted := newFixture(t)
	fAdapted.srv.Run = &helpRunner{fakeSystem: fAdapted.sys, helpOut: helpOut}
	fAdapted.spec.BaseConfig = "expire_logs_days=7\nmax_connections=200\n"
	planAdapted, err := fAdapted.srv.CheckUpgrade(ctx, fAdapted.spec, mysqlRT("8.4.13"), domain.Login{})
	if err != nil {
		t.Fatalf("CheckUpgrade: %v", err)
	}
	if domain.HasErrors(planAdapted.Findings) {
		t.Errorf("expected adapted option to pass, got %+v", planAdapted.Findings)
	}
	if a, ok := finding(planAdapted.Findings, domain.CodeConfigAdapted); !ok || !strings.Contains(a.Message, "expire_logs_days") {
		t.Errorf("expected CodeConfigAdapted finding, got %+v", planAdapted.Findings)
	}
}

func TestCheckUpgrade_設定チェック用の一時ディレクトリを作れなければ警告にする(t *testing.T) {
	f := newFixture(t)
	f.spec.Extra = []string{"default_authentication_plugin=mysql_native_password"}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "nonexistent"))
	plan, err := f.srv.CheckUpgrade(ctx, f.spec, mysqlRT("8.4.13"), domain.Login{})
	if err != nil {
		t.Fatalf("CheckUpgrade: %v", err)
	}
	w, ok := finding(plan.Findings, domain.CodeConfigInvalid)
	if !ok || w.Level != domain.LevelWarning || !strings.Contains(w.Message, "Could not check the configuration") {
		t.Errorf("expected warning finding, got %+v", plan.Findings)
	}
	if a, ok := finding(plan.Findings, domain.CodeConfigAdapted); !ok || !strings.Contains(a.Message, "default_authentication_plugin") {
		t.Errorf("expected CodeConfigAdapted finding even on MkdirTemp failure, got %+v", plan.Findings)
	}
}
