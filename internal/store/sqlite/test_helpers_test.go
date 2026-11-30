package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// openTestDB opens the database like a namespace pool, with its authorizer.
func openTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := sql.Open(NamespaceDriver, path)
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := EnsureInternalSchema(db); err != nil {
		t.Fatalf("ensure internal schema: %v", err)
	}
	return db, path
}
