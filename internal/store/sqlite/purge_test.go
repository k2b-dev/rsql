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
	"time"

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
					var limit int
					if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_size_limit").Scan(&limit); err != nil || limit != 0 {
						t.Fatalf("journal_size_limit = %d, want 0: %v", limit, err)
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

// FTS5's own secure-delete setting removes terms incrementally, before Purge
// drains old journal frames. No whole-index optimize is needed.
func TestPurgeWithIncrementalFTS5Overwrites(t *testing.T) {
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
			if err := ConfigureFTSSecureDelete(context.Background(), db, true); err != nil {
				t.Fatal(err)
			}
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
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=600000; CREATE TABLE notes(body TEXT); INSERT INTO notes VALUES ('old')`); err != nil {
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
	for _, timeout := range []time.Duration{5 * time.Second, 50 * time.Millisecond} {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		started := time.Now()
		err = Purge(ctx, db)
		elapsed := time.Since(started)
		cancel()
		var e *domain.Error
		if !errors.Is(err, context.DeadlineExceeded) && (!errors.As(err, &e) || e.Code != domain.ErrDatabaseBusy) {
			t.Fatalf("pinned WAL must reject purge: %v", err)
		}
		if elapsed > min(timeout, time.Second)+500*time.Millisecond {
			t.Fatalf("checkpoint ignored bounded busy handler: %v (budget %v)", elapsed, timeout)
		}
		var restored int
		if err := db.QueryRow("PRAGMA busy_timeout").Scan(&restored); err != nil || restored != 600000 {
			t.Fatalf("busy_timeout not restored: %d %v", restored, err)
		}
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

func TestPurgeDrainsLegacyPersistJournal(t *testing.T) {
	db, path := openTestDB(t)
	db.SetMaxOpenConns(1)
	const pattern = "rsqllegacyrollbackjournaluniquepatternabcdefghijk"
	if _, err := db.Exec(`PRAGMA journal_mode=PERSIST; PRAGMA journal_size_limit=-1;
		CREATE TABLE notes(body TEXT); INSERT INTO notes VALUES(?)`, pattern); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE notes SET body=NULL; PRAGMA query_only=1`); err != nil {
		t.Fatal(err)
	}
	journal, err := os.ReadFile(path + "-journal")
	if err != nil || !bytes.Contains(journal, []byte(pattern)) {
		t.Fatalf("legacy PERSIST fixture has no deleted pattern: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := Purge(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-journal", "-wal"} {
		content, err := os.ReadFile(path + suffix)
		if errors.Is(err, os.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil || bytes.Contains(content, []byte(pattern)) {
			t.Fatalf("deleted pattern in database%s: %v", suffix, err)
		}
		if suffix != "" && len(content) != 0 {
			t.Fatalf("database%s not empty: %d bytes", suffix, len(content))
		}
	}
	var mode string
	var readOnly int
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "persist" {
		t.Fatalf("journal_mode not restored: %s %v", mode, err)
	}
	if err := db.QueryRow("PRAGMA query_only").Scan(&readOnly); err != nil || readOnly != 1 {
		t.Fatalf("query_only not restored: %d %v", readOnly, err)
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
