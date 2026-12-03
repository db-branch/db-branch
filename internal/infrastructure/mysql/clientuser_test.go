package mysql_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The mysql client runs \! and system found in its input: a dump or an
// administrator's SQL must reach a client that is not root.
func TestLoadとExecはサービスユーザーのmysqlクライアントへ流す(t *testing.T) {
	f := newFixture(t)
	dump := filepath.Join(t.TempDir(), "d.sql")
	if err := os.WriteFile(dump, []byte("\\! id\nSELECT 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() error{
		"Load": func() error { return f.srv.Load(ctx, f.spec, dump) },
		"Exec": func() error { return f.srv.Exec(ctx, f.spec, "\\! id") },
	} {
		f.client.ran = nil
		f.sys.calls = nil
		if err := run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(f.client.ran) != 1 || !strings.HasPrefix(f.client.ran[0], "mysql ") || len(f.sys.calls) != 1 {
			t.Errorf("%s: want one mysql call as the service user, got ran=%q calls=%q", name, f.client.ran, f.sys.calls)
		}
	}
}

func TestLoadとExecはサービスユーザーのRunnerが無ければ実行せずエラーにする(t *testing.T) {
	f := newFixture(t)
	dump := filepath.Join(t.TempDir(), "d.sql")
	_ = os.WriteFile(dump, []byte("SELECT 1;"), 0o600)
	srv := *f.srv
	srv.ClientRun = nil
	if err := srv.Load(ctx, f.spec, dump); err == nil {
		t.Error("Load: want error")
	}
	if err := srv.Exec(ctx, f.spec, "SELECT 1"); err == nil {
		t.Error("Exec: want error")
	}
	if len(f.sys.calls) != 0 {
		t.Errorf("ran without a service user runner: %q", f.sys.calls)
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
}
