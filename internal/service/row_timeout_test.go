package service

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
)

// Row API writes run each statement under the namespace query_timeout, so a
// trigger that does not finish cannot hold the namespace writer.
func TestRowWritesStopAtQueryTimeout(t *testing.T) {
	svc := newTestService(t)
	cfg := domain.NamespaceConfig{JournalMode: "wal", BusyTimeout: 5000, QueryTimeout: 200, ForeignKeys: domain.BoolPtr(true)}
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "slow", Config: cfg}); err != nil {
		t.Fatal(err)
	}
	if err := svc.CreateTableOrView("slow", domain.TableCreateRequest{Type: "table", Name: "items", Columns: []domain.ColumnDefinition{{Name: "note", Type: "text"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InsertRows("slow", "items", []map[string]any{{"note": "seed"}}, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.WithNamespaceWrite("slow", func(db *sql.DB) error {
		_, err := db.Exec(`CREATE TABLE spin (n INTEGER);
CREATE TRIGGER spin_forever AFTER INSERT ON items BEGIN
  INSERT INTO spin WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c) SELECT max(n) FROM c;
END;
CREATE TRIGGER spin_update AFTER UPDATE ON items BEGIN
  INSERT INTO spin WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c) SELECT max(n) FROM c;
END;
CREATE TRIGGER spin_delete AFTER DELETE ON items BEGIN
  INSERT INTO spin WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c) SELECT max(n) FROM c;
END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func() error{
		"insert": func() error {
			_, err := svc.InsertRows("slow", "items", []map[string]any{{"note": "x"}}, "", nil)
			return err
		},
		"update": func() error {
			_, err := svc.UpdateRow("slow", "items", int64(1), map[string]any{"note": "y"}, "", nil)
			return err
		},
		"delete": func() error {
			_, err := svc.DeleteRow("slow", "items", int64(1), "", nil)
			return err
		},
	} {
		start := time.Now()
		err := write()
		var e *domain.Error
		if !errors.As(err, &e) || e.Code != domain.ErrSQLTimeout || e.HTTPStatus != 408 {
			t.Fatalf("%s: %v", name, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("%s took %v", name, took)
		}
	}
	// The writer is free again and the data is unchanged.
	row, err := svc.GetRow("slow", "items", int64(1))
	if err != nil || row["note"] != "seed" {
		t.Fatalf("row after timeouts: %v %v", row, err)
	}
}
