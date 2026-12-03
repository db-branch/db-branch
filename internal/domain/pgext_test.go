package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestSupportedPGExtensions_最低限の8拡張と仕様を満たす(t *testing.T) {
	specs := domain.SupportedPGExtensions()
	want := []string{
		"pgvector",
		"postgis",
		"pg_cron",
		"pg_partman",
		"pgaudit",
		"hypopg",
		"pg_repack",
		"timescaledb",
	}
	got := make([]string, 0, len(specs))
	for _, s := range specs {
		got = append(got, s.Name)
		if len(s.Packages) == 0 {
			t.Errorf("%s: Packages must not be empty", s.Name)
		}
		if len(s.SQLNames) == 0 {
			t.Errorf("%s: SQLNames must not be empty", s.Name)
		}
		if s.License == "" {
			t.Errorf("%s: License must not be empty", s.Name)
		}
	}
	for _, w := range want {
		spec, ok := domain.LookupPGExtension(w)
		if !ok {
			t.Fatalf("LookupPGExtension(%q) = false", w)
		}
		if spec.Name != w {
			t.Errorf("spec.Name = %q, want %q", spec.Name, w)
		}
	}
	if len(got) < len(want) {
		t.Fatalf("SupportedPGExtensions() = %v, want at least %v", got, want)
	}
}

func TestLookupPGExtension_別名を正規化し不正名を拒否する(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"pgvector", "pgvector", true},
		{"vector", "pgvector", true},
		{"  PGVECTOR ", "pgvector", true},
		{"postgis", "postgis", true},
		{"postgis-3", "postgis", true},
		{"pg_cron", "pg_cron", true},
		{"cron", "pg_cron", true},
		{"pg_partman", "pg_partman", true},
		{"partman", "pg_partman", true},
		{"pgaudit", "pgaudit", true},
		{"hypopg", "hypopg", true},
		{"pg_repack", "pg_repack", true},
		{"repack", "pg_repack", true},
		{"timescaledb", "timescaledb", true},
		{"", "", false},
		{"../pgvector", "", false},
		{"unknown_ext", "", false},
	}
	for _, tc := range cases {
		spec, ok := domain.LookupPGExtension(tc.in)
		if ok != tc.ok {
			t.Errorf("LookupPGExtension(%q) ok=%v, want %v", tc.in, ok, tc.ok)
			continue
		}
		if ok && spec.Name != tc.want {
			t.Errorf("LookupPGExtension(%q).Name = %q, want %q", tc.in, spec.Name, tc.want)
		}
	}
}

func TestValidateExtensionName_エラー種別を区別する(t *testing.T) {
	if got, err := domain.ValidateExtensionName("vector"); err != nil || got != "pgvector" {
		t.Fatalf("ValidateExtensionName(vector) = (%q, %v)", got, err)
	}
	if _, err := domain.ValidateExtensionName("../bad"); !errors.Is(err, domain.ErrInvalidExtension) {
		t.Fatalf("expected ErrInvalidExtension for ../bad, got %v", err)
	}
	if _, err := domain.ValidateExtensionName(""); !errors.Is(err, domain.ErrInvalidExtension) {
		t.Fatalf("expected ErrInvalidExtension for empty, got %v", err)
	}
	if _, err := domain.ValidateExtensionName("nonexistent"); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("expected ErrExtensionNotFound for nonexistent, got %v", err)
	}
}

func TestPGExtensionSpec_パッケージ名とプリロードと信頼設定(t *testing.T) {
	pgis, ok := domain.LookupPGExtension("postgis")
	if !ok {
		t.Fatal("postgis not found")
	}
	pkgs := pgis.PackageNames("18")
	if len(pkgs) != 2 || pkgs[0] != "postgresql-18-postgis-3" || pkgs[1] != "postgresql-18-postgis-3-scripts" {
		t.Fatalf("postgis PackageNames(18) = %v", pkgs)
	}
	if pgis.TrustedByInstall || len(pgis.TrustedControlFiles) != 0 {
		t.Fatalf("postgis must NOT be trusted: its scripts run as the bootstrap superuser")
	}

	cron, _ := domain.LookupPGExtension("pg_cron")
	if len(cron.PreloadLibs) != 1 || cron.PreloadLibs[0] != "pg_cron" {
		t.Fatalf("pg_cron PreloadLibs = %v", cron.PreloadLibs)
	}
	if cron.TrustedByInstall {
		t.Fatalf("pg_cron must NOT be trusted for non-superusers")
	}

	ts, _ := domain.LookupPGExtension("timescaledb")
	if ts.License != "Apache-2.0" {
		t.Fatalf("timescaledb License = %q, want Apache-2.0", ts.License)
	}
	if len(ts.PreloadLibs) != 1 || ts.PreloadLibs[0] != "timescaledb" {
		t.Fatalf("timescaledb PreloadLibs = %v", ts.PreloadLibs)
	}
}

func TestCompatMissingSymbol_フォーマットできる(t *testing.T) {
	issue := domain.CompatIssue{
		Kind:     domain.CompatMissingSymbol,
		Binary:   "usr/lib/postgresql/18/lib/postgis-3.so",
		Library:  "bin/postgres",
		Required: "heap_datum_check",
		Hint:     "Upgrade to a newer minor release of PostgreSQL 18.",
	}
	msg := issue.Format()
	if !strings.Contains(msg, "heap_datum_check") || !strings.Contains(msg, "postgis-3.so") {
		t.Fatalf("Format() = %q", msg)
	}
}
