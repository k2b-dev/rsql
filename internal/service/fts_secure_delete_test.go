package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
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
	if _, err := svc.ExecSQL(context.Background(), "defaultfts", sqlite.TransactionStatement{SQL: `INSERT INTO search(body) VALUES('existing index content')`}); err != nil {
		t.Fatal(err)
	}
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
	if err := svc.Purge(context.Background(), "defaultfts"); !errors.As(err, &e) || e.Code != domain.ErrFTSResidue || e.HTTPStatus != 409 {
		t.Fatalf("late opt-in purge: %v", err)
	}
	for _, query := range []string{`DROP TABLE search`, `CREATE VIRTUAL TABLE search USING fts5(body)`} {
		if _, err := svc.ExecSQL(context.Background(), "defaultfts", sqlite.TransactionStatement{SQL: query}); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.Purge(context.Background(), "defaultfts"); err != nil {
		t.Fatal(err)
	}
}

func TestFTSLateOptInResidueSurvivesExportImport(t *testing.T) {
	for _, definition := range []string{`fts5(body)`, `fts5(body, content='', contentless_delete=1)`} {
		t.Run(definition, func(t *testing.T) {
			svc := newTestService(t)
			if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "latefts"}); err != nil {
				t.Fatal(err)
			}
			exec := func(ns, query string, params ...any) {
				t.Helper()
				if _, err := svc.ExecSQL(context.Background(), ns, sqlite.TransactionStatement{SQL: query, Params: params}); err != nil {
					t.Fatal(err)
				}
			}
			const pattern = "rsqlhistoricftsresidueabcdefghijklm"
			for _, name := range []string{"search", "another"} {
				exec("latefts", `CREATE VIRTUAL TABLE `+name+` USING `+definition)
				exec("latefts", `INSERT INTO `+name+`(body) VALUES(?)`, pattern)
				exec("latefts", `DELETE FROM `+name)
			}
			// No live rows remain. Native index segments can still carry the
			// deleted term, including in a compact export; opt-in cannot erase it.
			before, err := svc.ExportNamespace("latefts")
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(before)
			if err != nil || !bytes.Contains(data, []byte(pattern)) {
				t.Fatalf("fixture has no historic FTS term: %v", err)
			}
			cfg, err := svc.GetNamespaceConfig("latefts")
			if err != nil {
				t.Fatal(err)
			}
			cfg.FTSSecureDelete = true
			if _, err := svc.UpdateNamespaceConfig("latefts", cfg); err != nil {
				t.Fatal(err)
			}
			assertResidue := func(ns string) {
				t.Helper()
				var e *domain.Error
				if err := svc.Purge(context.Background(), ns); !errors.As(err, &e) || e.Code != domain.ErrFTSResidue || e.HTTPStatus != 409 {
					t.Fatalf("historic FTS residue accepted in %s: %v", ns, err)
				}
			}
			assertResidue("latefts")
			if err := svc.ns.CloseHandle("latefts"); err != nil {
				t.Fatal(err)
			}
			assertResidue("latefts")
			exported, err := svc.ExportNamespace("latefts")
			if err != nil {
				t.Fatal(err)
			}
			data, err = os.ReadFile(exported)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "importedfts", Config: cfg}); err != nil {
				t.Fatal(err)
			}
			if err := svc.ImportNamespaceDB("importedfts", bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			assertResidue("importedfts")
			exec("latefts", `ALTER TABLE search RENAME TO renamedsearch`)
			assertResidue("latefts")
			exec("latefts", `DROP TABLE another`)
			assertResidue("latefts") // The renamed table alone must still block.
			exec("latefts", `CREATE VIRTUAL TABLE another USING `+definition)
			exec("latefts", `ALTER TABLE renamedsearch RENAME TO search`)
			for i, name := range []string{"another", "search"} {
				exec("latefts", `DROP TABLE `+name)
				exec("latefts", `CREATE VIRTUAL TABLE `+name+` USING `+definition)
				if i == 0 {
					assertResidue("latefts") // The second marked table still blocks.
				}
			}
			if err := svc.Purge(context.Background(), "latefts"); err != nil {
				t.Fatal(err)
			}
			path := control.PathFor(svc.dataDir, "latefts")
			exported, err = svc.ExportNamespace("latefts")
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{path, path + "-wal", path + "-journal", exported} {
				data, err := os.ReadFile(file)
				if errors.Is(err, os.ErrNotExist) && file != path && file != exported {
					continue
				}
				if err != nil || bytes.Contains(data, []byte(pattern)) {
					t.Fatalf("recreated index retained old term in %s: %v", file, err)
				}
			}
			assertResidue("importedfts") // Clearing one namespace cannot clear another.
		})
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

func TestFTSStructuredRecreationClearsResidue(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "structuredfts"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateTableOrView("structuredfts", domain.TableCreateRequest{Type: "table", Name: "notes", Columns: []domain.ColumnDefinition{{Name: "body", Type: "text"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InsertRows("structuredfts", "notes", []map[string]any{{"body": "retained live document"}}, "", nil); err != nil {
		t.Fatal(err)
	}
	create := func() {
		t.Helper()
		if err := svc.CreateIndex("structuredfts", "notes", domain.IndexCreateRequest{Type: "fts", Columns: []string{"body"}}); err != nil {
			t.Fatal(err)
		}
	}
	create()
	cfg, err := svc.GetNamespaceConfig("structuredfts")
	if err != nil {
		t.Fatal(err)
	}
	cfg.FTSSecureDelete = true
	if _, err := svc.UpdateNamespaceConfig("structuredfts", cfg); err != nil {
		t.Fatal(err)
	}
	var e *domain.Error
	if err := svc.Purge(context.Background(), "structuredfts"); !errors.As(err, &e) || e.Code != domain.ErrFTSResidue {
		t.Fatalf("structured FTS residue accepted: %v", err)
	}
	if err := svc.DeleteIndex("structuredfts", "notes", "_fts_notes", nil); err != nil {
		t.Fatal(err)
	}
	create()
	if err := svc.Purge(context.Background(), "structuredfts"); err != nil {
		t.Fatal(err)
	}
}

func TestPurgeRechecksFTSOverwriteSetting(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "protected", Config: domain.NamespaceConfig{FTSSecureDelete: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExecSQL(context.Background(), "protected", sqlite.TransactionStatement{SQL: `CREATE VIRTUAL TABLE search USING fts5(body)`}); err != nil {
		t.Fatal(err)
	}
	// Bypass the tenant SQL guards deliberately, on the already-open writer.
	// Purge must independently verify its prerequisite before claiming success.
	if err := svc.WithNamespaceWrite("protected", func(db *sql.DB) error {
		_, err := db.Exec(`INSERT INTO search(search,rank) VALUES('secure-delete',0)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var e *domain.Error
	if err := svc.Purge(context.Background(), "protected"); !errors.As(err, &e) || e.Code != domain.ErrFTSResidue || e.HTTPStatus != 409 {
		t.Fatalf("purge accepted unprotected FTS: %v", err)
	}
}

func TestFTSOptInMarksPreviouslyConfiguredSegments(t *testing.T) {
	for _, definition := range []string{`fts5(body)`, `fts5(body, content='', contentless_delete=1)`} {
		t.Run(definition, func(t *testing.T) {
			svc := newTestService(t)
			if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "source"}); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"live", "deleted", "empty"} {
				queries := []string{`CREATE VIRTUAL TABLE ` + name + ` USING ` + definition}
				if name != "empty" {
					queries = append(queries, `INSERT INTO `+name+`(body) VALUES('historicftspatternabcdefghijk')`)
				}
				if name == "deleted" {
					queries = append(queries, `DELETE FROM `+name)
				}
				for _, query := range queries {
					if _, err := svc.ExecSQL(context.Background(), "source", sqlite.TransactionStatement{SQL: query}); err != nil {
						t.Fatal(err)
					}
				}
			}
			// These commands are allowed before namespace opt-in. The current
			// table setting says nothing about how its older segments were made.
			for _, name := range []string{"live", "deleted", "empty"} {
				if _, err := svc.ExecSQL(context.Background(), "source", sqlite.TransactionStatement{SQL: `INSERT INTO ` + name + `(` + name + `,rank) VALUES('secure-delete',1)`}); err != nil {
					t.Fatal(err)
				}
			}
			exported, err := svc.ExportNamespace("source")
			if err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(exported)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := svc.GetNamespaceConfig("source")
			if err != nil {
				t.Fatal(err)
			}
			cfg.FTSSecureDelete = true
			if _, err := svc.UpdateNamespaceConfig("source", cfg); err != nil {
				t.Fatal(err)
			}
			assertMarkers := func(db *sql.DB) {
				t.Helper()
				for _, name := range []string{"live", "deleted", "empty"} {
					var marked bool
					if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM _meta WHERE entity_type='fts_residue_possible' AND entity_name=?)`, name).Scan(&marked); err != nil || marked != (name != "empty") {
						t.Fatalf("%s residue marker=%v (%v)", name, marked, err)
					}
				}
			}
			if err := svc.WithNamespaceRead("source", func(db *sql.DB) error { assertMarkers(db); return nil }); err != nil {
				t.Fatal(err)
			}
			var e *domain.Error
			if err := svc.Purge(context.Background(), "source"); !errors.As(err, &e) || e.Code != domain.ErrFTSResidue {
				t.Fatalf("late opt-in accepted manually configured index: %v", err)
			}
			if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "target", Config: cfg}); err != nil {
				t.Fatal(err)
			}
			if err := svc.ImportNamespaceDB("target", bytes.NewReader(content)); err != nil {
				t.Fatal(err)
			}
			if err := svc.WithNamespaceRead("target", func(db *sql.DB) error { assertMarkers(db); return nil }); err != nil {
				t.Fatal(err)
			}
			if err := svc.Purge(context.Background(), "target"); !errors.As(err, &e) || e.Code != domain.ErrFTSResidue {
				t.Fatalf("import accepted manually configured index: %v", err)
			}

			// The destination may opt in after upload validation. The final
			// replacement refresh must record the same status in the staged file.
			staged := filepath.Join(t.TempDir(), "staged.db")
			if err := os.WriteFile(staged, content, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := validateImportDatabase(staged, defaultNamespaceConfig()); err != nil {
				t.Fatal(err)
			}
			if err := svc.ns.CloseHandle("target"); err != nil {
				t.Fatal(err)
			}
			if err := prepareImportReplacement(control.PathFor(svc.dataDir, "target"), staged); err != nil {
				t.Fatal(err)
			}
			db, err := sqlite.OpenImportedDatabase(staged)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			assertMarkers(db)
			assertFTSOverwritesEnabled(t, db, "live", "deleted", "empty")
		})
	}
}

func TestFTSProtectedSegmentsRequireRecreationAfterImport(t *testing.T) {
	svc := newTestService(t)
	cfg := defaultNamespaceConfig()
	cfg.FTSSecureDelete = true
	for _, name := range []string{"source", "target"} {
		if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: name, Config: cfg}); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{`CREATE VIRTUAL TABLE search USING fts5(body)`, `INSERT INTO search(body) VALUES('protected document')`} {
		if _, err := svc.ExecSQL(context.Background(), "source", sqlite.TransactionStatement{SQL: query}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.UpdateNamespaceConfig("source", cfg); err != nil {
		t.Fatal(err)
	}
	exported, err := svc.ExportNamespace("source")
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(exported)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ImportNamespaceDB("target", bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if err := svc.Purge(context.Background(), "source"); err != nil {
		t.Fatalf("configuration update marked protected segments: %v", err)
	}
	var e *domain.Error
	if err := svc.Purge(context.Background(), "target"); !errors.As(err, &e) || e.Code != domain.ErrFTSResidue || e.HTTPStatus != 409 {
		t.Fatalf("imported segments accepted without recreation: %v", err)
	}
	for _, query := range []string{`DROP TABLE search`, `CREATE VIRTUAL TABLE search USING fts5(body)`, `INSERT INTO search(body) VALUES('protected document')`} {
		if _, err := svc.ExecSQL(context.Background(), "target", sqlite.TransactionStatement{SQL: query}); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.Purge(context.Background(), "target"); err != nil {
		t.Fatalf("recreated imported table cannot purge: %v", err)
	}
}

func TestFTSImportDoesNotTrustProtectionMetadata(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "source"}); err != nil {
		t.Fatal(err)
	}
	const pattern = "rsqlimporthistoricftsresidueabcdefghijk"
	for _, query := range []string{
		`CREATE VIRTUAL TABLE search USING fts5(body)`,
		`INSERT INTO search(body) VALUES('` + pattern + `')`,
		`DELETE FROM search`,
	} {
		if _, err := svc.ExecSQL(context.Background(), "source", sqlite.TransactionStatement{SQL: query}); err != nil {
			t.Fatal(err)
		}
	}
	exported, err := svc.ExportNamespace("source")
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(exported)
	if err != nil {
		t.Fatal(err)
	}
	// An uploaded file can claim protection without having protected its past.
	content = tamper(t, content,
		`UPDATE _meta SET metadata_json=json_set(metadata_json,'$.fts_secure_delete',json('true')) WHERE entity_type='namespace_config' AND entity_name='self'`,
		`INSERT INTO search(search,rank) VALUES('secure-delete',1)`,
		`DELETE FROM _meta WHERE entity_type='fts_residue_possible'`)
	if !bytes.Contains(content, []byte(pattern)) {
		t.Fatal("fixture did not retain the historic FTS term")
	}
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "target", Config: domain.NamespaceConfig{FTSSecureDelete: true}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ImportNamespaceDB("target", bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	var e *domain.Error
	if err := svc.Purge(context.Background(), "target"); !errors.As(err, &e) || e.Code != domain.ErrFTSResidue || e.HTTPStatus != 409 {
		t.Fatalf("uploaded protection metadata accepted as history: %v", err)
	}
}
