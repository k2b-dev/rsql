package sqlite

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
)

func TestQueryReadOnlyExecution(t *testing.T) {
	db, _ := openTestDB(t)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO t(v) VALUES ('a'),('b')`); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	res, err := ExecuteReadOnly(db, QueryRequest{SQL: "SELECT id, v FROM t ORDER BY id", Params: []any{}})
	if err != nil {
		t.Fatalf("execute read-only query: %v", err)
	}
	data := res.(map[string]any)["data"].([]map[string]any)
	if len(data) != 2 {
		t.Fatalf("unexpected query data len: %d", len(data))
	}

	batch, err := ExecuteReadOnly(db, QueryRequest{Statements: []QueryStatement{
		{SQL: "SELECT COUNT(*) AS c FROM t", Params: []any{}},
		{SQL: "SELECT v FROM t WHERE id = ?", Params: []any{1}},
	}})
	if err != nil {
		t.Fatalf("execute batch query: %v", err)
	}
	if len(batch.(map[string]any)["results"].([]map[string]any)) != 2 {
		t.Fatalf("unexpected batch result")
	}

	if _, err := ExecuteReadOnly(db, QueryRequest{SQL: "UPDATE t SET v='x'"}); err == nil {
		t.Fatal("expected write statement rejection")
	}
	if _, err := ExecuteReadOnly(db, QueryRequest{SQL: "SELECT * FROM _meta"}); err == nil {
		t.Fatal("expected internal table rejection")
	}
	if _, err := ExecuteReadOnly(db, QueryRequest{SQL: "SELECT 1; DROP TABLE t"}); err == nil {
		t.Fatal("expected multi-statement rejection")
	}
	if _, err := ExecuteReadOnly(db, QueryRequest{SQL: "SELECT 1 -- comment"}); err == nil {
		t.Fatal("expected comment-based query rejection")
	}
}

// TestQueryColumnsKeepStatementOrder: rows are JSON objects, whose keys carry no
// order, so each result names its columns as the statement returns them, also
// when no row matches.
func TestQueryColumnsKeepStatementOrder(t *testing.T) {
	db, _ := openTestDB(t)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, z TEXT, a TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO t(z, a) VALUES ('z1', 'a1')`); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	want := []string{"z", "id", "a", "count(*)"}
	res, err := ExecuteReadOnly(db, QueryRequest{SQL: "SELECT z, id, a, count(*) FROM t GROUP BY id"})
	if err != nil {
		t.Fatalf("execute read-only query: %v", err)
	}
	if got := res.(map[string]any)["columns"].([]string); !slices.Equal(got, want) {
		t.Fatalf("columns = %v, want %v", got, want)
	}
	empty, err := ExecuteReadOnly(db, QueryRequest{Statements: []QueryStatement{
		{SQL: "SELECT z, id FROM t WHERE id < 0"},
		{SQL: "SELECT a AS first, a AS first FROM t"},
	}})
	if err != nil {
		t.Fatalf("execute batch query: %v", err)
	}
	results := empty.(map[string]any)["results"].([]map[string]any)
	if got := results[0]["columns"].([]string); !slices.Equal(got, []string{"z", "id"}) {
		t.Fatalf("empty result columns = %v", got)
	}
	// Equal names stay two columns here, although a row object keeps one key.
	if got := results[1]["columns"].([]string); !slices.Equal(got, []string{"first", "first"}) {
		t.Fatalf("repeated name columns = %v", got)
	}
}

// TestQueryColumnsCountTowardsResultBudget: column names are part of the
// response, so long names over empty results cannot outgrow the 4 MiB budget,
// neither in a read batch nor in a transaction, which then rolls back.
func TestQueryColumnsCountTowardsResultBudget(t *testing.T) {
	db, path := openTestDB(t)
	long := strings.Repeat("n", 60000)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := db.Exec(`CREATE VIEW v AS SELECT id AS "` + long + `" FROM t`); err != nil {
		t.Fatalf("create view: %v", err)
	}
	statements := make([]QueryStatement, 100)
	for i := range statements {
		statements[i] = QueryStatement{SQL: "SELECT * FROM v"}
	}
	var e *domain.Error
	if _, err := ExecuteReadOnly(db, QueryRequest{Statements: statements}); !errors.As(err, &e) || e.Code != domain.ErrSQLLimitExceeded {
		t.Fatalf("read batch: %v", err)
	}
	tx := []TransactionStatement{{SQL: `INSERT INTO t(v) VALUES ('rolled back')`}}
	for range 99 {
		tx = append(tx, TransactionStatement{SQL: "SELECT * FROM v WHERE 0", Mode: "query"})
	}
	if _, _, err := ExecuteTransaction(context.Background(), path, sqlTestConfig(), TransactionRequest{Statements: tx}); !errors.As(err, &e) || e.Code != domain.ErrSQLLimitExceeded {
		t.Fatalf("transaction: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rollback: %d %v", count, err)
	}
}

// TestReadOnlyInjectionRegression covers bypass attempts that have been
// reported in past code reviews. The intent is to lock the validator's
// rejection behaviour against future refactors.
func TestReadOnlyInjectionRegression(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		// Multi-statement bypass via semicolon, with various spacing.
		{"semicolon_no_space", "SELECT 1;DROP TABLE users"},
		{"semicolon_with_space", "SELECT 1 ; DROP TABLE users"},
		{"semicolon_newline", "SELECT 1\nDROP TABLE users"},

		// Comment-based bypass.
		{"line_comment_after", "SELECT 1 -- DROP"},
		{"line_comment_inline", "SELECT 1 --;DROP TABLE t"},
		{"block_comment_open", "SELECT 1 /* hidden"},
		{"block_comment_full", "SELECT /* DROP */ 1"},

		// Forbidden top-level statements.
		{"insert", "INSERT INTO t VALUES (1)"},
		{"update", "UPDATE t SET v=1"},
		{"delete", "DELETE FROM t"},
		{"create", "CREATE TABLE x(id INT)"},
		{"alter", "ALTER TABLE t ADD COLUMN y INT"},
		{"drop", "DROP TABLE t"},
		{"replace", "REPLACE INTO t VALUES (1)"},
		{"pragma", "PRAGMA writable_schema = ON"},
		{"attach", "ATTACH DATABASE 'evil.db' AS evil"},
		{"detach", "DETACH DATABASE main"},
		{"vacuum", "VACUUM"},
		{"reindex", "REINDEX t"},
		{"truncate", "TRUNCATE t"},

		// Forbidden write keyword nested in a SELECT.
		{"select_with_insert", "SELECT id FROM t WHERE id IN (INSERT INTO u VALUES (1) RETURNING id)"},

		// Empty / whitespace-only.
		{"empty", ""},
		{"whitespace", "   \n\t  "},
	}

	// Each case runs against a real namespace file. The read-only connection
	// and its authorizer must refuse it and leave the data unchanged.
	db, _ := openTestDB(t)
	if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT); CREATE TABLE u (id INTEGER); CREATE TABLE users (id INTEGER); INSERT INTO t(v) VALUES ('a')`); err != nil {
		t.Fatal(err)
	}
	cases = append(cases,
		struct{ name, sql string }{"cte_insert", "WITH x AS (SELECT 1) INSERT INTO t(v) SELECT 'x' FROM x"},
		struct{ name, sql string }{"cte_update", "WITH x AS (SELECT 1) UPDATE t SET v = 'x'"},
		struct{ name, sql string }{"cte_delete", "WITH x AS (SELECT 1) DELETE FROM t"},
		struct{ name, sql string }{"cte_replace", "WITH x AS (SELECT 1) REPLACE INTO t(id, v) VALUES (1, 'x')"},
		struct{ name, sql string }{"internal_meta", "SELECT * FROM _meta"},
		struct{ name, sql string }{"internal_quoted", `SELECT * FROM main."_meta"`},
		struct{ name, sql string }{"internal_fts", "SELECT * FROM _fts_users"},
		struct{ name, sql string }{"pragma_function", "SELECT * FROM pragma_table_info('_meta')"},
		struct{ name, sql string }{"load_extension", "SELECT load_extension('x')"},
		struct{ name, sql string }{"named_parameter", "SELECT :v"},
		struct{ name, sql string }{"explain", "EXPLAIN SELECT 1"},
		struct{ name, sql string }{"values", "VALUES (1)"},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ExecuteReadOnly(db, QueryRequest{SQL: tc.sql})
			var e *domain.Error
			if err == nil || errors.As(err, &e) && e.Code != domain.ErrSQLNotReadOnly && e.Code != domain.ErrInvalidRequest {
				t.Fatalf("read-only route accepted or changed its error: %q: %v", tc.sql, err)
			}
		})
	}
	var rows int
	var value string
	if err := db.QueryRow(`SELECT count(*), min(v) FROM t`).Scan(&rows, &value); err != nil || rows != 1 || value != "a" {
		t.Fatalf("read-only route changed data: %d %q %v", rows, value, err)
	}
	if TableOrViewExists(db, "x") {
		t.Fatal("read-only route created a table")
	}
}

// TestReadOnlyAcceptsValid documents the queries that must continue to work,
// including function names and literals that equal SQL keywords.
func TestReadOnlyAcceptsValid(t *testing.T) {
	db, _ := openTestDB(t)
	if _, err := db.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT, _note TEXT); CREATE TABLE t (v INTEGER); INSERT INTO users(name) VALUES ('Ada')`); err != nil {
		t.Fatal(err)
	}
	cases := []string{
		"SELECT 1",
		"select 1",
		"SELECT 1;",
		"SELECT id, name FROM users",
		"WITH x AS (SELECT 1) SELECT * FROM x",
		"WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < 3) SELECT n FROM c",
		"SELECT COUNT(*) FROM t WHERE v > 10",
		"SELECT replace(name, 'A', 'E') AS name FROM users",
		"SELECT 'insert; update; delete' AS text",
		"SELECT 'a _b' AS text, _note, _rowid_ FROM users",
		"SELECT name AS \"create\" FROM users",
	}
	for _, q := range cases {
		t.Run(q, func(t *testing.T) {
			if _, err := ExecuteReadOnly(db, QueryRequest{SQL: q}); err != nil {
				t.Fatalf("read-only route rejected valid input: %q: %v", q, err)
			}
		})
	}
	res, err := ExecuteReadOnly(db, QueryRequest{SQL: "SELECT replace(name, 'A', 'E') AS name FROM users"})
	if err != nil || res.(map[string]any)["data"].([]map[string]any)[0]["name"] != "Eda" {
		t.Fatalf("replace(): %v %v", res, err)
	}
}
