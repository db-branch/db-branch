//go:build integration

package integration_test

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/execx"
	"github.com/db-branch/db-branch/internal/infrastructure/mysql"
)

// A branch login on MariaDB must not reach the mysql schema (grant tables,
// stored routines) but must still use its databases and make new ones.
// It starts its own mariadbd from a runtime that is already installed:
//
//	DB_BRANCH_TEST_MARIADB_DIR=/var/lib/db-branch/runtimes/mariadb/11.4.14 make integration
func TestIntegration_MariaDBのブランチのログインはmysqlスキーマに書けずデータは使える(t *testing.T) {
	rt := os.Getenv("DB_BRANCH_TEST_MARIADB_DIR")
	if rt == "" {
		t.Skip("DB_BRANCH_TEST_MARIADB_DIR is not set")
	}
	ctx := context.Background()
	// A short path: a unix socket path is limited to about 100 bytes, and t.TempDir() carries the test name.
	root, err := os.MkdirTemp("", "mg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	srvSpec := domain.Server{
		ID:      "mariagrant",
		Runtime: domain.RuntimeRef{Engine: domain.MariaDB, Version: filepath.Base(rt)},
		DataDir: filepath.Join(root, "data"),
	}
	m := &mysql.Server{
		Run:        execx.Runner{},
		RuntimeDir: func(domain.RuntimeRef) string { return rt },
		StateRoot:  filepath.Join(root, "state"),
		RunRoot:    filepath.Join(root, "run"),
	}
	sock := filepath.Join(root, "run", srvSpec.ID, "mysqld.sock")
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(filepath.Join(rt, "scripts", "mariadb-install-db"), "--no-defaults", "--basedir="+rt,
		"--datadir="+srvSpec.DataDir, "--auth-root-authentication-method=normal", "--skip-test-db").CombinedOutput(); err != nil {
		t.Fatalf("install-db: %v\n%s", err, out)
	}
	args := []string{"--no-defaults", "--basedir=" + rt, "--datadir=" + srvSpec.DataDir, "--socket=" + sock,
		"--skip-networking", "--pid-file=" + filepath.Join(root, "p.pid")}
	if u, err := user.Current(); err == nil && u.Uid == "0" {
		args = append(args, "--user=root")
	}
	d := exec.Command(filepath.Join(rt, "bin", "mariadbd"), args...)
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Process.Kill(); _ = d.Wait() })
	for i := 0; ; i++ {
		err := m.Exec(ctx, srvSpec, "SELECT 1")
		if err == nil {
			break
		}
		if i > 60 {
			t.Fatalf("mariadbd did not come up: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}

	if err := m.Exec(ctx, srvSpec, "CREATE DATABASE existing; CREATE TABLE existing.t(a int); INSERT INTO existing.t VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateUser(ctx, srvSpec, "branch-x", "pw"); err != nil {
		t.Fatal(err)
	}
	// Starting an older branch again must take its global grant back.
	if err := m.Exec(ctx, srvSpec, "GRANT ALL PRIVILEGES ON *.* TO 'branch-x'@'%'"); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateUser(ctx, srvSpec, "branch-x", "pw"); err != nil {
		t.Fatal(err)
	}

	for _, sql := range []string{
		"UPDATE mysql.global_priv SET Priv = Priv WHERE 0",
		"CREATE USER evil@'%' IDENTIFIED BY 'x'",
		"INSERT INTO mysql.proc (db) VALUES ('x')",
		"SELECT user FROM mysql.global_priv",
		"CREATE DATABASE mysql2; DROP DATABASE mysql",
		"SET GLOBAL general_log_file = '/tmp/mariagrant.log'",
	} {
		if err := m.ExecAs(ctx, srvSpec, "branch-x", "pw", sql); err == nil {
			t.Errorf("branch login ran %q", sql)
		}
	}
	for _, sql := range []string{
		"SELECT a FROM existing.t; INSERT INTO existing.t VALUES (2); UPDATE existing.t SET a = 3 WHERE a = 2; DELETE FROM existing.t WHERE a = 3",
		"CREATE DATABASE app2; CREATE TABLE app2.t(a int); INSERT INTO app2.t VALUES (1); SELECT a FROM app2.t",
		"CREATE DATABASE mysqlx; CREATE DATABASE mysql_app; CREATE DATABASE my_app; CREATE DATABASE m",
	} {
		if err := m.ExecAs(ctx, srvSpec, "branch-x", "pw", sql); err != nil {
			t.Errorf("branch login: %q: %v", sql, err)
		}
	}
}
