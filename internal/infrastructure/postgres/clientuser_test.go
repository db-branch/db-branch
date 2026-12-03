package postgres_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/postgres"
)

// psql runs \! and other meta-commands found in its input: a dump or an
// administrator's SQL must reach a psql that is not root.
func TestLoadとExecはサービスユーザーのpsqlへ流しrootのRunnerには流さない(t *testing.T) {
	f := newFixture(t)
	dump := filepath.Join(t.TempDir(), "d.sql")
	if err := os.WriteFile(dump, []byte("\\! id > /var/tmp/x\nSELECT 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() error{
		"Load": func() error { return f.srv.Load(ctx, f.spec, dump) },
		"Exec": func() error { return f.srv.Exec(ctx, f.spec, "\\! id") },
	} {
		f.client.ran, f.sys.stdin = nil, nil
		if err := run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(f.client.ran) != 1 || !strings.Contains(f.client.ran[0], " psql ") {
			t.Fatalf("%s: want exactly the user psql as the service user, got %q", name, f.client.ran)
		}
		// The follow-up (RecordExtensions) is db-branch's fixed SQL, kept on the root runner.
		for _, c := range f.client.ran {
			if strings.Contains(c, "pg_extension") {
				t.Errorf("%s: fixed SQL ran as the service user: %q", name, c)
			}
		}
	}
}

func TestLoadとExecはサービスユーザーのRunnerが無ければ実行せずエラーにする(t *testing.T) {
	f := newFixture(t)
	dump := filepath.Join(t.TempDir(), "d.sql")
	_ = os.WriteFile(dump, []byte("SELECT 1;"), 0o600)
	srv := *f.srv
	srv.ClientRun = nil
	for name, run := range map[string]func() error{
		"Load": func() error { return srv.Load(ctx, f.spec, dump) },
		"Exec": func() error { return srv.Exec(ctx, f.spec, "SELECT 1") },
	} {
		f.sys.calls = nil
		if err := run(); err == nil {
			t.Errorf("%s: want error", name)
		}
		if len(f.sys.calls) != 0 {
			t.Errorf("%s: ran without a service user runner: %q", name, f.sys.calls)
		}
	}
}

func TestLoadとExecはサービスユーザーを引けなければそのエラーを返す(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("user db-branch not found")
	f.client.fail = boom
	dump := filepath.Join(t.TempDir(), "d.sql")
	_ = os.WriteFile(dump, []byte("SELECT 1;"), 0o600)
	if err := f.srv.Load(ctx, f.spec, dump); !errors.Is(err, boom) {
		t.Errorf("Load: %v", err)
	}
	if err := f.srv.Exec(ctx, f.spec, "SELECT 1"); !errors.Is(err, boom) {
		t.Errorf("Exec: %v", err)
	}
	var _ domain.DBServer = f.srv
	var _ = postgres.Superuser
}
