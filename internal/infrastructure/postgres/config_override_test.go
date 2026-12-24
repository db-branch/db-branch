package postgres_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/execx"
	"github.com/db-branch/db-branch/internal/infrastructure/postgres"
)

func TestPostgres_overrideファイルを作成しpostgresql_conf末尾で読み込む(t *testing.T) {
	f := newFixture(t)
	confPath := filepath.Join(f.spec.DataDir, "postgresql.conf")
	_ = os.WriteFile(confPath, []byte("max_connections = 100\ninclude_if_exists = 'db-branch.override.conf'\nshared_buffers = 128MB\n"), 0o600)

	var warnings []string
	f.spec.EngineConfig = "work_mem = 32MB\nlog_statement = 'all'\n"
	f.spec.BaseConfig = "work_mem = 64MB\nmaintenance_work_mem = 128MB\n"
	f.spec.Extra = []string{"log_statement = 'ddl'"}
	f.spec.OnConfigWarnings = func(w []string) { warnings = append(warnings, w...) }

	if err := f.srv.PrepareClone(ctx, f.spec); err != nil {
		t.Fatalf("PrepareClone: %v", err)
	}

	pgConf, _ := os.ReadFile(confPath)
	// include_if_exists must appear at the very end so it overrides earlier postgresql.conf entries.
	trimmedConf := strings.TrimSpace(string(pgConf))
	if !strings.HasSuffix(trimmedConf, "include_if_exists = 'db-branch.override.conf'") {
		t.Fatalf("expected include_if_exists at end of postgresql.conf:\n%s", pgConf)
	}
	if strings.Count(string(pgConf), "db-branch.override.conf") != 1 {
		t.Fatalf("expected single include_if_exists line:\n%s", pgConf)
	}

	ovPath := filepath.Join(f.spec.DataDir, postgres.OverrideConfName)
	ovRaw, err := os.ReadFile(ovPath)
	if err != nil {
		t.Fatalf("read override conf: %v", err)
	}
	ov := string(ovRaw)
	if strings.Contains(ov, "work_mem = 32MB") {
		t.Errorf("engine work_mem should be shadowed by base work_mem:\n%s", ov)
	}
	if strings.Contains(ov, "log_statement = 'all'") {
		t.Errorf("engine log_statement should be omitted when module overrides it:\n%s", ov)
	}
	posBaseWM := strings.Index(ov, "work_mem = 64MB\n")
	posModLog := strings.Index(ov, "log_statement = 'ddl'\n")
	if posBaseWM < 0 || posModLog <= posBaseWM {
		t.Fatalf("unexpected override conf content:\n%s", ov)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "log_statement") {
		t.Fatalf("warnings = %v", warnings)
	}

	eff := f.srv.InspectConfig(ctx, f.spec)
	byKey := map[string]domain.ConfigEntry{}
	for _, e := range eff.Entries {
		byKey[e.Key] = e
	}
	if byKey["work_mem"].Value != "64MB" || byKey["work_mem"].Layer != domain.ConfigLayerBase {
		t.Errorf("work_mem = %+v", byKey["work_mem"])
	}
	if byKey["log_statement"].Value != "'ddl'" || byKey["log_statement"].Layer != domain.ConfigLayerModule {
		t.Errorf("log_statement = %+v", byKey["log_statement"])
	}
	if byKey["shared_buffers"].Layer != domain.ConfigLayerFixed {
		t.Errorf("shared_buffers = %+v", byKey["shared_buffers"])
	}
}

func TestPostgres_ValidateConfigはpostgres_Cで検査し失敗時は層と行を返す(t *testing.T) {
	f := newFixture(t)
	f.spec.EngineConfig = "work_mem = 32MB\n"
	// Valid path succeeds.
	if err := f.srv.ValidateConfig(ctx, f.spec); err != nil {
		t.Fatalf("valid ValidateConfig: %v", err)
	}
	if !f.sys.called(" -C work_mem") {
		t.Errorf("expected postgres -C work_mem call, got %v", f.sys.calls)
	}

	f.spec.BaseConfig = "bad_guc = 1\n"
	f.srv.Run = &pgValidateRunner{
		fakeSystem: f.sys,
		stderr:     `FATAL: unrecognized configuration parameter "bad_guc" in file "/tmp/pgdata/db-branch.override.conf" line 3`,
	}
	err := f.srv.ValidateConfig(ctx, f.spec)
	if !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected ErrInvalidConfigOverride, got %v", err)
	}
	if !strings.Contains(err.Error(), "base layer (line 1: bad_guc = 1)") {
		t.Fatalf("expected base layer line 1 attribution, got %v", err)
	}

	// InspectConfig includes shared_preload_libraries when present in postgresql.conf.
	_ = os.WriteFile(filepath.Join(f.spec.DataDir, "postgresql.conf"), []byte("shared_preload_libraries = 'pg_stat_statements'\n"), 0o600)
	eff := f.srv.InspectConfig(ctx, f.spec)
	foundPreload := false
	for _, e := range eff.Entries {
		if e.Key == "shared_preload_libraries" && e.Layer == domain.ConfigLayerFixed {
			foundPreload = true
		}
	}
	if !foundPreload {
		t.Errorf("expected shared_preload_libraries in InspectConfig: %+v", eff.Entries)
	}
	// Empty postgresql.conf gets include_if_exists appended cleanly.
	emptyDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(emptyDir, "postgresql.conf"), []byte(""), 0o600)
	if _, _, err := postgres.ApplyOverrideConf(emptyDir, f.spec); err != nil {
		t.Fatalf("ApplyOverrideConf empty: %v", err)
	}
	// InspectConfig falls back to InstalledPreloads when postgresql.conf has no preloads.
	noConf := f.spec
	noConf.DataDir = t.TempDir()
	_ = os.MkdirAll(filepath.Join(f.rt, "lib"), 0o755)
	_ = os.WriteFile(filepath.Join(f.rt, "lib", "pg_stat_statements.so"), []byte("so"), 0o644)
	eff2 := f.srv.InspectConfig(ctx, noConf)
	if !strings.Contains(eff2.Entries[len(eff2.Entries)-1].Line, "=") {
		t.Errorf("unexpected InspectConfig entries: %+v", eff2.Entries)
	}
	// ValidateConfig empty-output error falls back to err.Error().
	f.srv.Run = &pgValidateRunner{fakeSystem: f.sys, stderr: ""}
	if err := f.srv.ValidateConfig(ctx, f.spec); !errors.Is(err, domain.ErrInvalidConfigOverride) {
		t.Fatalf("expected ErrInvalidConfigOverride on empty stderr, got %v", err)
	}
	// syncConf returns chown error on override file.
	f.srv.Run = f.sys
	f.srv.Chown = func(p string) error {
		if strings.HasSuffix(p, postgres.OverrideConfName) {
			return errors.New("chown override fail")
		}
		return nil
	}
	if err := f.srv.PrepareClone(ctx, f.spec); err == nil {
		t.Fatal("expected chown error on override file")
	}
	// ApplyOverrideConf fails when postgresql.conf is a directory, and effectivePreloads handles nil RuntimeDir.
	dirConf := t.TempDir()
	_ = os.Mkdir(filepath.Join(dirConf, "postgresql.conf"), 0o755)
	if _, _, err := postgres.ApplyOverrideConf(dirConf, f.spec); err == nil {
		t.Fatal("expected error when postgresql.conf is a directory")
	}
	f.srv.RuntimeDir = nil
	if effNil := f.srv.InspectConfig(ctx, noConf); len(effNil.Entries) == 0 {
		t.Fatal("expected fixed entries even with nil RuntimeDir")
	}
}

func TestPostgres_起動失敗時に上書き由来のエラーなら層と行を示す(t *testing.T) {
	f := newFixture(t)
	_ = os.WriteFile(filepath.Join(f.spec.DataDir, "postgresql.conf"), []byte("max_connections = 100\n"), 0o600)
	f.spec.EngineConfig = "work_mem = 32MB\nbad_guc = 1\n"
	f.sys.notReady = 1 << 30
	f.sys.crashes = true
	f.sys.outputs = map[string]string{
		"journalctl": `FATAL: unrecognized configuration parameter "bad_guc" in file "` + filepath.Join(f.spec.DataDir, postgres.OverrideConfName) + `" line 3`,
	}
	err := f.srv.Start(ctx, f.spec)
	if err == nil {
		t.Fatal("expected start failure")
	}
	if !strings.Contains(err.Error(), "engine layer (line 2: bad_guc = 1)") {
		t.Fatalf("expected engine layer line 2 attribution, got: %v", err)
	}
}

type pgValidateRunner struct {
	*fakeSystem
	stderr string
}

func (r *pgValidateRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return r.RunInput(ctx, nil, name, args...)
}

func (r *pgValidateRunner) RunInput(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ")
	if strings.Contains(call, " -C ") {
		return []byte(r.stderr), &execx.Error{Command: call, Stderr: r.stderr, Err: errors.New("exit 1")}
	}
	return r.fakeSystem.RunInput(ctx, in, name, args...)
}
