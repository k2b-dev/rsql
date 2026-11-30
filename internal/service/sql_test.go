package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
	"github.com/k2b-dev/rsql/internal/store/sqlite"
)

func TestQueryWaitUsesNamespaceReaderSlots(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "readers"}); err != nil {
		t.Fatal(err)
	}
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- svc.WithNamespaceRead("readers", func(*sql.DB) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, err := svc.QueryContext(ctx, "readers", sqlite.QueryRequest{SQL: `SELECT 1`})
	close(release)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != domain.ErrSQLTimeout {
		t.Fatalf("isolated SQL reader bypassed the shared read limit: %v", err)
	}
	if _, err := svc.Query("readers", sqlite.QueryRequest{SQL: `SELECT 1`}); err != nil {
		t.Fatalf("reader recovery: %v", err)
	}
}

// The namespace keeps its SQL connection between requests; configuration
// changes and imports still apply to the next request.
func TestReusedSQLConnectionFollowsNamespaceChanges(t *testing.T) {
	svc := newTestService(t)
	cfg := domain.NamespaceConfig{JournalMode: "wal", BusyTimeout: 5000, QueryTimeout: 10000, ForeignKeys: domain.BoolPtr(true)}
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "reuse", Config: cfg}); err != nil {
		t.Fatal(err)
	}
	run := func(statements ...string) (sqlite.TransactionResult, error) {
		req := sqlite.TransactionRequest{}
		for _, s := range statements {
			req.Statements = append(req.Statements, sqlite.TransactionStatement{SQL: s, Mode: "query"})
		}
		return svc.Transaction(context.Background(), "reuse", req)
	}
	if _, err := run(`CREATE TABLE blobs (id INTEGER PRIMARY KEY, data BLOB)`); err != nil {
		t.Fatal(err)
	}
	// A denied statement leaves no state for the next request.
	if _, err := run(`SELECT * FROM _meta`); err == nil {
		t.Fatal("internal table readable")
	}
	if _, err := run(`INSERT INTO blobs (data) VALUES (zeroblob(1000))`); err != nil {
		t.Fatal(err)
	}
	cfg.MaxDBSize = 256 << 10
	if _, err := svc.UpdateNamespaceConfig("reuse", cfg); err != nil {
		t.Fatal(err)
	}
	_, err := run(`INSERT INTO blobs (data) VALUES (zeroblob(1048576))`)
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != domain.ErrQuotaExceeded {
		t.Fatalf("quota after configuration change: %v", err)
	}
	cfg.MaxDBSize, cfg.ReadOnly = 0, true
	if _, err := svc.UpdateNamespaceConfig("reuse", cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := run(`INSERT INTO blobs (data) VALUES (x'00')`); !errors.As(err, &e) || e.Code != domain.ErrReadOnly {
		t.Fatalf("read_only after configuration change: %v", err)
	}
	cfg.ReadOnly = false
	if _, err := svc.UpdateNamespaceConfig("reuse", cfg); err != nil {
		t.Fatal(err)
	}
	// An import replaces the file; the next request sees the new database.
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "other", Config: cfg}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Transaction(context.Background(), "other", sqlite.TransactionRequest{Statements: []sqlite.TransactionStatement{{SQL: `CREATE TABLE replaced (id INTEGER PRIMARY KEY)`}}}); err != nil {
		t.Fatal(err)
	}
	exportPath, err := svc.ExportNamespace("other")
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ImportNamespaceDB("reuse", bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.QueryContext(context.Background(), "reuse", sqlite.QueryRequest{SQL: `SELECT count(*) FROM replaced`}); err != nil {
		t.Fatalf("read-only SQL after import: %v", err)
	}
	if _, err := run(`SELECT count(*) FROM blobs`); err == nil {
		t.Fatal("SQL connection still reads the replaced database")
	}
}

// Values SQLite keeps per connection never cross bound-SQL requests: a later
// request sees neither the previous request's row ID nor its change counts.
func TestSQLRequestsDoNotShareConnectionCounters(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "counters"}); err != nil {
		t.Fatal(err)
	}
	run := func(mode string, statements ...string) sqlite.TransactionResult {
		t.Helper()
		req := sqlite.TransactionRequest{}
		for _, s := range statements {
			req.Statements = append(req.Statements, sqlite.TransactionStatement{SQL: s, Mode: mode})
		}
		out, err := svc.Transaction(context.Background(), "counters", req)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run("exec", `CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`, `INSERT INTO t (v) VALUES ('a'), ('b'), ('c')`)
	counters := `SELECT last_insert_rowid() AS last, changes() AS changes, total_changes() AS total`
	check := func(label string) {
		t.Helper()
		got := (*run("query", counters).Results[0].Data)[0]
		if got["last"] != int64(0) || got["changes"] != int64(0) || got["total"] != int64(0) {
			t.Fatalf("%s: connection counters leaked: %v", label, got)
		}
	}
	check("after a write")
	// A write that targets "the previous request's row" changes nothing.
	out := run("exec", `UPDATE t SET v = 'x' WHERE id = last_insert_rowid()`)
	if out.Results[0].Changes != 0 {
		t.Fatalf("update matched another request's row: %+v", out.Results[0])
	}
	check("after a write that changed nothing")
	run("query", `SELECT count(*) FROM t`)
	check("after a read")
	var v string
	if err := svc.WithNamespaceRead("counters", func(db *sql.DB) error {
		return db.QueryRow(`SELECT v FROM t WHERE id = 3`).Scan(&v)
	}); err != nil || v != "c" {
		t.Fatalf("row 3: %q %v", v, err)
	}
}

// Namespace pools carry the stored-body authorizer: application triggers fire
// on row API writes, and a body outside the bound-SQL policy fails there too.
func TestRowWritesFireAuthorizedTriggers(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "triggers"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Transaction(context.Background(), "triggers", sqlite.TransactionRequest{Statements: []sqlite.TransactionStatement{
		{SQL: `CREATE TABLE items (id INTEGER PRIMARY KEY, note TEXT, created_at TEXT, updated_at TEXT)`},
		{SQL: `CREATE TABLE audit (item INTEGER)`},
		{SQL: `CREATE TRIGGER items_audit AFTER INSERT ON items BEGIN INSERT INTO audit VALUES (NEW.id); END`},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InsertRows("triggers", "items", []map[string]any{{"note": "a"}}, "", nil); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Transaction(context.Background(), "triggers", sqlite.TransactionRequest{Statements: []sqlite.TransactionStatement{
		{SQL: `CREATE TRIGGER items_lock BEFORE DELETE ON items BEGIN SELECT RAISE(ABORT, 'locked'); END`},
		{SQL: `DELETE FROM items`},
	}})
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != domain.ErrConflict || e.HTTPStatus != 409 {
		t.Fatalf("RAISE(ABORT): %v", err)
	}
	if err := svc.WithNamespaceWrite("triggers", func(db *sql.DB) error {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM audit`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("audit rows: %d %v", n, err)
		}
		_, err := db.Exec(`CREATE TRIGGER items_escalate AFTER INSERT ON items BEGIN DELETE FROM _meta; END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InsertRows("triggers", "items", []map[string]any{{"note": "b"}}, "", nil); err == nil {
		t.Fatal("row API ran a trigger body outside the bound-SQL policy")
	}
	if _, err := svc.GetNamespaceConfig("triggers"); err != nil {
		t.Fatalf("namespace configuration: %v", err)
	}
}

// Namespace connections run in defensive mode, and the row API leaves
// virtual tables and their shadow tables to their module.
func TestNamespaceConnectionsProtectVirtualTables(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "vt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Transaction(context.Background(), "vt", sqlite.TransactionRequest{Statements: []sqlite.TransactionStatement{
		{SQL: `CREATE VIRTUAL TABLE notes USING fts5(body)`},
		{SQL: `INSERT INTO notes (body) VALUES ('kept')`},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"notes_data", "notes_idx", "notes_config", "notes"} {
		_, err := svc.BulkDelete("vt", table, map[string][]string{}, "", nil)
		var e *domain.Error
		if !errors.As(err, &e) || e.HTTPStatus != 400 {
			t.Fatalf("bulk delete %s: %v", table, err)
		}
		if _, err := svc.InsertRows("vt", table, []map[string]any{{"body": "x"}}, "", nil); err == nil {
			t.Fatalf("insert into %s accepted", table)
		}
	}
	if err := svc.WithNamespaceWrite("vt", func(db *sql.DB) error {
		_, err := db.Exec(`DELETE FROM notes_data`)
		return err
	}); err == nil {
		t.Fatal("pooled writer modified a shadow table")
	}
	out, err := svc.Transaction(context.Background(), "vt", sqlite.TransactionRequest{Statements: []sqlite.TransactionStatement{
		{SQL: `SELECT count(*) AS n FROM notes WHERE notes MATCH 'kept'`, Mode: "query"},
	}})
	if err != nil || (*out.Results[0].Data)[0]["n"] != int64(1) {
		t.Fatalf("index after refused writes: %+v %v", out, err)
	}
	_, err = svc.CreateNamespace(domain.NamespaceDefinition{Name: "nojournal", Config: domain.NamespaceConfig{JournalMode: "off"}})
	var e *domain.Error
	if !errors.As(err, &e) || e.HTTPStatus != 400 {
		t.Fatalf("journal_mode off: %v", err)
	}
}
