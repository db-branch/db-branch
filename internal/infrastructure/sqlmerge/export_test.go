package sqlmerge

import (
	"database/sql"

	"github.com/db-branch/db-branch/internal/domain"
)

// OpenDB exposes openDB to the tests in package sqlmerge_test.
func (m *Merger) OpenDB(acc domain.AdminAccess, dbName ...string) (*sql.DB, error) {
	return m.openDB(acc, dbName...)
}
