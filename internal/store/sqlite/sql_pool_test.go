package sqlite

import (
	"context"
	"testing"
)

// A pooled bound-SQL connection serves the next request only after a request
// that left no state on it: any write, DDL or REINDEX retires it.
func TestSQLPoolRetiresConnectionsThatChangedState(t *testing.T) {
	db, path := openTestDB(t)
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, v TEXT); CREATE INDEX items_v ON items (v)`); err != nil {
		t.Fatal(err)
	}
	pool, err := OpenSQLPool(path, false, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	run := func(sql string) {
		t.Helper()
		if _, _, err := ExecuteTransactionOn(context.Background(), pool, sqlTestConfig(), TransactionRequest{Statements: []TransactionStatement{{SQL: sql, Mode: "query"}}}); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, tc := range []struct {
		sql  string
		kept bool
	}{
		{`SELECT count(*) FROM items`, true},
		{`INSERT INTO items (v) VALUES ('a') RETURNING id`, false},
		{`REINDEX items_v`, false},
		{`CREATE TABLE more (id INTEGER PRIMARY KEY)`, false},
		{`SELECT v FROM items`, true},
	} {
		run(tc.sql)
		if open := pool.Stats().OpenConnections; (open == 1) != tc.kept {
			t.Fatalf("%s: %d open connections after the request, want kept=%v", tc.sql, open, tc.kept)
		}
	}
}
