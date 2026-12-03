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
	"github.com/k2b-dev/rsql/internal/store/sqlite"
)

// importFixture exports a namespace with a structured table, a structured FTS
// index, an application table with a trigger and an application FTS5 table.
func importFixture(t *testing.T, svc *Service) []byte {
	t.Helper()
	cfg := domain.NamespaceConfig{JournalMode: "wal", BusyTimeout: 5000, QueryTimeout: 10000, MaxDBSize: 8 << 20, ForeignKeys: domain.BoolPtr(true)}
	for _, name := range []string{"source", "target"} {
		if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: name, Config: cfg}); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.CreateTableOrView("source", domain.TableCreateRequest{Type: "table", Name: "people", Columns: []domain.ColumnDefinition{{Name: "name", Type: "text"}}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateIndex("source", "people", domain.IndexCreateRequest{Type: "fts", Columns: []string{"name"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Transaction(context.Background(), "source", sqlite.TransactionRequest{Statements: []sqlite.TransactionStatement{
		{SQL: `CREATE TABLE note (id INTEGER PRIMARY KEY, body TEXT, created_at TEXT, updated_at TEXT)`},
		{SQL: `CREATE TABLE audit (note INTEGER)`},
		{SQL: `CREATE VIRTUAL TABLE note_search USING fts5(body, content='', contentless_delete=1)`},
		{SQL: `CREATE TRIGGER note_insert AFTER INSERT ON note BEGIN INSERT INTO audit VALUES (NEW.id); INSERT INTO note_search (rowid, body) VALUES (NEW.id, NEW.body); END`},
		{SQL: `CREATE VIEW note_view AS SELECT id, body FROM note`},
		{SQL: `CREATE VIRTUAL TABLE note_plain USING fts5(body, tokenize='unicode61 remove_diacritics 2')`},
		{SQL: `INSERT INTO note_plain (body) VALUES ('Tee')`},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InsertRows("source", "people", []map[string]any{{"name": "Ada"}}, "", nil); err != nil {
		t.Fatal(err)
	}
	exportPath, err := svc.ExportNamespace("source")
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// tamper applies statements to a copy of the export outside rsql's policy.
func tamper(t *testing.T, content []byte, statements ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tampered.db")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestImportKeepsApplicationSchema(t *testing.T) {
	svc := newTestService(t)
	content := importFixture(t, svc)
	if err := svc.ImportNamespaceDB("target", bytes.NewReader(tamper(t, content, `ANALYZE`))); err != nil {
		t.Fatalf("import: %v", err)
	}
	if _, err := svc.InsertRows("target", "note", []map[string]any{{"body": "Kaffee"}}, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InsertRows("target", "people", []map[string]any{{"name": "Grace"}}, "", nil); err != nil {
		t.Fatal(err)
	}
	out, err := svc.Transaction(context.Background(), "target", sqlite.TransactionRequest{Statements: []sqlite.TransactionStatement{
		{SQL: `SELECT count(*) AS n FROM audit`, Mode: "query"},
		{SQL: `SELECT count(*) AS n FROM note_search WHERE note_search MATCH 'kaffee'`, Mode: "query"},
		{SQL: `SELECT count(*) AS n FROM note_plain WHERE note_plain MATCH 'tee'`, Mode: "query"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if (*out.Results[0].Data)[0]["n"] != int64(1) || (*out.Results[1].Data)[0]["n"] != int64(1) || (*out.Results[2].Data)[0]["n"] != int64(1) {
		t.Fatalf("imported triggers: %+v", out.Results)
	}
	rows, err := svc.ListRows("target", "people", map[string][]string{"search": {"grace"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := rows.(domain.ListResponse[map[string]any]).Data; len(got) != 1 {
		t.Fatalf("structured FTS after import: %+v", got)
	}
}

func TestImportRejectsUntrustedSchema(t *testing.T) {
	svc := newTestService(t)
	content := importFixture(t, svc)
	cfg, err := svc.GetNamespaceConfig("target")
	if err != nil {
		t.Fatal(err)
	}
	cfg.FTSSecureDelete = true
	if _, err := svc.UpdateNamespaceConfig("target", cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InsertRows("target", "people", []map[string]any{{"name": "keep"}}, "", nil); err == nil {
		t.Fatal("target unexpectedly has the source schema")
	}
	if err := svc.CreateTableOrView("target", domain.TableCreateRequest{Type: "table", Name: "kept", Columns: []domain.ColumnDefinition{{Name: "name", Type: "text"}}}); err != nil {
		t.Fatal(err)
	}
	for name, statements := range map[string][]string{
		"trigger writes _meta":            {`CREATE TRIGGER lift AFTER INSERT ON note BEGIN UPDATE _meta SET metadata_json = '{}' WHERE entity_type = 'namespace_config'; END`},
		"trigger reads _meta":             {`CREATE TRIGGER peek AFTER INSERT ON note BEGIN INSERT INTO audit SELECT length(metadata_json) FROM _meta; END`},
		"trigger on _meta":                {`CREATE TRIGGER watch AFTER UPDATE ON _meta BEGIN INSERT INTO audit VALUES (1); END`},
		"trigger on _schema_log":          {`CREATE TRIGGER watch AFTER INSERT ON _schema_log BEGIN INSERT INTO audit VALUES (1); END`},
		"trigger on structured table":     {`CREATE TRIGGER extra AFTER INSERT ON people BEGIN INSERT INTO audit VALUES (1); END`},
		"forged FTS trigger name":         {`CREATE TRIGGER _fts_people_x_ai AFTER INSERT ON note BEGIN INSERT INTO _meta VALUES ('namespace_config', 'x', '{}'); END`},
		"changed FTS trigger":             {`DROP TRIGGER _fts_people_au`, `CREATE TRIGGER _fts_people_au AFTER UPDATE ON people BEGIN DELETE FROM _meta; END`},
		"trigger on view":                 {`CREATE TRIGGER v INSTEAD OF INSERT ON note_view BEGIN DELETE FROM _meta; END`},
		"function in trigger":             {`CREATE TRIGGER f AFTER INSERT ON note BEGIN SELECT sqlite_compileoption_used('x'); END`},
		"trigger disables FTS overwrites": {`CREATE TRIGGER disable_overwrites AFTER INSERT ON note BEGIN INSERT INTO note_plain(note_plain,rank) VALUES('secure-delete',0); END`},
		"view reads _meta":                {`CREATE VIEW leak AS SELECT * FROM _meta`},
		"view on pragma":                  {`CREATE VIEW leak AS SELECT * FROM pragma_database_list`},
		"function in check":               {`CREATE TABLE f (x TEXT CHECK (sqlite_compileoption_used(x) >= 0))`},
		"function in default":             {`CREATE TABLE f (x TEXT DEFAULT (sqlite_compileoption_get(0)))`},
		"foreign key to _meta":            {`CREATE TABLE f (x TEXT REFERENCES _meta(entity_name))`},
		"changed _meta":                   {`DROP TABLE _meta`, `CREATE TABLE _meta (entity_type TEXT NOT NULL, entity_name TEXT NOT NULL, metadata_json TEXT NOT NULL DEFAULT '{}', PRIMARY KEY (entity_type, entity_name))`},
		"_meta references app table":      {`CREATE TABLE owner (id TEXT PRIMARY KEY)`, `DROP TABLE _meta`, `CREATE TABLE _meta (entity_type TEXT NOT NULL REFERENCES owner(id) ON DELETE CASCADE, entity_name TEXT NOT NULL, metadata_json TEXT NOT NULL, PRIMARY KEY (entity_type, entity_name))`},
		"index on _meta":                  {`CREATE INDEX meta_value ON _meta (metadata_json)`},
		"internal table":                  {`CREATE TABLE _evil (x)`},
		"internal view":                   {`CREATE VIEW _evil AS SELECT 1`},
		"internal index":                  {`CREATE INDEX _evil ON note (body)`},
		"forged FTS index":                {`CREATE VIRTUAL TABLE "_fts_meta" USING fts5(metadata_json, content='_meta', content_rowid='id')`},
		"FTS content _meta":               {`CREATE VIRTUAL TABLE meta_search USING fts5(metadata_json, content='_meta')`},
		"other module":                    {`CREATE VIRTUAL TABLE geo USING rtree(id, a, b)`},
		"replaced _meta columns":          {`DROP TABLE _meta`, `CREATE TABLE _meta (x)`},
		"missing FTS trigger":             {`DROP TRIGGER _fts_people_ai`},
		"changed shadow table": {`CREATE VIRTUAL TABLE plain_search USING fts5(body)`, `PRAGMA writable_schema=ON`,
			`UPDATE sqlite_schema SET sql = 'CREATE TABLE ''plain_search_content''(id INTEGER PRIMARY KEY, c0, extra DEFAULT (sqlite_compileoption_get(0)))' WHERE name = 'plain_search_content'`,
			`PRAGMA writable_schema=OFF`},
		"index on shadow table":   {`CREATE VIRTUAL TABLE plain_search USING fts5(body)`, `CREATE INDEX plain_search_c0 ON plain_search_content (c0)`},
		"trigger on shadow table": {`CREATE VIRTUAL TABLE plain_search USING fts5(body)`, `CREATE TRIGGER plain_shadow AFTER INSERT ON plain_search_content BEGIN SELECT 1; END`},
		"abbreviated FTS option":  {`CREATE VIRTUAL TABLE meta_short USING fts5(metadata_json, c='_meta')`},
		"hidden virtual table": {`CREATE VIRTUAL TABLE hidden USING fts5(metadata_json, content='_meta')`, `PRAGMA writable_schema=ON`,
			`UPDATE sqlite_schema SET sql = 'CREATE/**/VIRTUAL TABLE hidden USING fts5(metadata_json, content=''_meta'')' WHERE name = 'hidden'`,
			`PRAGMA writable_schema=OFF`},
		"hidden internal virtual table": {`CREATE VIRTUAL TABLE _hidden USING fts5(metadata_json, content='_meta')`, `PRAGMA writable_schema=ON`,
			`UPDATE sqlite_schema SET sql = 'CREATE  VIRTUAL TABLE "_hidden" USING fts5(metadata_json, content=''_meta'')' WHERE name = '_hidden'`,
			`PRAGMA writable_schema=OFF`},
		"unloadable virtual table": {`PRAGMA writable_schema=ON`,
			`INSERT INTO sqlite_schema VALUES ('table', 'ghost', 'ghost', 0, 'CREATE VIRTUAL TABLE ghost USING fts5(x)')`,
			`PRAGMA writable_schema=OFF`},
	} {
		t.Run(name, func(t *testing.T) {
			err := svc.ImportNamespaceDB("target", bytes.NewReader(tamper(t, content, statements...)))
			var e *domain.Error
			if !errors.As(err, &e) || e.HTTPStatus != 400 {
				t.Fatalf("import accepted or failed unexpectedly: %v", err)
			}
			if _, err := svc.InsertRows("target", "kept", []map[string]any{{"name": "still here"}}, "", nil); err != nil {
				t.Fatalf("namespace not preserved: %v", err)
			}
		})
	}
}

// Quotas and read_only come from the control plane, never from the file.
func TestImportReplacesNamespaceConfiguration(t *testing.T) {
	svc := newTestService(t)
	content := importFixture(t, svc)
	forged := tamper(t, content, `UPDATE _meta SET metadata_json = '{"read_only":false,"max_db_size":0,"journal_mode":"off"}' WHERE entity_type = 'namespace_config'`)
	if _, err := svc.UpdateNamespaceConfig("target", domain.NamespaceConfig{JournalMode: "wal", BusyTimeout: 5000, QueryTimeout: 10000, MaxDBSize: 8 << 20, ReadOnly: true, ForeignKeys: domain.BoolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ImportNamespaceDB("target", bytes.NewReader(forged)); err != nil {
		t.Fatal(err)
	}
	if err := svc.WithNamespaceRead("target", func(db *sql.DB) error {
		var cfg domain.NamespaceConfig
		if _, err := sqlite.GetMeta(db, "namespace_config", "self", &cfg); err != nil {
			return err
		}
		if !cfg.ReadOnly || cfg.MaxDBSize != 8<<20 || cfg.JournalMode != "wal" {
			t.Fatalf("file configuration survived import: %+v", cfg)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InsertRows("target", "note", []map[string]any{{"body": "x"}}, "", nil); err == nil {
		t.Fatal("read-only namespace accepted a write after import")
	}
}
