package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
)

// Operational failures while validating an upload are server errors with
// their cause, not verdicts about the file.
func TestImportValidationKeepsOperationalErrors(t *testing.T) {
	db, path := openTestDB(t)
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, note TEXT)`); err != nil {
		t.Fatal(err)
	}
	imported, err := OpenImportedDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer imported.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = ValidateImportedSchema(ctx, imported, path)
	var e *domain.Error
	if !errors.Is(err, context.Canceled) || errors.As(err, &e) && e.HTTPStatus < 500 {
		t.Fatalf("canceled validation: %v", err)
	}
	if err := ValidateImportedSchema(context.Background(), imported, path); err != nil {
		t.Fatalf("valid file: %v", err)
	}
}

// An FTS5 definition is one statement; anything after it is refused before
// the definition is replayed.
func TestFTS5DefinitionIsOneStatement(t *testing.T) {
	for _, definition := range []string{
		`CREATE VIRTUAL TABLE a USING fts5(x); DROP TABLE items; CREATE VIRTUAL TABLE z USING fts5(y)`,
		`CREATE VIRTUAL TABLE a USING fts5(x);CREATE VIRTUAL TABLE z USING fts5(y)`,
	} {
		if err := validateFTS5Definition(definition); err == nil {
			t.Errorf("accepted: %s", definition)
		}
	}
	for _, definition := range []string{
		`CREATE VIRTUAL TABLE a USING fts5(x, tokenize='unicode61 remove_diacritics 2')`,
		`CREATE VIRTUAL TABLE a USING fts5(x, content='', contentless_delete=1)`,
	} {
		if err := validateFTS5Definition(definition); err != nil {
			t.Errorf("rejected: %s: %v", definition, err)
		}
	}
}
