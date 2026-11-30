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
