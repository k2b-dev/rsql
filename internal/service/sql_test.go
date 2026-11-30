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
