package postgres_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/postgres"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimeprovider"
)

func TestFixupExtension_PostGISはシンボリックリンクだけ作りtrustedにしない(t *testing.T) {
	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	staging := t.TempDir()
	extDir := filepath.Join(staging, "usr/share/postgresql/18/extension")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(extDir, "postgis-3.control"), []byte("default_version = '3.7.0'\n"), 0o644)
	_ = os.WriteFile(filepath.Join(extDir, "postgis_topology-3.control"), []byte("default_version = '3.7.0'\n"), 0o644)
	_ = os.WriteFile(filepath.Join(extDir, "postgis_raster-3.control"), []byte("default_version = '3.7.0'\n"), 0o644)

	if err := postgres.FixupExtension(ctx, ref, domain.InstalledExtension{Name: "postgis"}, staging, ""); err != nil {
		t.Fatalf("FixupExtension(postgis): %v", err)
	}
	for _, base := range []string{"postgis", "postgis_topology", "postgis_raster"} {
		target, err := os.Readlink(filepath.Join(extDir, base+".control"))
		if err != nil || target != base+"-3.control" {
			t.Fatalf("%s.control symlink = (%q, %v)", base, target, err)
		}
	}
	// No PostGIS control file may be marked trusted: the scripts would run as a superuser.
	for _, ctrl := range []string{"postgis-3.control", "postgis_topology-3.control", "postgis_raster-3.control"} {
		raw, _ := os.ReadFile(filepath.Join(extDir, ctrl))
		if strings.Contains(string(raw), "trusted") {
			t.Fatalf("%s must not be marked trusted:\n%s", ctrl, raw)
		}
	}

	// pg_cron must stay untrusted.
	_ = os.WriteFile(filepath.Join(extDir, "pg_cron.control"), []byte("default_version = '1.6'\n"), 0o644)
	if err := postgres.FixupExtension(ctx, ref, domain.InstalledExtension{Name: "pg_cron"}, staging, ""); err != nil {
		t.Fatalf("FixupExtension(pg_cron): %v", err)
	}
	cronRaw, _ := os.ReadFile(filepath.Join(extDir, "pg_cron.control"))
	if strings.Contains(string(cronRaw), "trusted") {
		t.Fatalf("pg_cron must not be marked trusted")
	}

	// Idempotent if trusted = true already present; missing extDir is a no-op.
	_ = os.WriteFile(filepath.Join(extDir, "hypopg.control"), []byte("# comment\ntrusted = true\n"), 0o644)
	if err := postgres.FixupExtension(ctx, ref, domain.InstalledExtension{Name: "hypopg"}, staging, ""); err != nil {
		t.Fatalf("FixupExtension(hypopg idempotent): %v", err)
	}
	if err := postgres.FixupExtension(ctx, ref, domain.InstalledExtension{Name: "pgvector"}, t.TempDir(), ""); err != nil {
		t.Fatalf("FixupExtension(empty staging): %v", err)
	}
}

func TestInstalledPreloadsAndApplyRuntimeConf_設定を安全に更新し削除も反映する(t *testing.T) {
	rtDir := t.TempDir()
	libDir := filepath.Join(rtDir, "usr/lib/postgresql/18/lib")
	_ = os.MkdirAll(libDir, 0o755)
	_ = os.WriteFile(filepath.Join(libDir, "pg_stat_statements.so"), []byte("so"), 0o644)
	_ = os.WriteFile(filepath.Join(libDir, "pg_cron.so"), []byte("so"), 0o644)
	_ = os.WriteFile(filepath.Join(libDir, "timescaledb.so"), []byte("so"), 0o644)
	_ = os.WriteFile(filepath.Join(libDir, "auto_explain.so"), []byte("so"), 0o644)

	manifestDir := filepath.Join(rtDir, ".db-branch-extensions")
	_ = os.MkdirAll(manifestDir, 0o755)
	_ = os.WriteFile(filepath.Join(manifestDir, "pg_cron.json"), []byte(`{"name":"pg_cron","preload":["pg_cron"]}`), 0o644)
	_ = os.WriteFile(filepath.Join(manifestDir, "timescaledb.json"), []byte(`{"name":"timescaledb","preload":["timescaledb"]}`), 0o644)
	// Missing .so should be skipped safely; subdirectories and non-json ignored.
	_ = os.MkdirAll(filepath.Join(manifestDir, "subdir"), 0o755)
	_ = os.WriteFile(filepath.Join(manifestDir, "readme.txt"), []byte("hi"), 0o644)
	_ = os.WriteFile(filepath.Join(manifestDir, "pgaudit.json"), []byte(`{"name":"pgaudit","preload":["pgaudit"]}`), 0o644)

	preloads := postgres.InstalledPreloads(rtDir)
	for _, want := range []string{"pg_stat_statements", "pg_cron", "timescaledb"} {
		if !slices.Contains(preloads, want) {
			t.Fatalf("InstalledPreloads = %v, missing %s", preloads, want)
		}
	}
	if slices.Contains(preloads, "pgaudit") {
		t.Fatalf("pgaudit.so is absent, should not be in preloads: %v", preloads)
	}

	dataDir := t.TempDir()
	confPath := filepath.Join(dataDir, "postgresql.conf")
	_ = os.WriteFile(confPath, []byte("#shared_preload_libraries = ''\t# (change requires restart)\nshared_buffers = 128MB\n"), 0o644)

	if err := postgres.ApplyRuntimeConf(dataDir, rtDir); err != nil {
		t.Fatalf("ApplyRuntimeConf: %v", err)
	}
	raw, _ := os.ReadFile(confPath)
	txt := string(raw)
	if !strings.Contains(txt, "shared_preload_libraries = 'pg_stat_statements, pg_cron, timescaledb'") {
		t.Fatalf("unexpected postgresql.conf:\n%s", txt)
	}
	if !strings.Contains(txt, "cron.use_background_workers = on") || !strings.Contains(txt, "timescaledb.telemetry_level = off") {
		t.Fatalf("missing pg_cron/timescaledb settings:\n%s", txt)
	}

	// Preserve valid custom preload (auto_explain) while dropping removed pg_cron.
	_ = os.WriteFile(confPath, []byte("shared_preload_libraries = 'auto_explain, pg_cron, removed_ext'\ncron.use_background_workers = on\n"), 0o644)
	_ = os.Remove(filepath.Join(manifestDir, "pg_cron.json"))
	_ = os.Remove(filepath.Join(libDir, "pg_cron.so"))
	if err := postgres.ApplyRuntimeConf(dataDir, rtDir); err != nil {
		t.Fatalf("ApplyRuntimeConf after remove: %v", err)
	}
	raw2, _ := os.ReadFile(confPath)
	txt2 := string(raw2)
	if strings.Contains(txt2, "pg_cron") || strings.Contains(txt2, "removed_ext") || strings.Contains(txt2, "cron.use_background_workers") {
		t.Fatalf("removed extensions leaked in postgresql.conf:\n%s", txt2)
	}
	if !strings.Contains(txt2, "auto_explain") || !strings.Contains(txt2, "timescaledb") {
		t.Fatalf("expected auto_explain and timescaledb in postgresql.conf:\n%s", txt2)
	}

	// Append shared_preload_libraries when line is missing, and parse unquoted conf line.
	noLineConf := filepath.Join(t.TempDir(), "postgresql.conf")
	_ = os.WriteFile(noLineConf, []byte("max_connections = 100\n"), 0o644)
	if err := postgres.ApplyRuntimeConf(filepath.Dir(noLineConf), rtDir); err != nil {
		t.Fatalf("ApplyRuntimeConf append: %v", err)
	}
	appended, _ := os.ReadFile(noLineConf)
	if !strings.Contains(string(appended), "shared_preload_libraries = 'pg_stat_statements, timescaledb'") {
		t.Fatalf("expected appended shared_preload_libraries, got:\n%s", appended)
	}
	// Calling again is a no-op.
	if err := postgres.ApplyRuntimeConf(filepath.Dir(noLineConf), rtDir); err != nil {
		t.Fatalf("ApplyRuntimeConf idempotent: %v", err)
	}
	if libs := postgres.ParseSharedPreloadLibraries("# ignored\nshared_preload_libraries = pg_stat_statements # comment\n"); len(libs) != 1 || libs[0] != "pg_stat_statements" {
		t.Fatalf("ParseSharedPreloadLibraries unquoted = %v", libs)
	}

	// Base runtimes storing shared objects under <rt>/lib/ and <rt>/lib/postgresql/ must also be detected.
	baseRt := t.TempDir()
	_ = os.MkdirAll(filepath.Join(baseRt, "lib/postgresql"), 0o755)
	_ = os.WriteFile(filepath.Join(baseRt, "lib/pg_stat_statements.so"), []byte("so"), 0o644)
	_ = os.WriteFile(filepath.Join(baseRt, "lib/postgresql/custom_mod.so"), []byte("so"), 0o644)
	baseData := t.TempDir()
	baseConf := filepath.Join(baseData, "postgresql.conf")
	_ = os.WriteFile(baseConf, []byte("shared_preload_libraries = 'custom_mod, ../bad'\n"), 0o644)
	if err := postgres.ApplyRuntimeConf(baseData, baseRt); err != nil {
		t.Fatalf("ApplyRuntimeConf base lib layout: %v", err)
	}
	baseRaw, _ := os.ReadFile(baseConf)
	if !strings.Contains(string(baseRaw), "shared_preload_libraries = 'pg_stat_statements, custom_mod'") {
		t.Fatalf("expected lib/ and lib/postgresql/ preloads preserved, got:\n%s", baseRaw)
	}
}

func TestServer_PROJ環境変数と拡張利用記録とマイナーアップグレード検査(t *testing.T) {
	f := newFixture(t)
	_ = os.MkdirAll(filepath.Join(f.rt, "usr/share/proj"), 0o755)
	_ = os.WriteFile(filepath.Join(f.spec.DataDir, "postgresql.conf"), []byte("#shared_preload_libraries = ''\n"), 0o644)

	if err := f.srv.Start(ctx, f.spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	envBytes, err := os.ReadFile(filepath.Join(f.state, f.spec.ID, "env"))
	if err != nil {
		t.Fatal(err)
	}
	envStr := string(envBytes)
	if !strings.Contains(envStr, "PROJ_DATA="+filepath.Join(f.rt, "usr/share/proj")) ||
		!strings.Contains(envStr, "PROJ_LIB="+filepath.Join(f.rt, "usr/share/proj")) {
		t.Fatalf("env missing PROJ_DATA/PROJ_LIB:\n%s", envStr)
	}

	// InstanceExtensions when running queries live pg_extension and updates StateRoot cache;
	// when stopped reads StateRoot cache + postgresql.conf shared_preload_libraries.
	f.sys.outputs = map[string]string{
		"NOT datistemplate": "postgres\nappdb\n",
		"pg_extension":      "vector\npostgis\n",
	}
	exts, err := f.srv.InstanceExtensions(ctx, f.spec)
	if err != nil {
		t.Fatalf("InstanceExtensions running: %v", err)
	}
	if !slices.Contains(exts, "vector") || !slices.Contains(exts, "postgis") {
		t.Fatalf("exts = %v", exts)
	}

	// Stop server and check fallback to cached extensions.txt without treating auto-injected
	// shared_preload_libraries (e.g. pg_cron/pgaudit) as active SQL usage.
	_ = f.srv.Stop(ctx, f.spec, domain.StopClean)
	_ = os.WriteFile(filepath.Join(f.spec.DataDir, "postgresql.conf"), []byte("shared_preload_libraries = 'pg_cron'\n"), 0o644)
	extsStopped, err := f.srv.InstanceExtensions(ctx, f.spec)
	if err != nil {
		t.Fatalf("InstanceExtensions stopped: %v", err)
	}
	if !slices.Contains(extsStopped, "vector") {
		t.Fatalf("extsStopped = %v, missing cached vector", extsStopped)
	}
	if slices.Contains(extsStopped, "pg_cron") {
		t.Fatalf("extsStopped = %v, auto-injected shared_preload_libraries must not block removal", extsStopped)
	}

	// Minor upgrade CheckUpgrade catches missing extension in target runtime (including postgis_*).
	setupPGMajorRuntimes(t, &f, "18.6", "18.7", map[string]string{})
	f.spec.Runtime = domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"}
	_ = os.WriteFile(filepath.Join(f.spec.DataDir, "PG_VERSION"), []byte("18\n"), 0o644)
	f.sys.outputs = map[string]string{
		"NOT datistemplate": "postgres\n",
		"pg_extension":      "vector|0.8.7\npostgis_topology|3.7.0\n",
	}
	plan, err := f.srv.CheckUpgrade(ctx, f.spec, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}, domain.Login{})
	if err != nil {
		t.Fatalf("CheckUpgrade minor: %v", err)
	}
	if !domain.HasErrors(plan.Findings) || !strings.Contains(plan.Findings[1].Message, "pgvector") {
		t.Fatalf("expected error finding for missing vector in 18.7, got %+v", plan.Findings)
	}

	// prepareStart updates postgresql.conf via syncConf and includes PROJ_DATA/PROJ_LIB when usr/share/proj exists.
	_ = os.MkdirAll(filepath.Join(f.rt, "18.7/usr/share/proj"), 0o755)
	_ = os.MkdirAll(filepath.Join(f.rt, "18.7/.db-branch-extensions"), 0o755)
	_ = os.MkdirAll(filepath.Join(f.rt, "18.7/usr/lib/postgresql/18/lib"), 0o755)
	_ = os.WriteFile(filepath.Join(f.rt, "18.7/.db-branch-extensions/pg_cron.json"), []byte(`{"name":"pg_cron","preload":["pg_cron"]}`), 0o644)
	_ = os.WriteFile(filepath.Join(f.rt, "18.7/usr/lib/postgresql/18/lib/pg_cron.so"), []byte("so"), 0o644)
	_ = os.WriteFile(filepath.Join(f.spec.DataDir, "postgresql.conf"), []byte("shared_preload_libraries = 'stale_removed'\n"), 0o644)
	f.spec.Runtime = domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	prov := postgres.NewProvider(f.srv, runtimeprovider.Hooks{})
	inst := domain.InstanceSpec{
		ID: f.spec.ID, Runtime: f.spec.Runtime, DataDir: f.spec.DataDir,
		Ports: map[string]int{"postgres": f.spec.Port}, Limits: domain.ResourceLimits{MemoryMB: f.spec.MemoryMB},
	}
	plan2, err := prov.PrepareStart(ctx, inst)
	if err != nil {
		t.Fatalf("PrepareStart: %v", err)
	}
	if plan2.Env["PROJ_DATA"] == "" || plan2.Env["PROJ_LIB"] == "" {
		t.Fatalf("expected PROJ_DATA/PROJ_LIB in LaunchPlan.Env, got %v", plan2.Env)
	}
	if prepConf, _ := os.ReadFile(filepath.Join(f.spec.DataDir, "postgresql.conf")); !strings.Contains(string(prepConf), "shared_preload_libraries = 'pg_cron'") || strings.Contains(string(prepConf), "stale_removed") {
		t.Fatalf("PrepareStart did not sync postgresql.conf via ApplyRuntimeConf:\n%s", prepConf)
	}

	// PrepareStart also withdraws a trusted flag that an older version wrote into PostGIS.
	pgisCtl := filepath.Join(f.rt, "18.7/usr/share/postgresql/18/extension/postgis-3.control")
	writeControl(t, pgisCtl, "default_version = '3.7.0'\ntrusted = true\n")
	if _, err := prov.PrepareStart(ctx, inst); err != nil {
		t.Fatalf("PrepareStart(postgis trusted): %v", err)
	}
	if got := readFile(t, pgisCtl); strings.Contains(got, "trusted") {
		t.Fatalf("PrepareStart left postgis trusted:\n%s", got)
	}

	// A PostGIS control file that cannot be corrected stops the start instead of leaving it trusted.
	if os.Geteuid() != 0 {
		writeControl(t, pgisCtl, "trusted = true\n")
		_ = os.Chmod(pgisCtl, 0o444)
		if _, err := prov.PrepareStart(ctx, inst); err == nil {
			t.Fatal("PrepareStart must fail when postgis trusted cannot be withdrawn")
		}
		_ = os.Chmod(pgisCtl, 0o644)
	}

	// InstanceExtensions propagates systemd ActiveState lookup failure instead of falling back to cache.
	f.sys.failOn = "--property=ActiveState"
	if _, err := f.srv.InstanceExtensions(ctx, f.spec); err == nil {
		t.Fatal("expected InstanceExtensions to fail when systemctl ActiveState fails")
	}
	f.sys.failOn = ""

	// Duplicate db:ext lines in pg_extension output are deduplicated; checkExtensionsInTarget checks them cleanly.
	f.sys.outputs = map[string]string{
		"NOT datistemplate": "postgres\n",
		"pg_extension":      "vector|0.8.7\nvector|0.8.7\npostgis_topology|3.7.0\n",
	}
	planDup, err := f.srv.CheckUpgrade(ctx, f.spec, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}, domain.Login{})
	if err != nil || !domain.HasErrors(planDup.Findings) {
		t.Fatalf("expected deduplicated error finding, got (%+v, %v)", planDup, err)
	}

	// checkExtensionsInTarget falls back to cached extensions when live databases query fails.
	f.sys.failOn = "NOT datistemplate"
	if planErr, err := f.srv.CheckUpgrade(ctx, f.spec, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.8"}, domain.Login{}); err != nil || !domain.HasErrors(planErr.Findings) {
		t.Fatalf("expected missing cached extensions to be caught, got (%+v, %v)", planErr, err)
	}
	f.sys.failOn = ""

	// InstanceExtensions when postgresql.conf is missing still succeeds; RecordExtensions with empty StateRoot is a no-op;
	// InstancePreloads returns nil when DataDir is empty or conf is absent.
	if got := f.srv.InstancePreloads(domain.Server{}); len(got) != 0 {
		t.Fatalf("empty DataDir InstancePreloads = %v", got)
	}
	_ = os.Remove(filepath.Join(f.spec.DataDir, "postgresql.conf"))
	if got := f.srv.InstancePreloads(f.spec); len(got) != 0 {
		t.Fatalf("missing conf InstancePreloads = %v", got)
	}
	if _, err := f.srv.InstanceExtensions(ctx, f.spec); err != nil {
		t.Fatalf("InstanceExtensions without conf: %v", err)
	}
	// ApplyRuntimeConf with missing postgresql.conf is a no-op, and with timescaledb.telemetry_level already set preserves it.
	if err := postgres.ApplyRuntimeConf(f.spec.DataDir, f.rt); err != nil {
		t.Fatalf("ApplyRuntimeConf missing conf: %v", err)
	}
	_ = os.MkdirAll(f.spec.DataDir, 0o755)
	_ = os.MkdirAll(filepath.Join(f.rt, ".db-branch-extensions"), 0o755)
	if err := os.WriteFile(filepath.Join(f.spec.DataDir, "postgresql.conf"), []byte("timescaledb.telemetry_level = basic\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.rt, ".db-branch-extensions", "timescaledb.json"), []byte(`{"name":"timescaledb","preload":["timescaledb"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(f.rt, "usr", "lib", "postgresql", "18", "lib"), 0o755)
	_ = os.WriteFile(filepath.Join(f.rt, "usr", "lib", "postgresql", "18", "lib", "timescaledb.so"), []byte("so"), 0o644)
	if err := postgres.ApplyRuntimeConf(f.spec.DataDir, f.rt); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(f.spec.DataDir, "postgresql.conf")); !strings.Contains(string(got), "timescaledb.telemetry_level = basic") {
		t.Fatalf("expected existing timescaledb.telemetry_level preserved:\n%s", got)
	}
	noState := *f.srv
	noState.StateRoot = ""
	noState.RecordExtensions(ctx, f.spec)

	// User-configured cron.use_background_workers = off is preserved across ApplyRuntimeConf.
	cronRT := f.rt
	_ = os.MkdirAll(filepath.Join(cronRT, ".db-branch-extensions"), 0o755)
	_ = os.WriteFile(filepath.Join(cronRT, ".db-branch-extensions", "pg_cron.json"), []byte(`{"name":"pg_cron","preload":["pg_cron"]}`), 0o644)
	_ = os.MkdirAll(filepath.Join(cronRT, "usr", "lib", "postgresql", "18", "lib"), 0o755)
	_ = os.WriteFile(filepath.Join(cronRT, "usr", "lib", "postgresql", "18", "lib", "pg_cron.so"), []byte("so"), 0o644)
	_ = os.WriteFile(filepath.Join(f.spec.DataDir, "postgresql.conf"), []byte("shared_preload_libraries = ''\ncron.use_background_workers = off\n"), 0o644)
	if err := postgres.ApplyRuntimeConf(f.spec.DataDir, cronRT); err != nil {
		t.Fatal(err)
	}
	gotConf, _ := os.ReadFile(filepath.Join(f.spec.DataDir, "postgresql.conf"))
	if !strings.Contains(string(gotConf), "cron.use_background_workers = off") {
		t.Fatalf("ApplyRuntimeConf overwrote user setting:\n%s", gotConf)
	}

	// Stopped minor CheckUpgrade inspects cached extensions.txt without live psql.
	_ = f.srv.Start(ctx, f.spec)
	f.sys.outputs = map[string]string{
		"NOT datistemplate": "postgres\n",
		"pg_extension":      "vector|0.8.2\n",
	}
	f.srv.RecordExtensions(ctx, f.spec)
	_ = f.srv.Stop(ctx, f.spec, domain.StopClean)
	planStopped, err := f.srv.CheckUpgrade(ctx, f.spec, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.9"}, domain.Login{})
	if err != nil || !domain.HasErrors(planStopped.Findings) {
		t.Fatalf("stopped CheckUpgrade did not catch missing cached extension: (%+v, %v)", planStopped, err)
	}
	// Running InstanceExtensions propagates psqlQuery failure instead of overwriting cache.
	_ = f.srv.Start(ctx, f.spec)
	f.sys.outputs = map[string]string{"NOT datistemplate": "postgres\n"}
	f.sys.failOn = "pg_extension"
	if _, err := f.srv.InstanceExtensions(ctx, f.spec); err == nil {
		t.Fatal("expected error when running psqlQuery fails")
	}
	f.sys.failOn = ""
}

func writeControl(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRevokePostGISTrusted_追記済みのtrustedを外しpgvectorは変えない(t *testing.T) {
	rt := t.TempDir()
	extDir := filepath.Join(rt, "usr/share/postgresql/18/extension")
	writeControl(t, filepath.Join(extDir, "postgis-3.control"), "default_version = '3.7.0'\ntrusted = true\n")
	writeControl(t, filepath.Join(extDir, "postgis_topology-3.control"), "default_version = '3.7.0'\n  trusted=true  \nrelocatable = false\n")
	writeControl(t, filepath.Join(extDir, "postgis_raster-3.control"), "default_version = '3.7.0'\n")
	writeControl(t, filepath.Join(extDir, "vector.control"), "default_version = '0.8.7'\ntrusted = true\n")
	if err := os.Symlink("postgis-3.control", filepath.Join(extDir, "postgis.control")); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ { // second run: idempotent
		if err := postgres.RevokePostGISTrusted(rt); err != nil {
			t.Fatalf("RevokePostGISTrusted #%d: %v", i, err)
		}
	}
	if got := readFile(t, filepath.Join(extDir, "postgis-3.control")); got != "default_version = '3.7.0'\n" {
		t.Fatalf("postgis-3.control = %q", got)
	}
	if got := readFile(t, filepath.Join(extDir, "postgis_topology-3.control")); got != "default_version = '3.7.0'\nrelocatable = false\n" {
		t.Fatalf("postgis_topology-3.control = %q", got)
	}
	if got := readFile(t, filepath.Join(extDir, "vector.control")); got != "default_version = '0.8.7'\ntrusted = true\n" {
		t.Fatalf("vector.control must be unchanged, got %q", got)
	}
	if target, err := os.Readlink(filepath.Join(extDir, "postgis.control")); err != nil || target != "postgis-3.control" {
		t.Fatalf("postgis.control link = (%q, %v)", target, err)
	}
}

func TestRevokePostGISTrusted_ランタイム外を指すリンクは書き換えない(t *testing.T) {
	rt := t.TempDir()
	outside := filepath.Join(t.TempDir(), "victim.control")
	writeControl(t, outside, "default_version = '1'\ntrusted = true\n")
	extDir := filepath.Join(rt, "usr/share/postgresql/18/extension")
	writeControl(t, filepath.Join(extDir, "postgis-3.control"), "trusted = true\n")
	// An attacker-controlled link named like a PostGIS control file, pointing outside the runtime.
	if err := os.Symlink(outside, filepath.Join(extDir, "postgis_topology-3.control")); err != nil {
		t.Fatal(err)
	}
	// A symlinked extension directory must not be followed either.
	otherRT := t.TempDir()
	linkedExt := filepath.Join(otherRT, "ext")
	writeControl(t, filepath.Join(linkedExt, "postgis-3.control"), "trusted = true\n")
	if err := os.MkdirAll(filepath.Join(otherRT, "usr/share/postgresql"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkedExt, filepath.Join(otherRT, "usr/share/postgresql/18")); err != nil {
		t.Fatal(err)
	}

	if err := postgres.RevokePostGISTrusted(rt); err != nil {
		t.Fatalf("RevokePostGISTrusted: %v", err)
	}
	if err := postgres.RevokePostGISTrusted(otherRT); err != nil {
		t.Fatalf("RevokePostGISTrusted(linked dir): %v", err)
	}
	if got := readFile(t, outside); got != "default_version = '1'\ntrusted = true\n" {
		t.Fatalf("file outside the runtime was modified: %q", got)
	}
	if got := readFile(t, filepath.Join(linkedExt, "postgis-3.control")); got != "trusted = true\n" {
		t.Fatalf("file behind a symlinked directory was modified: %q", got)
	}
	if got := readFile(t, filepath.Join(extDir, "postgis-3.control")); got != "" {
		t.Fatalf("real file was not fixed: %q", got)
	}
}

func TestRevokePostGISTrusted_拡張が無いランタイムは何もしない(t *testing.T) {
	if err := postgres.RevokePostGISTrusted(t.TempDir()); err != nil {
		t.Fatalf("RevokePostGISTrusted(empty): %v", err)
	}
}

func TestRevokePostGISTrusted_読み書きできないときは黙って成功せずエラーを返す(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	newRT := func() (rt, extDir, ctl string) {
		rt = t.TempDir()
		extDir = filepath.Join(rt, "usr/share/postgresql/18/extension")
		ctl = filepath.Join(extDir, "postgis-3.control")
		writeControl(t, ctl, "trusted = true\n")
		t.Cleanup(func() { _ = os.Chmod(extDir, 0o755); _ = os.Chmod(filepath.Dir(extDir), 0o755) })
		return rt, extDir, ctl
	}

	rt, extDir, _ := newRT()
	if err := os.Chmod(extDir, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := postgres.RevokePostGISTrusted(rt); err == nil {
		t.Fatal("unreadable extension directory must be an error")
	}

	rt, _, ctl := newRT()
	if err := os.Chmod(ctl, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := postgres.RevokePostGISTrusted(rt); err == nil {
		t.Fatal("unreadable control file must be an error")
	}

	rt, _, ctl = newRT()
	if err := os.Chmod(ctl, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := postgres.RevokePostGISTrusted(rt); err == nil {
		t.Fatal("unwritable control file must be an error")
	}

	rt, extDir, _ = newRT()
	pgDir := filepath.Dir(filepath.Dir(extDir))
	t.Cleanup(func() { _ = os.Chmod(pgDir, 0o755) })
	if err := os.Chmod(pgDir, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := postgres.RevokePostGISTrusted(rt); err == nil {
		t.Fatal("unreadable postgresql directory must be an error")
	}
	if err := os.Chmod(pgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Dir(extDir), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := postgres.RevokePostGISTrusted(rt); err != nil {
		t.Fatalf("an unreadable major directory is not a real directory to us: %v", err)
	}
}
