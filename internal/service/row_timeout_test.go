package service

import (
	"database/sql"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
)

func TestStatementTimeoutClampsBeforeConverting(t *testing.T) {
	for ms, want := range map[int]time.Duration{
		0:             10 * time.Second,
		-5:            10 * time.Second,
		200:           200 * time.Millisecond,
		30000:         30 * time.Second,
		30001:         30 * time.Second,
		9223372036855: 30 * time.Second, // overflows if converted before clamping
		math.MaxInt:   30 * time.Second,
	} {
		if got := statementTimeout(ms); got != want {
			t.Errorf("statementTimeout(%d) = %v, want %v", ms, got, want)
		}
	}
}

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
	// The triggers spin only for the value "spin", so ordinary writes still work.
	spin := `INSERT INTO spin WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c) SELECT max(n) FROM c;`
	if err := svc.WithNamespaceWrite("slow", func(db *sql.DB) error {
		_, err := db.Exec(`CREATE TABLE spin (n INTEGER);
CREATE TRIGGER spin_insert AFTER INSERT ON items WHEN NEW.note = 'spin' BEGIN ` + spin + ` END;
CREATE TRIGGER spin_update AFTER UPDATE ON items WHEN NEW.note = 'spin' BEGIN ` + spin + ` END;
CREATE TRIGGER spin_delete AFTER DELETE ON items WHEN OLD.note = 'seed' BEGIN ` + spin + ` END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Each CSV insert statement carries at most 300 rows of three columns; the
	// spinning row sits in the third statement, after two that succeeded.
	var csvBody strings.Builder
	csvBody.WriteString("note\n")
	for range 700 {
		csvBody.WriteString("bulk\n")
	}
	csvBody.WriteString("spin\n")
	for name, write := range map[string]func() error{
		"insert": func() error {
			_, err := svc.InsertRows("slow", "items", []map[string]any{{"note": "spin"}}, "", nil)
			return err
		},
		"insert returning": func() error {
			_, err := svc.InsertRows("slow", "items", []map[string]any{{"note": "spin"}}, "return=representation", nil)
			return err
		},
		"update": func() error {
			_, err := svc.UpdateRow("slow", "items", int64(1), map[string]any{"note": "spin"}, "", nil)
			return err
		},
		"delete": func() error {
			_, err := svc.DeleteRow("slow", "items", int64(1), "", nil)
			return err
		},
		"csv import": func() error {
			_, err := svc.ImportNamespaceCSV("slow", "items", strings.NewReader(csvBody.String()), nil)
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
	// Every timed-out write rolled back completely, including the earlier CSV
	// statements, and the writer serves the next writes at once.
	count := func() (items, spins int) {
		if err := svc.WithNamespaceWrite("slow", func(db *sql.DB) error {
			if err := db.QueryRow(`SELECT count(*) FROM items`).Scan(&items); err != nil {
				return err
			}
			return db.QueryRow(`SELECT count(*) FROM spin`).Scan(&spins)
		}); err != nil {
			t.Fatal(err)
		}
		return items, spins
	}
	if items, spins := count(); items != 1 || spins != 0 {
		t.Fatalf("rows after timeouts: %d items, %d spin rows", items, spins)
	}
	row, err := svc.GetRow("slow", "items", int64(1))
	if err != nil || row["note"] != "seed" {
		t.Fatalf("row after timeouts: %v %v", row, err)
	}
	if _, err := svc.InsertRows("slow", "items", []map[string]any{{"note": "after"}}, "return=representation", nil); err != nil {
		t.Fatalf("insert after timeouts: %v", err)
	}
	if _, err := svc.UpdateRow("slow", "items", int64(2), map[string]any{"note": "changed"}, "", nil); err != nil {
		t.Fatalf("update after timeouts: %v", err)
	}
	if _, err := svc.DeleteRow("slow", "items", int64(2), "", nil); err != nil {
		t.Fatalf("delete after timeouts: %v", err)
	}
	if items, spins := count(); items != 1 || spins != 0 {
		t.Fatalf("rows after recovery: %d items, %d spin rows", items, spins)
	}
}
