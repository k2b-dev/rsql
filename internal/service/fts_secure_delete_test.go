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
		cfg, err := svc.GetNamespaceConfig(ns)
		if err != nil {
			t.Fatal(err)
		}
		cfg.FTSSecureDelete = true
		if _, err := svc.UpdateNamespaceConfig(ns, cfg); err != nil {
			t.Fatal(err)
		}
	}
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
			if err := sqlite.ConfigureFTSSecureDelete(context.Background(), db, true); err != nil {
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

func TestFTSNamespaceDefaultOptInAndDisable(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "defaultfts"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExecSQL(context.Background(), "defaultfts", sqlite.TransactionStatement{SQL: `CREATE VIRTUAL TABLE search USING fts5(body)`}); err != nil {
		t.Fatal(err)
	}
	assertSetting := func(want int) {
		t.Helper()
		if err := svc.WithNamespaceWrite("defaultfts", func(db *sql.DB) error {
			var value int
			if err := db.QueryRow(`SELECT coalesce((SELECT v FROM search_config WHERE k='secure-delete'),0)`).Scan(&value); err != nil {
				return err
			}
			if value != want {
				t.Fatalf("FTS setting=%d, want %d", value, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertSetting(0)
	var e *domain.Error
	if err := svc.Purge(context.Background(), "defaultfts"); !errors.As(err, &e) || e.Code != domain.ErrFTSPurgeDisabled || e.HTTPStatus != 409 {
		t.Fatalf("unconfigured FTS purge: %v", err)
	}
	cfg, err := svc.GetNamespaceConfig("defaultfts")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FTSSecureDelete {
		t.Fatal("FTS overwrites enabled by default")
	}
	for _, enabled := range []bool{true, false, true} {
		cfg.FTSSecureDelete = enabled
		if _, err := svc.UpdateNamespaceConfig("defaultfts", cfg); err != nil {
			t.Fatal(err)
		}
		want := 0
		if enabled {
			want = 1
		}
		assertSetting(want)
		if err := svc.ns.CloseHandle("defaultfts"); err != nil {
			t.Fatal(err)
		}
		assertSetting(want)
	}
	if _, err := svc.ExecSQL(context.Background(), "defaultfts", sqlite.TransactionStatement{SQL: `CREATE VIRTUAL TABLE another USING fts5(body)`}); err != nil {
		t.Fatal(err)
	}
	if err := svc.WithNamespaceWrite("defaultfts", func(db *sql.DB) error { assertFTSOverwritesEnabled(t, db, "another"); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := svc.Purge(context.Background(), "defaultfts"); err != nil {
		t.Fatal(err)
	}
}

func TestFTSImportUsesDefaultNamespaceSetting(t *testing.T) {
	svc := newTestService(t)
	content := importFixture(t, svc)
	content = tamper(t, content, `INSERT INTO _fts_people(_fts_people,rank) VALUES('secure-delete',1)`, `INSERT INTO note_search(note_search,rank) VALUES('secure-delete',1)`, `INSERT INTO note_plain(note_plain,rank) VALUES('secure-delete',1)`)
	if err := svc.ImportNamespaceDB("target", bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.OpenImportedDatabase(control.PathFor(svc.dataDir, "target"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"_fts_people", "note_search", "note_plain"} {
		var setting int
		if err := db.QueryRow(`SELECT v FROM "` + name + `_config" WHERE k='secure-delete'`).Scan(&setting); err != nil || setting != 0 {
			t.Fatalf("import retained FTS setting %d: %v", setting, err)
		}
	}
}
