package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
)

func TestSQLApplicationFTS5(t *testing.T) {
	db, path := openTestDB(t)
	if err := CreateTableOrView(db, domain.TableCreateRequest{Type: "table", Name: "people", Columns: []domain.ColumnDefinition{{Name: "name", Type: "text"}}}); err != nil {
		t.Fatal(err)
	}
	if err := runSQL(t, path,
		`CREATE TABLE note (id INTEGER PRIMARY KEY, body TEXT, created_at TEXT, updated_at TEXT) STRICT`,
		`CREATE VIRTUAL TABLE note_search USING fts5(body, content='', contentless_delete=1, tokenize='unicode61 remove_diacritics 2')`,
		`CREATE TRIGGER note_search_insert AFTER INSERT ON note BEGIN INSERT INTO note_search (rowid, body) VALUES (NEW.id, NEW.body); END`,
		`CREATE TRIGGER note_search_delete AFTER DELETE ON note BEGIN DELETE FROM note_search WHERE rowid = OLD.id; END`,
		`CREATE VIRTUAL TABLE note_copy USING fts5(body, content=note, content_rowid=id)`,
		`CREATE VIRTUAL TABLE people_copy USING fts5(name, content="people")`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS plain USING fts5(title, body)`,
		`INSERT INTO note (body) VALUES ('Kaffee und Kuchen')`,
	); err != nil {
		t.Fatal(err)
	}
	// Row API writes keep the index current through the application trigger.
	if _, _, err := InsertRows(db, "note", []map[string]any{{"body": "Café am Morgen"}}, ""); err != nil {
		t.Fatal(err)
	}
	out, _, err := ExecuteTransaction(context.Background(), path, sqlTestConfig(), TransactionRequest{Statements: []TransactionStatement{
		{SQL: `SELECT rowid, bm25(note_search) AS rank FROM note_search WHERE note_search MATCH ? ORDER BY rank`, Params: []any{"cafe"}, Mode: "query"},
		{SQL: `SELECT highlight(plain, 1, '[', ']') AS h, snippet(plain, 1, '[', ']', '…', 4) AS s FROM plain WHERE plain MATCH ?`, Params: []any{"tee"}, Mode: "query"},
		{SQL: `INSERT INTO plain (title, body) VALUES ('t', 'Tee')`},
		{SQL: `SELECT highlight(plain, 1, '[', ']') AS h FROM plain WHERE plain MATCH ?`, Params: []any{"tee"}, Mode: "query"},
		{SQL: `SELECT count(*) AS n FROM note_search WHERE note_search MATCH 'kuchen'`, Mode: "query"},
		{SQL: `PRAGMA data_version`, Mode: "query"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if hits := *out.Results[0].Data; len(hits) != 1 || hits[0]["rowid"] != int64(2) {
		t.Fatalf("diacritics search: %+v", hits)
	}
	if h := *out.Results[3].Data; len(h) != 1 || h[0]["h"] != "[Tee]" {
		t.Fatalf("highlight: %+v", h)
	}
	if n := (*out.Results[4].Data)[0]["n"]; n != int64(1) {
		t.Fatalf("contentless search: %v", n)
	}
	// Legacy read-only queries can search too.
	if _, err := ExecuteReadOnlyContext(context.Background(), path, sqlTestConfig(), QueryRequest{SQL: `SELECT rowid FROM note_search WHERE note_search MATCH ?`, Params: []any{"kaffee"}}); err != nil {
		t.Fatalf("read-only search: %v", err)
	}
	if err := runSQL(t, path, `DELETE FROM note WHERE id = 1`, `DROP TABLE note_copy`, `DROP TABLE plain`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE VIRTUAL TABLE geo USING rtree(id, a, b)`,
		`CREATE VIRTUAL TABLE vocab USING fts5vocab(note_search, 'row')`,
		`CREATE VIRTUAL TABLE _search USING fts5(body)`,
		`CREATE VIRTUAL TABLE temp.search USING fts5(body)`,
		`CREATE VIRTUAL TABLE people USING fts5(body)`,
		`CREATE VIRTUAL TABLE leak1 USING fts5(metadata_json, content='_meta')`,
		`CREATE VIRTUAL TABLE leak2 USING fts5(metadata_json, content="_meta")`,
		"CREATE VIRTUAL TABLE leak3 USING fts5(metadata_json, content=`_meta`)",
		`CREATE VIRTUAL TABLE leak4 USING fts5(metadata_json, content=[_meta])`,
		`CREATE VIRTUAL TABLE leak5 USING fts5(metadata_json, CONTENT = _meta)`,
		`CREATE VIRTUAL TABLE leak6 USING fts5(detail_json, content='_schema_log')`,
		`CREATE VIRTUAL TABLE leak7 USING fts5(sql, content='sqlite_schema')`,
		`CREATE VIRTUAL TABLE leak8 USING fts5(name, content='_fts_people')`,
		`CREATE VIRTUAL TABLE short1 USING fts5(metadata_json, c='_meta')`,
		`CREATE VIRTUAL TABLE short2 USING fts5(metadata_json, CONT = "_meta")`,
		`CREATE VIRTUAL TABLE short3 USING fts5(metadata_json, contentless_d=1)`,
		`CREATE VIRTUAL TABLE quoted USING fts5(metadata_json, 'content'='_meta')`,
		`INSERT INTO note_search_data VALUES (99, x'00')`,
		`DROP TABLE note_search_data`,
		`SELECT fts5(?)`,
		`PRAGMA table_list`,
	} {
		err := runSQL(t, path, q)
		var e *domain.Error
		if !errors.As(err, &e) || err == nil {
			t.Errorf("FTS5 statement accepted: %s: %v", q, err)
		}
	}
	if err := runSQL(t, path, `INSERT INTO note_search(note_search,rank) VALUES('secure-delete',0)`, `DROP TRIGGER note_search_insert`, `DROP TRIGGER note_search_delete`, `DROP TABLE note_search`); err != nil {
		t.Fatal(err)
	}
}

func TestFTSSettingCannotBeDisabledByStoredTrigger(t *testing.T) {
	db, path := openTestDB(t)
	err := runSQL(t, path,
		`CREATE TABLE note(id INTEGER PRIMARY KEY, body TEXT, created_at TEXT, updated_at TEXT)`,
		`CREATE VIRTUAL TABLE search USING fts5(body)`,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := ConfigureFTSSecureDelete(context.Background(), db, true); err != nil {
		t.Fatal(err)
	}
	cfg := sqlTestConfig()
	cfg.FTSSecureDelete = true
	for _, query := range []string{
		`INSERT INTO search(search,rank) VALUES('secure-delete',0)`,
		`CREATE TRIGGER disable_overwrites AFTER INSERT ON note BEGIN INSERT INTO search(search,rank) VALUES('secure-delete',0); END`,
		`INSERT INTO search(search,rank) VALUES('delete',0) UNION ALL SELECT 'secure-delete',0 LIMIT 1 OFFSET 1`,
		`CREATE TRIGGER disable_overwrites AFTER INSERT ON note BEGIN INSERT INTO search(search,rank) VALUES('delete',0) UNION ALL SELECT 'secure-delete',0 LIMIT 1 OFFSET 1; END`,
	} {
		_, _, err := ExecuteTransaction(context.Background(), path, cfg, TransactionRequest{Statements: []TransactionStatement{{SQL: query}}})
		var e *domain.Error
		if !errors.As(err, &e) || e.Code != domain.ErrSQLForbidden {
			t.Fatalf("FTS overwrite setting can be disabled: %v", err)
		}
	}
}

func TestFTSCommitInvariantRollsBackWrites(t *testing.T) {
	for _, setting := range []string{
		`INSERT INTO second(second,rank) VALUES('secure-delete',0)`,
		`DELETE FROM second_config WHERE k='secure-delete'`,
	} {
		t.Run(setting, func(t *testing.T) {
			db, path := openTestDB(t)
			if err := runSQL(t, path,
				`CREATE TABLE note(id INTEGER PRIMARY KEY, body TEXT, created_at TEXT, updated_at TEXT)`,
				`CREATE VIRTUAL TABLE first USING fts5(body)`,
				`CREATE VIRTUAL TABLE second USING fts5(body)`,
			); err != nil {
				t.Fatal(err)
			}
			if err := ConfigureFTSSecureDelete(context.Background(), db, true); err != nil {
				t.Fatal(err)
			}
			// Bypass the application parser and authorizer deliberately. The
			// commit check must independently detect any unprotected FTS table.
			if _, err := db.Exec(setting); err != nil {
				t.Fatal(err)
			}
			cfg := sqlTestConfig()
			cfg.FTSSecureDelete = true
			_, _, err := ExecuteTransaction(context.Background(), path, cfg, TransactionRequest{Statements: []TransactionStatement{{SQL: `INSERT INTO note(body) VALUES('must roll back')`}}})
			var e *domain.Error
			if !errors.As(err, &e) || e.Code != domain.ErrSQLForbidden {
				t.Fatalf("unprotected FTS committed: %v", err)
			}
			var count int
			if err := db.QueryRow(`SELECT count(*) FROM note`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("transaction was not rolled back: rows=%d, err=%v", count, err)
			}
		})
	}
}

func TestFTSExternalContentDeleteTriggerRemainsAllowed(t *testing.T) {
	db, path := openTestDB(t)
	if err := runSQL(t, path,
		`CREATE TABLE note(id INTEGER PRIMARY KEY, body TEXT, created_at TEXT, updated_at TEXT)`,
		`CREATE VIRTUAL TABLE search USING fts5(body, content='note', content_rowid='id')`,
		`CREATE TRIGGER note_ai AFTER INSERT ON note BEGIN INSERT INTO search(rowid,body) VALUES(NEW.id,NEW.body); END`,
		`CREATE TRIGGER note_ad AFTER DELETE ON note BEGIN INSERT INTO search(search,rowid,body) VALUES('delete',OLD.id,OLD.body); END`,
	); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InsertRows(db, "note", []map[string]any{{"id": 1, "body": "erased"}}, ""); err != nil {
		t.Fatal(err)
	}
	if err := runSQL(t, path, `DELETE FROM note WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	var hits int
	if err := db.QueryRow(`SELECT count(*) FROM search WHERE search MATCH 'erased'`).Scan(&hits); err != nil || hits != 0 {
		t.Fatalf("external-content deletion: %d %v", hits, err)
	}
}

func TestExistingFTSTriggerCannotDisableOverwrites(t *testing.T) {
	for _, command := range []string{
		`INSERT INTO search(search,rank) VALUES('secure-delete',0)`,
		`INSERT INTO search(search,rank) VALUES('delete',0) UNION ALL SELECT 'secure-delete',0 LIMIT 1 OFFSET 1`,
	} {
		db, _ := openTestDB(t)
		if _, err := db.Exec(`CREATE TABLE note(body TEXT); CREATE VIRTUAL TABLE search USING fts5(body);
			CREATE TRIGGER disable_overwrites AFTER INSERT ON note BEGIN ` + command + `; END`); err != nil {
			t.Fatal(err)
		}
		var e *domain.Error
		if err := ConfigureFTSSecureDelete(context.Background(), db, true); !errors.As(err, &e) || e.Code != domain.ErrSQLForbidden {
			t.Fatalf("existing trigger can disable overwrites: %v", err)
		}
	}
}

func TestFTSSchemaAPIDropClearsResidueMarker(t *testing.T) {
	for _, operation := range []string{"table", "index"} {
		t.Run(operation, func(t *testing.T) {
			db, _ := openTestDB(t)
			if err := CreateTableOrView(db, domain.TableCreateRequest{Type: "table", Name: "notes", Columns: []domain.ColumnDefinition{{Name: "body", Type: "text"}}}); err != nil {
				t.Fatal(err)
			}
			name := "_fts_notes"
			if operation == "table" {
				name = "search"
			}
			if err := CreateIndex(db, "notes", domain.IndexCreateRequest{Type: "fts", Name: name, Columns: []string{"body"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO _meta(entity_type,entity_name,metadata_json) VALUES('fts_residue_possible',?,'true')`, name); err != nil {
				t.Fatal(err)
			}
			var err error
			if operation == "table" {
				err = DeleteTableOrView(db, name, nil)
			} else {
				err = DeleteIndex(db, "notes", name, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			var markers int
			if err := db.QueryRow(`SELECT count(*) FROM _meta WHERE entity_type='fts_residue_possible'`).Scan(&markers); err != nil || markers != 0 {
				t.Fatalf("drop left stale markers: %d (%v)", markers, err)
			}
		})
	}
}

// A virtual table that reached the schema with unusual formatting is still
// recognised by PRAGMA table_list and must pass the FTS5 checks; until it is
// removed, schema changes in the namespace are refused.
func TestSQLRecognisesVirtualTablesByKind(t *testing.T) {
	db, path := openTestDB(t)
	if _, err := db.Exec(`PRAGMA writable_schema=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sqlite_schema VALUES ('table', 'hidden', 'hidden', 0, 'CREATE/**/VIRTUAL TABLE hidden USING fts5(metadata_json, content=''_meta'')')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA writable_schema=OFF`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	err := runSQL(t, path, `CREATE TABLE later (id INTEGER PRIMARY KEY)`)
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != domain.ErrSQLForbidden {
		t.Fatalf("schema change beside a hidden virtual table: %v", err)
	}
}
