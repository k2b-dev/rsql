package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
	"github.com/k2b-dev/rsql/internal/store/control"
	"github.com/k2b-dev/rsql/internal/store/sqlite"
)

func assertFTSOverwritesEnabled(t *testing.T, db *sql.DB, names ...string) {
	t.Helper()
	for _, name := range names {
		// Names are fixed fixture identifiers, never request inputs.
		var enabled int
		if err := db.QueryRow(`SELECT v FROM "` + name + `_config" WHERE k='secure-delete'`).Scan(&enabled); err != nil || enabled != 1 {
			t.Fatalf("%s secure-delete=%d: %v", name, enabled, err)
		}
	}
}

func TestFTSOverwritesEnabledOnCreateImportAndExistingOpen(t *testing.T) {
	svc := newTestService(t)
	content := importFixture(t, svc)
	for _, ns := range []string{"source", "target"} {
		if ns == "target" {
			// The import must configure previously disabled tables before
			// publishing them, including structured and contentless indexes.
			content = tamper(t, content,
				`INSERT INTO _fts_people(_fts_people,rank) VALUES('secure-delete',0)`,
				`INSERT INTO note_search(note_search,rank) VALUES('secure-delete',0)`,
				`INSERT INTO note_plain(note_plain,rank) VALUES('secure-delete',0)`)
			if err := svc.ImportNamespaceDB(ns, bytes.NewReader(content)); err != nil {
				t.Fatal(err)
			}
			// Inspect the published file without opening a service writer,
			// otherwise the open-time upgrade could hide an import omission.
			db, err := sqlite.OpenImportedDatabase(control.PathFor(svc.dataDir, ns))
			if err != nil {
				t.Fatal(err)
			}
			assertFTSOverwritesEnabled(t, db, "_fts_people", "note_search", "note_plain")
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if err := svc.WithNamespaceWrite(ns, func(db *sql.DB) error {
			assertFTSOverwritesEnabled(t, db, "_fts_people", "note_search", "note_plain")
			_, err := db.Exec(`INSERT INTO note_plain(note_plain,rank) VALUES('secure-delete',0)`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := svc.ns.CloseHandle(ns); err != nil {
			t.Fatal(err)
		}
		if err := svc.WithNamespaceWrite(ns, func(db *sql.DB) error {
			assertFTSOverwritesEnabled(t, db, "note_plain")
			var before, after int64
			if err := db.QueryRow(`SELECT total_changes()`).Scan(&before); err != nil {
				return err
			}
			if err := sqlite.EnsureFTSSecureDelete(context.Background(), db); err != nil {
				return err
			}
			if err := db.QueryRow(`SELECT total_changes()`).Scan(&after); err != nil {
				return err
			}
			if before != after {
				t.Fatalf("already enabled FTS settings were rewritten: %d -> %d", before, after)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPurgeClassifiesSQLiteFull(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA max_page_count=1`); err != nil {
		t.Fatal(err)
	}
	_, full := db.Exec(`CREATE TABLE no_space(v TEXT)`)
	if !sqlite.IsFullError(full) {
		t.Fatalf("fixture did not produce SQLITE_FULL: %v", full)
	}
	var e *domain.Error
	if err := mapSQLError(full); !errors.As(err, &e) || e.Code != domain.ErrQuotaExceeded || e.HTTPStatus != 507 {
		t.Fatalf("maintenance SQLITE_FULL classification: %v", err)
	}
}
