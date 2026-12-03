package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
)

func TestNamespaceConnectionsOverwriteDeletedContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connections.db")
	for _, kind := range []string{"crud", "sql", "read-only sql", "import"} {
		t.Run(kind, func(t *testing.T) {
			var db *sql.DB
			var err error
			switch kind {
			case "crud":
				db, err = sql.Open(NamespaceDriver, path)
			case "sql":
				db, err = OpenSQLPool(path, false, 3)
			case "read-only sql":
				db, err = OpenSQLPool(path, true, 3)
			case "import":
				db, err = OpenImportedDatabase(path)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(3)
			// Holding each connection forces the pool to open three physical
			// connections. Closing with no idle capacity then tests replacements.
			db.SetMaxIdleConns(0)
			for range 2 {
				var conns []*sql.Conn
				for range 3 {
					conn, err := db.Conn(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					conns = append(conns, conn)
					var enabled int
					if err := conn.QueryRowContext(context.Background(), "PRAGMA secure_delete").Scan(&enabled); err != nil || enabled != 1 {
						t.Fatalf("secure_delete = %d, want ON (1): %v", enabled, err)
					}
				}
				for _, conn := range conns {
					if err := conn.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestSQLCannotDisableDeletedContentOverwrites(t *testing.T) {
	_, path := openTestDB(t)
	err := runSQL(t, path, `PRAGMA secure_delete=OFF`)
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != domain.ErrSQLForbidden {
		t.Fatalf("SQL changed secure_delete: %v", err)
	}
}

// SQLite's B-tree overwrite setting alone leaves deleted terms inside live
// FTS5 segment blobs. Purge must merge them before truncating their old frames.
func TestPurgeOverwritesObsoleteFTS5Segments(t *testing.T) {
	for _, options := range []string{"", ", content='', contentless_delete=1", ", content='notes', content_rowid='id'"} {
		t.Run(options, func(t *testing.T) {
			db, path := openTestDB(t)
			db.SetMaxOpenConns(1)
			const pattern = "rsqluniquedeletedftscontentabcdefghijklm"
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT)`)
			exec(`CREATE VIRTUAL TABLE search USING fts5(body` + options + `)`)
			exec(`INSERT INTO notes VALUES(1, ?)`, pattern)
			// One deleted document among 1,000 survivors must be removed even
			// below contentless FTS5's automatic tombstone merge threshold.
			exec(`WITH RECURSIVE n(id) AS (VALUES(2) UNION ALL SELECT id+1 FROM n WHERE id<1001)
				INSERT INTO notes SELECT id, 'retained' FROM n`)
			exec(`INSERT INTO search(rowid, body) SELECT id, body FROM notes`)
			if err := Purge(context.Background(), db); err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(readPurgeFile(t, path), []byte(pattern)) {
				t.Fatal("fixture did not persist its unique pattern")
			}
			if strings.Contains(options, "content='notes'") {
				exec(`INSERT INTO search(search, rowid, body) VALUES('delete', 1, ?)`, pattern)
			} else {
				exec(`DELETE FROM search WHERE rowid=1`)
			}
			exec(`DELETE FROM notes WHERE id=1`)
			if err := Purge(context.Background(), db); err != nil {
				t.Fatal(err)
			}
			for _, suffix := range []string{"", "-wal"} {
				if bytes.Contains(readPurgeFile(t, path+suffix), []byte(pattern)) {
					t.Errorf("deleted FTS5 pattern remains in database%s", suffix)
				}
			}
			var kept int
			if err := db.QueryRow(`SELECT count(*) FROM search WHERE search MATCH 'retained'`).Scan(&kept); err != nil || kept != 1000 {
				t.Fatalf("live index entry lost: %d %v", kept, err)
			}
		})
	}
}

func TestPurgeRejectsPinnedWALAndCanRetry(t *testing.T) {
	db, path := openTestDB(t)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=1; CREATE TABLE notes(body TEXT); INSERT INTO notes VALUES ('old')`); err != nil {
		t.Fatal(err)
	}
	reader, err := sql.Open(NamespaceDriver, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var body string
	if err := tx.QueryRow(`SELECT body FROM notes`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE notes SET body=NULL`); err != nil {
		t.Fatal(err)
	}
	err = Purge(context.Background(), db)
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != domain.ErrDatabaseBusy || e.HTTPStatus != 503 {
		t.Fatalf("pinned WAL must reject purge: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := Purge(context.Background(), db); err != nil {
		t.Fatalf("purge retry: %v", err)
	}
	if wal := readPurgeFile(t, path+"-wal"); len(wal) != 0 {
		t.Fatalf("WAL not truncated: %d bytes", len(wal))
	}
}

func readPurgeFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && strings.HasSuffix(path, "-wal") {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return content
}
