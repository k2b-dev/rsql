package rsql

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestGoClientSQLiteLimits(t *testing.T) {
	client := integrationClient(t)
	ctx := context.Background()
	if _, err := client.Admin().Namespaces.Create(ctx, NamespaceDefinition{Name: "sql_limits"}); err != nil {
		t.Fatal(err)
	}
	db, err := client.Database("sql_limits")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Query.Exec(ctx, QueryStatement{SQL: "CREATE TABLE records(value INTEGER)"}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, sql, limit string }{
		{"expression_depth", "SELECT " + strings.Repeat("1+", 100) + "1", "SQLITE_LIMIT_EXPR_DEPTH (100)"},
		{"subqueries", strings.Repeat("SELECT (", 101) + "SELECT 1" + strings.Repeat(")", 101), "SQLITE_LIMIT_EXPR_DEPTH (100)"},
		{"compound_select", strings.Repeat("SELECT 1 UNION ALL ", 100) + "SELECT 1", "SQLITE_LIMIT_COMPOUND_SELECT (100)"},
		{"columns", "SELECT " + strings.Repeat("1,", 256) + "1", "SQLITE_LIMIT_COLUMN (256)"},
		{"like_pattern", "SELECT 'x' LIKE '" + strings.Repeat("x", 4097) + "'", "SQLITE_LIMIT_LIKE_PATTERN_LENGTH (4096)"},
		{"variable_count", "SELECT 1 WHERE 1 IN (" + strings.Repeat("?,", 1000) + "?)", "SQLITE_LIMIT_VARIABLE_NUMBER (1000)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertLimit := func(err error, index int) {
				t.Helper()
				var api *APIError
				if !errors.As(err, &api) || api.Code != "sql_limit_exceeded" || api.Status != 413 || !strings.Contains(api.Message, tt.limit) {
					t.Fatalf("expected %s: %v", tt.limit, err)
				}
				if index >= 0 && (api.StatementIndex == nil || *api.StatementIndex != index) {
					t.Fatalf("expected statement index %d: %+v", index, api)
				}
			}
			_, err := db.Query.Transaction(ctx, []TransactionStatement{
				{SQL: "INSERT INTO records VALUES (1)"},
				{SQL: tt.sql, Mode: "query"},
			})
			assertLimit(err, 1)
			result, err := db.Query.Run(ctx, QueryRequest{SQL: "SELECT count(*) AS n FROM records"})
			if err != nil || result["data"].([]any)[0].(map[string]any)["n"] != float64(0) {
				t.Fatalf("failed transaction was not rolled back: %+v %v", result, err)
			}
			_, err = db.Query.Run(ctx, QueryRequest{SQL: tt.sql})
			assertLimit(err, -1)
			_, err = db.Query.Exec(ctx, QueryStatement{SQL: tt.sql})
			assertLimit(err, 0)
		})
	}
	// Invalid parameter numbers and limit-like identifiers remain invalid requests.
	for _, query := range []string{"SELECT FROM", "SELECT ?0", "SELECT ?1001", `SELECT "too many columns in result set" FROM missing`, `SELECT "Expression tree is too large (maximum depth 100)"()`} {
		_, err := db.Query.Exec(ctx, QueryStatement{SQL: query})
		var api *APIError
		if !errors.As(err, &api) || api.Code != "invalid_request" || api.Status != 400 || api.Message != "statement 0: invalid SQL statement or parameters" {
			t.Fatalf("non-limit error changed for %q: %v", query, err)
		}
	}
}

func TestGoClientSQLTransaction(t *testing.T) {
	client := integrationClient(t)
	ctx := context.Background()
	if _, err := client.Admin().Namespaces.Create(ctx, NamespaceDefinition{Name: "sql_client"}); err != nil {
		t.Fatal(err)
	}
	db, err := client.Database("sql_client")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := db.Query.Exec(ctx, QueryStatement{SQL: `CREATE TABLE records(id INTEGER PRIMARY KEY,value TEXT UNIQUE)`}); err != nil || result.Changes != 0 {
		t.Fatalf("DDL: %+v %v", result, err)
	}
	value := "x'); DROP TABLE records; --"
	result, err := db.Query.Exec(ctx, QueryStatement{SQL: `INSERT INTO records(value) VALUES(?)`, Params: []any{value}})
	if err != nil || result.Changes != 1 || result.LastInsertRowid == nil || *result.LastInsertRowid != 1 {
		t.Fatalf("exec: %+v %v", result, err)
	}
	out, err := db.Query.Transaction(ctx, []TransactionStatement{
		{SQL: `UPDATE records SET value=? WHERE id=?`, Params: []any{"updated", 1}},
		{SQL: `SELECT value FROM records WHERE id=?`, Params: []any{1}, Mode: "query"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 2 || out.Results[0].ExecResult == nil || out.Results[0].Changes != 1 || out.Results[1].Data == nil || (*out.Results[1].Data)[0]["value"] != "updated" {
		t.Fatalf("results: %+v", out.Results)
	}
	// The public result keeps the column order of query mode, also for an empty result.
	if out.Results[1].Columns == nil || strings.Join(*out.Results[1].Columns, ",") != "value" || out.Results[0].Columns != nil {
		t.Fatalf("columns: %+v", out.Results)
	}
	empty, err := db.Query.Transaction(ctx, []TransactionStatement{{SQL: `SELECT value, id FROM records WHERE id < 0`, Mode: "query"}})
	if err != nil || empty.Results[0].Columns == nil || strings.Join(*empty.Results[0].Columns, ",") != "value,id" {
		t.Fatalf("empty columns: %+v %v", empty, err)
	}
	_, err = db.Query.Transaction(ctx, []TransactionStatement{
		{SQL: `INSERT INTO records(value) VALUES(?)`, Params: []any{"rollback"}},
		{SQL: `INSERT INTO records(value) VALUES(?)`, Params: []any{"updated"}},
	})
	var api *APIError
	if !errors.As(err, &api) || api.Code != "conflict" || api.StatementIndex == nil || *api.StatementIndex != 1 {
		t.Fatalf("failure: %#v", err)
	}
	check, err := db.Query.Run(ctx, QueryRequest{SQL: `SELECT COUNT(*) AS count FROM records`})
	if err != nil {
		t.Fatal(err)
	}
	if check["data"].([]any)[0].(map[string]any)["count"] != float64(1) {
		t.Fatalf("rollback: %+v", check)
	}
	if _, err := db.Query.Exec(ctx, QueryStatement{SQL: `DELETE FROM records`}); err != nil {
		t.Fatal(err)
	}
	if err := db.Purge(ctx); err != nil {
		t.Fatalf("finalize deleted content: %v", err)
	}
}
