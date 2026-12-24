package mysql_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/execx"
)

func TestMySQL_設定の重ね順とプロファイル上書きとモジュール優先と警告(t *testing.T) {
	f := newFixture(t)
	var warnings []string
	f.spec.EngineConfig = "max_connections=200\ntable_open_cache=1500\nbinlog_format=STATEMENT\n"
	f.spec.BaseConfig = "max_connections=500\nwait_timeout=120\n"
	f.spec.Extra = []string{"log_bin=binlog", "binlog_format=ROW"}
	f.spec.OnConfigWarnings = func(w []string) { warnings = append(warnings, w...) }

	if err := f.srv.PrepareClone(ctx, f.spec); err != nil {
		t.Fatalf("PrepareClone: %v", err)
	}
	cnf := read(t, filepath.Join(f.state, f.spec.ID, "my.cnf"))

	// Order in my.cnf: profile -> engine -> base -> module.
	posProfile := strings.Index(cnf, "table_open_cache=400\n")
	posEngineTOC := strings.Index(cnf, "table_open_cache=1500\n")
	posBaseMaxConn := strings.Index(cnf, "max_connections=500\n")
	posModBinlog := strings.Index(cnf, "log_bin=binlog\n")
	posModFmt := strings.Index(cnf, "binlog_format=ROW\n")
	if posProfile < 0 || posEngineTOC <= posProfile || posBaseMaxConn <= posEngineTOC || posModBinlog <= posBaseMaxConn || posModFmt <= posBaseMaxConn {
		t.Fatalf("unexpected ordering in my.cnf:\n%s", cnf)
	}
	if strings.Contains(cnf, "max_connections=200\n") {
		t.Errorf("engine max_connections=200 should be shadowed by base max_connections=500:\n%s", cnf)
	}
	if strings.Contains(cnf, "binlog_format=STATEMENT\n") {
		t.Errorf("engine binlog_format=STATEMENT should be omitted when module overrides it:\n%s", cnf)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "binlog_format") {
		t.Fatalf("warnings = %v", warnings)
	}

	eff := f.srv.InspectConfig(ctx, f.spec)
	if len(eff.Warnings) != 1 {
		t.Fatalf("InspectConfig warnings = %v", eff.Warnings)
	}
	byKey := map[string]domain.ConfigEntry{}
	for _, e := range eff.Entries {
		byKey[e.Key] = e
	}
	if byKey["table_open_cache"].Value != "1500" || byKey["table_open_cache"].Layer != domain.ConfigLayerEngine {
		t.Errorf("table_open_cache = %+v", byKey["table_open_cache"])
	}
	if byKey["max_connections"].Value != "500" || byKey["max_connections"].Layer != domain.ConfigLayerBase {
		t.Errorf("max_connections = %+v", byKey["max_connections"])
	}
	if byKey["binlog_format"].Value != "ROW" || byKey["binlog_format"].Layer != domain.ConfigLayerModule {
		t.Errorf("binlog_format = %+v", byKey["binlog_format"])
	}
}

func TestMySQL_ValidateConfigは版ごとのコマンドを呼び出し失敗時は層と行を特定する(t *testing.T) {
	f := newFixture(t)
	f.spec.EngineConfig = "max_connections=200\n"
	f.spec.BaseConfig = "bad_var=1\n"
	f.sys.failOn = "--validate-config"
	f.sys.outputs = map[string]string{
		"--no-defaults --user=db-branch --help --verbose": "  --max-connections=#\n  --bad-var=#\n",
	}
	// Inject a specific mysqld error via failOn override.
	f.srv.Run = &validateErrRunner{
		inner:   f.sys,
		trigger: "--validate-config",
		stderr:  "[ERROR] [MY-000067] [Server] unknown variable 'bad_var=1'.",
	}
	err := f.srv.ValidateConfig(ctx, f.spec)
	if !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected ErrInvalidConfigOverride, got %v", err)
	}
	if !strings.Contains(err.Error(), "base layer (line 1: bad_var=1)") {
		t.Fatalf("expected layer/line attribution, got %v", err)
	}

	// MariaDB uses --help --verbose instead of --validate-config.
	fm := mariaFixture(t, "11.4.14")
	fm.sys.outputs = map[string]string{"--no-defaults --user=db-branch --help --verbose": "  --max-connections=#\n"}
	fm.spec.EngineConfig = "max_connections=200\n"
	if err := fm.srv.ValidateConfig(ctx, fm.spec); err != nil {
		t.Fatalf("MariaDB valid ValidateConfig failed: %v", err)
	}
	if !calledWith(fm, "mariadbd", "--help --verbose") {
		t.Errorf("expected mariadbd --help --verbose, got %v", fm.sys.calls)
	}

	// MySQL valid ValidateConfig with zero Port/MemoryMB and adaptOptions note.
	fv := newFixture(t)
	fv.spec.Runtime = domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}
	fv.sys.outputs = map[string]string{"--no-defaults --user=db-branch --help --verbose": "  --binlog-expire-logs-seconds=#\n"}
	fv.spec.Port = 0
	fv.spec.MemoryMB = 0
	fv.spec.EngineConfig = "expire_logs_days=7\n"
	if err := fv.srv.ValidateConfig(ctx, fv.spec); err != nil {
		t.Fatalf("MySQL valid ValidateConfig failed: %v", err)
	}
	if !calledWith(fv, "mysqld", "--validate-config") {
		t.Errorf("expected --validate-config, got %v", fv.sys.calls)
	}
}

func TestMySQL_ValidateConfigはヘルプ出力の完全一致で未知キーや省略形を拒否しキャッシュする(t *testing.T) {
	helpOut := strings.Join([]string{
		"mysqld  Ver 11.4.14-MariaDB for debian-linux-gnu on x86_64",
		"  --help              Display this help and exit.",
		"  --init-file=name    Read SQL commands from this file at startup",
		"  --max-connections=# The number of simultaneous clients allowed",
		"  --plugin-dir=name   Directory for plugins",
		"  --sql-mode=name     Sets the sql mode.",
		"  --external-locking  Use system locking.",
		"  --binlog-expire-logs-seconds=# Expire seconds",
		"  --expire-logs-days=# Expire days",
	}, "\n")

	// Cross-layer LineNum collision: EngineConfig line 1 invalid must NOT match BaseConfig line 1 adapted key.
	fc := newFixture(t)
	fc.spec.Runtime = domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}
	fc.srv.Run = &helpRunner{fakeSystem: fc.sys, helpOut: helpOut}
	fc.spec.EngineConfig = "max-connect=200\n"
	fc.spec.BaseConfig = "expire_logs_days=7\n"
	if err := fc.srv.ValidateConfig(ctx, fc.spec); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected cross-layer LineNum collision to be rejected, got %v", err)
	}

	// ValidateConfig (registering config on 8.4) still rejects removed options that adaptConfigEntries drops.
	fr := newFixture(t)
	fr.spec.Runtime = domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}
	fr.srv.Run = &helpRunner{fakeSystem: fr.sys, helpOut: helpOut}
	fr.spec.BaseConfig = "default_authentication_plugin=mysql_native_password\n"
	if err := fr.srv.ValidateConfig(ctx, fr.spec); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected ValidateConfig to reject dropped removed option on 8.4, got %v", err)
	}

	// Fail-closed when --help --verbose produces zero parsed options.
	fe := newFixture(t)
	fe.srv.Run = &helpRunner{fakeSystem: fe.sys, helpOut: ""}
	fe.spec.BaseConfig = "max_connections=200\n"
	if err := fe.srv.ValidateConfig(ctx, fe.spec); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected fail-closed on empty --help --verbose output, got %v", err)
	}

	for _, tc := range []struct {
		name    string
		runtime domain.RuntimeRef
	}{
		{"mysql-5.7", domain.RuntimeRef{Engine: domain.MySQL, Version: "5.7.44"}},
		{"mysql-8.0", domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.46"}},
		{"mysql-8.4", domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}},
		{"mariadb-11.4", domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.runtime.Engine == domain.MariaDB {
				f = mariaFixture(t, tc.runtime.Version)
			} else {
				f.spec.Runtime = tc.runtime
			}
			runner := &helpRunner{fakeSystem: f.sys, helpOut: helpOut}
			f.srv.Run = runner

			// Abbreviated non-forbidden option must be rejected because it's not an exact option.
			f.spec.BaseConfig = "max-connect=200\n"
			if err := f.srv.ValidateConfig(ctx, f.spec); !errors.Is(err, domain.ErrInvalidConfigOverride) {
				t.Fatalf("expected abbreviation rejection, got %v", err)
			}

			// Exact option succeeds and uses cached help output on second call.
			f.spec.BaseConfig = "max_connections=200\nskip-external-locking\n"
			if err := f.srv.ValidateConfig(ctx, f.spec); err != nil {
				t.Fatalf("expected exact option to succeed, got %v", err)
			}
			if runner.helpCalls != 1 {
				t.Errorf("helpCalls = %d, want 1 (cached)", runner.helpCalls)
			}
		})
	}
}

type helpRunner struct {
	*fakeSystem
	helpOut   string
	helpCalls int
}

func (h *helpRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if slices.Contains(args, "--no-defaults") && slices.Contains(args, "--help") {
		h.helpCalls++
		return []byte(h.helpOut), nil
	}
	return h.fakeSystem.Run(ctx, name, args...)
}

func TestMySQL_起動失敗時に上書き由来のエラーなら層と行を示す(t *testing.T) {
	f := newFixture(t)
	f.spec.EngineConfig = "sql_mode=STRICT_ALL_TABLES\nunknown_eng_var=1\n"
	f.sys.pingFails = 1 << 30
	f.sys.crashes = true
	f.sys.onStart = "2026-12-10T00:00:00Z 0 [ERROR] [MY-000067] [Server] unknown variable 'unknown_eng_var=1'.\n"

	err := f.srv.Start(ctx, f.spec)
	if err == nil {
		t.Fatal("expected start failure")
	}
	if !strings.Contains(err.Error(), "engine layer (line 2: unknown_eng_var=1)") {
		t.Fatalf("expected engine layer line 2 attribution, got: %v", err)
	}
}

type validateErrRunner struct {
	inner   *fakeSystem
	trigger string
	stderr  string
}

func (r *validateErrRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return r.RunInputEnv(ctx, nil, nil, name, args...)
}

func (r *validateErrRunner) RunInput(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	return r.inner.RunInputEnv(ctx, nil, in, name, args...)
}

func (r *validateErrRunner) RunInputEnv(ctx context.Context, env []string, in io.Reader, name string, args ...string) ([]byte, error) {
	call := filepath.Base(name) + " " + strings.Join(args, " ")
	if strings.Contains(call, r.trigger) {
		return []byte(r.stderr), &execx.Error{Command: call, Stderr: r.stderr, Err: errors.New("exit 1")}
	}
	return r.inner.RunInputEnv(ctx, env, in, name, args...)
}
