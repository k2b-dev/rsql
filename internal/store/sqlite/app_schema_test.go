package sqlite

import (
	"context"
	"strings"
	"testing"
)

// Spike (exp/grids-sqlite-proof): an application that owns its SQL schema can
// use triggers, FTS5 and column changes, while the authorizer still guards
// trigger bodies and internal objects. Bodies compile before commit, so the
// objects they use must exist first.
func TestApplicationOwnedSchema(t *testing.T) {
	_, path := openTestDB(t)
	run := func(statements ...string) error {
		req := TransactionRequest{}
		for _, s := range statements {
			req.Statements = append(req.Statements, TransactionStatement{SQL: s})
		}
		_, _, err := ExecuteTransaction(context.Background(), path, sqlTestConfig(), req)
		return err
	}
	if err := run(
		`CREATE TABLE invoice (id INTEGER PRIMARY KEY, state TEXT NOT NULL DEFAULT 'draft', note TEXT, lines TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(lines))) STRICT`,
		`CREATE TABLE audit (id INTEGER PRIMARY KEY, row_id INTEGER NOT NULL) STRICT`,
		`CREATE TRIGGER invoice_lock BEFORE UPDATE ON invoice WHEN OLD.state = 'final' BEGIN SELECT RAISE(ABORT, 'locked'); END`,
		`CREATE TRIGGER invoice_lines BEFORE INSERT ON invoice WHEN EXISTS (SELECT 1 FROM json_each(NEW.lines) j WHERE json_type(j.value, '$.qty') IS NOT 'integer') BEGIN SELECT RAISE(ABORT, CASE WHEN 1 THEN 'lines' END); END`,
		`CREATE VIRTUAL TABLE invoice_search USING fts5(body, content='', contentless_delete=1)`,
		`CREATE TRIGGER invoice_audit AFTER INSERT ON invoice BEGIN INSERT INTO audit (row_id) VALUES (NEW.id); INSERT INTO invoice_search (rowid, body) VALUES (NEW.id, NEW.note); END`,
	); err != nil {
		t.Fatal(err)
	}
	if err := run(`INSERT INTO invoice (state, note, lines) VALUES ('final', 'Kaffee', '[{"qty":1}]')`); err != nil {
		t.Fatal(err)
	}
	if err := run(`UPDATE invoice SET note = 'x'`); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("lock trigger: %v", err)
	}
	if err := run(`INSERT INTO invoice (lines) VALUES ('[{"qty":"1"}]')`); err == nil || !strings.Contains(err.Error(), "lines") {
		t.Fatalf("list trigger: %v", err)
	}
	out, _, err := ExecuteTransaction(context.Background(), path, sqlTestConfig(), TransactionRequest{Statements: []TransactionStatement{
		{SQL: `SELECT rowid, bm25(invoice_search) AS rank FROM invoice_search WHERE invoice_search MATCH ?`, Params: []any{"kaffee"}, Mode: "query"},
		{SQL: `SELECT count(*) AS n FROM audit`, Mode: "query"},
	}})
	if err != nil || len(*out.Results[0].Data) != 1 || (*out.Results[1].Data)[0]["n"] != int64(1) {
		t.Fatalf("fts/audit: %+v %v", out, err)
	}
	// Column changes on STRICT tables: ADD runs an internal quick_check, DROP
	// passes the column name in the authorizer's database slot.
	if err := run(`DROP TRIGGER invoice_audit`, `ALTER TABLE invoice ADD COLUMN extra INTEGER CHECK (extra >= 0)`, `ALTER TABLE invoice DROP COLUMN note`, `ALTER TABLE invoice RENAME COLUMN extra TO amount`); err != nil {
		t.Fatal(err)
	}
}
