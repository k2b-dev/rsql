package service

import (
	"context"
	"database/sql"
	"errors"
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
