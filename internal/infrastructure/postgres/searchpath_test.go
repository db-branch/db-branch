package postgres_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/infrastructure/postgres"
)

// pinned is what every maintenance connection to a database carries. Options
// given at connect time win over ALTER DATABASE/ROLE ... SET, so the
// maintenance queries do not depend on what the database's owner configured.
const pinned = "PGOPTIONS=-c search_path=pg_catalog,pg_temp"

func Testメンテナンスのpsqlとvacuumdbは接続時に検索パスを固定する(t *testing.T) {
	f := newFixture(t)
	dump := filepath.Join(t.TempDir(), "d.sql")
	if err := os.WriteFile(dump, []byte("SELECT 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() error{
		"UpdateStats":        func() error { return f.srv.UpdateStats(ctx, f.spec) },
		"CreateUser":         func() error { return f.srv.CreateUser(ctx, f.spec, "feature-x", "pw1") },
		"DropUser":           func() error { return f.srv.DropUser(ctx, f.spec, "feature-x") },
		"UpdateMissingStats": func() error { return f.srv.UpdateMissingStats(ctx, f.spec) },
		"Load":               func() error { return f.srv.Load(ctx, f.spec, dump) },
	} {
		f.sys.calls = nil
		if err := run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		seen := 0
		for _, c := range f.sys.calls {
			if !strings.Contains(c, " psql ") && !strings.Contains(c, " vacuumdb ") {
				continue
			}
			seen++
			if !strings.Contains(c, pinned+" ") {
				t.Errorf("%s: client call without pinned options: %q", name, c)
			}
		}
		if seen == 0 {
			t.Errorf("%s: no client call seen: %q", name, f.sys.calls)
		}
	}
}

func TestExecAsはログイン自身の設定を尊重し接続時オプションを足さない(t *testing.T) {
	f := newFixture(t)
	db := useFakeDB(f)
	if err := f.srv.ExecAs(ctx, f.spec, "feature-x", "pw1", "SELECT 1;"); err != nil {
		t.Fatal(err)
	}
	for _, d := range db.dsns {
		if strings.Contains(d, "options") || strings.Contains(d, "search_path") {
			t.Errorf("dsn pins options: %s", d)
		}
	}
}

func TestAdminは外部ツール向けに固定した接続時オプションを渡す(t *testing.T) {
	f := newFixture(t)
	if got := f.srv.Admin(f.spec).Env["PGOPTIONS"]; !strings.HasPrefix(got, strings.TrimPrefix(pinned, "PGOPTIONS=")+" ") {
		t.Errorf("Env[PGOPTIONS] = %q", got)
	}
}

func TestスーパーユーザーのSQLはカタログと関数をpg_catalogで修飾する(t *testing.T) {
	names := []string{"pg_roles", "pg_database", "pg_namespace", "pg_class", "pg_proc", "pg_type", "pg_depend", "pg_extension", "format", "current_database"}
	for label, sql := range map[string]string{
		"ownSQL":     postgres.OwnSQL,
		"extensions": postgres.InstalledExtensionsSQL,
		"upgrade":    postgres.ExtensionVersionsSQL,
	} {
		for _, n := range names {
			all := len(regexp.MustCompile(`\b`+n+`\b`).FindAllString(sql, -1))
			qualified := strings.Count(sql, "pg_catalog."+n)
			if all != qualified {
				t.Errorf("%s: %d of %d references to %s are not qualified with pg_catalog", label, all-qualified, all, n)
			}
		}
	}
	if !strings.HasPrefix(postgres.OwnSQL, "SET search_path = pg_catalog, pg_temp;") {
		t.Errorf("ownSQL does not pin search_path first: %.60s", postgres.OwnSQL)
	}
}
