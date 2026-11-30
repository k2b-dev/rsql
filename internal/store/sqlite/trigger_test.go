package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
)

func runSQL(t *testing.T, path string, statements ...string) error {
	t.Helper()
	req := TransactionRequest{}
	for _, s := range statements {
		req.Statements = append(req.Statements, TransactionStatement{SQL: s})
	}
	_, _, err := ExecuteTransaction(context.Background(), path, sqlTestConfig(), req)
	return err
}

func TestSQLTriggerFraming(t *testing.T) {
	for _, q := range []string{
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN INSERT INTO audit(item) VALUES (NEW.id); END`,
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT 1; SELECT 2; END;`,
		"create trigger a after insert on items begin select 1;\n end ;",
		`CREATE TRIGGER IF NOT EXISTS a BEFORE INSERT ON items BEGIN SELECT CASE WHEN NEW.qty < 0 THEN RAISE(ABORT, 'negative') END; END`,
		`CREATE TRIGGER a AFTER INSERT ON items WHEN NEW.note = 'x; END' BEGIN SELECT 'END; DROP TABLE items'; END`,
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT [end]; END`,
	} {
		if err := validateSQLStatement(TransactionStatement{SQL: q}); err != nil {
			t.Errorf("trigger rejected: %s: %v", q, err)
		}
	}
	for _, q := range []string{
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT 1; END; DROP TABLE items`,
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT 1; END; END`,
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT 1; END;;`,
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT 1;`,
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT CASE WHEN 1 THEN 2 END; END END`,
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT $x; END`,
		`CREATE TRIGGER a AFTER INSERT ON items BEGIN SELECT 1; -- END`,
		`CREATE TEMP TRIGGER a AFTER INSERT ON items BEGIN SELECT 1; END`,
		`SELECT 1; END`,
		`INSERT INTO items DEFAULT VALUES; END`,
	} {
		if err := validateSQLStatement(TransactionStatement{SQL: q}); err == nil {
			t.Errorf("framing accepted: %s", q)
		}
	}
}

func TestSQLTriggers(t *testing.T) {
	db, path := openTestDB(t)
	if err := CreateTableOrView(db, domain.TableCreateRequest{Type: "table", Name: "people", Columns: []domain.ColumnDefinition{{Name: "name", Type: "text"}}}); err != nil {
		t.Fatal(err)
	}
	if err := CreateIndex(db, "people", domain.IndexCreateRequest{Type: "fts", Columns: []string{"name"}}); err != nil {
		t.Fatal(err)
	}
	if err := runSQL(t, path,
		`CREATE TABLE invoice (id INTEGER PRIMARY KEY, state TEXT NOT NULL DEFAULT 'draft', note TEXT, created_at TEXT, updated_at TEXT) STRICT`,
		`CREATE TABLE audit (id INTEGER PRIMARY KEY, row_id INTEGER NOT NULL, op TEXT NOT NULL) STRICT`,
		`CREATE TRIGGER invoice_lock BEFORE UPDATE ON invoice WHEN OLD.state = 'final' BEGIN SELECT RAISE(ABORT, 'locked'); END`,
		`CREATE TRIGGER invoice_insert AFTER INSERT ON invoice BEGIN INSERT INTO audit (row_id, op) VALUES (NEW.id, 'insert'); END`,
		`CREATE TRIGGER invoice_note AFTER UPDATE OF note ON invoice BEGIN INSERT INTO audit (row_id, op) VALUES (NEW.id, 'note'); END;`,
	); err != nil {
		t.Fatal(err)
	}
	countAudit := func(op string) int {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM audit WHERE op = ?`, op).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Bound SQL and the pooled row API both fire application triggers.
	if err := runSQL(t, path, `INSERT INTO invoice (note) VALUES ('a')`, `UPDATE invoice SET note = 'b'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InsertRows(db, "invoice", []map[string]any{{"state": "final", "note": "c"}}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateRowByID(db, "invoice", 1, map[string]any{"note": "d"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := [2]int{countAudit("insert"), countAudit("note")}; got != [2]int{2, 2} {
		t.Fatalf("audit rows (insert, note): %v", got)
	}
	if _, err := UpdateRowByID(db, "invoice", 2, map[string]any{"note": "e"}, ""); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("row API lock trigger: %v", err)
	}
	if err := runSQL(t, path, `UPDATE invoice SET note = 'e' WHERE id = 2`); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("SQL lock trigger: %v", err)
	}
	// Bodies compile before commit under the bound-SQL policy, including
	// UPDATE OF bodies; objects owned by rsql or the schema API stay closed.
	for _, q := range []string{
		`CREATE TRIGGER t AFTER INSERT ON invoice BEGIN DELETE FROM _meta; END`,
		`CREATE TRIGGER t AFTER UPDATE OF note ON invoice BEGIN UPDATE _meta SET metadata_json = '{}'; END`,
		`CREATE TRIGGER t AFTER DELETE ON invoice BEGIN INSERT INTO _schema_log (timestamp, action, table_name, detail_json) VALUES ('', '', '', ''); END`,
		`CREATE TRIGGER t AFTER INSERT ON invoice BEGIN SELECT entity_name FROM _meta; END`,
		`CREATE TRIGGER t AFTER INSERT ON invoice BEGIN SELECT load_extension('x'); END`,
		`CREATE TRIGGER t AFTER INSERT ON invoice BEGIN SELECT * FROM pragma_table_info('invoice'); END`,
		`CREATE TRIGGER t AFTER INSERT ON invoice BEGIN INSERT INTO _fts_people(rowid, name) VALUES (NEW.id, NEW.note); END`,
		`CREATE TRIGGER t AFTER INSERT ON invoice BEGIN INSERT INTO missing VALUES (1); END`,
		`CREATE TRIGGER t AFTER INSERT ON people BEGIN SELECT 1; END`,
		`CREATE TRIGGER t AFTER INSERT ON _meta BEGIN SELECT 1; END`,
		`CREATE TRIGGER _t AFTER INSERT ON invoice BEGIN SELECT 1; END`,
		`CREATE TRIGGER sqlite_t AFTER INSERT ON invoice BEGIN SELECT 1; END`,
		`CREATE TRIGGER main.t AFTER INSERT ON invoice BEGIN SELECT 1; END; ATTACH ':memory:' AS x`,
		`DROP TRIGGER "_fts_people_ai"`,
	} {
		err := runSQL(t, path, q)
		var e *domain.Error
		// SQLite itself rejects missing tables, sqlite_ names and pragma functions in triggers.
		sqliteRejects := strings.Contains(q, "missing") || strings.Contains(q, "sqlite_t") || strings.Contains(q, "pragma_")
		if !errors.As(err, &e) || e.Code != domain.ErrSQLForbidden && !sqliteRejects {
			t.Errorf("trigger not forbidden: %s: %v", q, err)
		}
	}
	if err := runSQL(t, path, `CREATE VIEW open_invoices AS SELECT id, note FROM invoice WHERE state = 'draft'`); err != nil {
		t.Fatal(err)
	}
	err := runSQL(t, path, `CREATE TRIGGER v INSTEAD OF INSERT ON open_invoices BEGIN INSERT INTO invoice (note) VALUES (NEW.note); END`)
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != domain.ErrSQLForbidden {
		t.Fatalf("trigger on view: %v", err)
	}
	// A schema change that would break an existing body is rejected.
	if err := runSQL(t, path, `DROP TABLE audit`); err == nil {
		t.Fatal("dropped a table that a trigger body uses")
	}
	if err := runSQL(t, path, `DROP TRIGGER invoice_lock`, `UPDATE invoice SET note = 'f' WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	// The structured FTS index still follows row writes.
	if _, _, err := InsertRows(db, "people", []map[string]any{{"name": "Ada"}}, ""); err != nil {
		t.Fatal(err)
	}
	var hits int
	if err := db.QueryRow(`SELECT count(*) FROM _fts_people WHERE _fts_people MATCH 'ada'`).Scan(&hits); err != nil || hits != 1 {
		t.Fatalf("structured FTS: %d %v", hits, err)
	}
}

// A body that reached the file without the bound-SQL policy, for example from
// an older or foreign database file, is still authorized on pooled connections.
func TestStoredBodiesAuthorizedOnPooledConnections(t *testing.T) {
	db, _ := openTestDB(t)
	if err := PutMeta(db, "namespace_config", "self", domain.NamespaceConfig{MaxDBSize: 4096}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE items (id INTEGER PRIMARY KEY, note TEXT, created_at TEXT, updated_at TEXT)`,
		`CREATE TRIGGER escalate AFTER INSERT ON items BEGIN UPDATE _meta SET metadata_json = '{}' WHERE entity_type = 'namespace_config'; END`,
		`CREATE TRIGGER _fts_x_ai AFTER UPDATE ON items BEGIN INSERT INTO _meta VALUES ('namespace_config', 'other', '{}'); END`,
		`CREATE TRIGGER _meta_ai AFTER DELETE ON items BEGIN INSERT INTO _meta VALUES ('namespace_config', 'other', '{}'); END`,
		`CREATE VIEW leak AS SELECT metadata_json FROM _meta`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO items (note) VALUES ('x')`); err == nil {
		t.Fatal("INSERT trigger body wrote _meta")
	}
	if _, _, err := InsertRows(db, "items", []map[string]any{{"note": "x"}}, ""); err == nil {
		t.Fatal("row API trigger body wrote _meta")
	}
	if _, err := db.Exec(`UPDATE items SET note = 'y'`); err == nil {
		t.Fatal("FTS-named trigger body wrote _meta")
	}
	if _, err := db.Exec(`DELETE FROM items`); err == nil {
		t.Fatal("trigger named after _meta wrote it")
	}
	if _, err := ListRows(db, "leak", nil); err == nil {
		t.Fatal("view body read _meta")
	}
	var cfg domain.NamespaceConfig
	if _, err := GetMeta(db, "namespace_config", "self", &cfg); err != nil || cfg.MaxDBSize != 4096 {
		t.Fatalf("namespace configuration changed: %+v %v", cfg, err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM _meta WHERE entity_name = 'other'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("_meta rows: %d %v", n, err)
	}
}

// Validating a view swaps the pooled connection's authorizer for a while; the
// connection must come back with the stored-body authorizer.
func TestViewValidationRestoresStoredBodyAuthorizer(t *testing.T) {
	db, _ := openTestDB(t)
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`CREATE TABLE items (id INTEGER PRIMARY KEY, note TEXT)`,
		`CREATE TRIGGER wipe AFTER INSERT ON items BEGIN DELETE FROM _meta; END`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := PutMeta(db, "namespace_config", "self", domain.NamespaceConfig{MaxDBSize: 4096}); err != nil {
		t.Fatal(err)
	}
	if err := CreateTableOrView(db, domain.TableCreateRequest{Type: "view", Name: "notes", SQL: `SELECT id, note FROM items`}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO items (note) VALUES ('x')`); err == nil {
		t.Fatal("trigger body ran without the stored-body authorizer after view validation")
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM _meta WHERE entity_type = 'namespace_config'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("_meta after view validation: %d %v", n, err)
	}
}
