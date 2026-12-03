package sqlmerge_test

import (
	"database/sql"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/sqlmerge"
	"github.com/jackc/pgx/v5"
)

// The admin's connections to a database carry the pinned session options,
// whichever address form (socket or TCP) is used, and pgx reads them as
// startup parameters.
func TestPostgresの管理接続は接続時オプションで検索パスを固定する(t *testing.T) {
	for name, acc := range map[string]domain.AdminAccess{
		"socket": {Engine: domain.Postgres, Socket: "/run/db-branch-postgres/x", Port: 40001, User: "postgres"},
		"tcp":    {Engine: domain.Postgres, Host: "127.0.0.1", Port: 40001, User: "postgres"},
	} {
		var dsn string
		m := &sqlmerge.Merger{Open: func(_, d string) (*sql.DB, error) { dsn = d; return nil, nil }}
		if _, err := m.OpenDB(acc, "app"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatalf("%s: dsn %q: %v", name, dsn, err)
		}
		if got := cfg.RuntimeParams["options"]; got != domain.PostgresAdminOptions {
			t.Errorf("%s: options = %q, want %q", name, got, domain.PostgresAdminOptions)
		}
		if cfg.Database != "app" {
			t.Errorf("%s: database = %q", name, cfg.Database)
		}
	}
}
