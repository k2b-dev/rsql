package sqlite

import (
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
)

// Row writes build SQL identifiers only from the table schema; request keys
// and table names that are not plain identifiers never reach the statement.
func TestRowWritesKeepRequestKeysOutOfSQL(t *testing.T) {
	db, _ := openTestDB(t)
	if err := CreateTableOrView(db, domain.TableCreateRequest{Type: "table", Name: "people", Columns: []domain.ColumnDefinition{{Name: "name", Type: "text"}}}); err != nil {
		t.Fatal(err)
	}
	hostile := `name") VALUES ('x'); DROP TABLE people; --`
	if _, _, err := InsertRows(db, "people", []map[string]any{{"name": "Ada", hostile: "x"}}, ""); err != nil {
		t.Fatal(err)
	}
	// Insert drops unknown keys; update rejects them.
	if _, err := UpdateRowByID(db, "people", int64(1), map[string]any{"name": "Eve", hostile: "x"}, ""); err == nil {
		t.Fatal("update accepted a key that is not an identifier")
	}
	if _, err := UpdateRowByID(db, "people", int64(1), map[string]any{"name": "Grace"}, ""); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{`people"; DROP TABLE people; --`, `people WHERE 1`, `_meta`} {
		if _, _, err := InsertRows(db, table, []map[string]any{{"name": "x"}}, ""); err == nil {
			t.Fatalf("insert into %q accepted", table)
		}
		if _, err := DeleteRowByID(db, table, int64(1), ""); err == nil {
			t.Fatalf("delete from %q accepted", table)
		}
	}
	var name string
	if err := db.QueryRow(`SELECT name FROM people WHERE id = 1`).Scan(&name); err != nil || name != "Grace" {
		t.Fatalf("people after hostile keys: %q %v", name, err)
	}
}
