package sqlite

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
)

func TestSQLiteLimitErrors(t *testing.T) {
	db, path := openTestDB(t)
	if _, err := db.Exec("CREATE VIEW v0 AS SELECT 1 AS value"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 101; i++ {
		if _, err := db.Exec(fmt.Sprintf("CREATE VIEW v%d AS SELECT value FROM v%d", i, i-1)); err != nil {
			t.Fatal(err)
		}
	}
	columns := make([]string, 257)
	for i := range columns {
		columns[i] = fmt.Sprintf("c%d INTEGER", i)
	}
	for _, tt := range []struct {
		name, sql, limit string
	}{
		{"expression_depth", "SELECT " + strings.Repeat("1+", 100) + "1", "SQLITE_LIMIT_EXPR_DEPTH (100)"},
		{"subquery_depth", strings.Repeat("SELECT (", 101) + "SELECT 1" + strings.Repeat(")", 101), "SQLITE_LIMIT_EXPR_DEPTH (100)"},
		{"view_depth", "SELECT * FROM v101", "SQLITE_LIMIT_EXPR_DEPTH (100)"},
		{"compound_select", strings.Repeat("SELECT 1 UNION ALL ", 100) + "SELECT 1", "SQLITE_LIMIT_COMPOUND_SELECT (100)"},
		{"result_columns", "SELECT " + strings.Repeat("1,", 256) + "1", "SQLITE_LIMIT_COLUMN (256)"},
		{"table_columns", "CREATE TABLE wide(" + strings.Join(columns, ",") + ")", "SQLITE_LIMIT_COLUMN (256)"},
		{"order_by", "SELECT 1 ORDER BY " + strings.Repeat("1,", 256) + "1", "SQLITE_LIMIT_COLUMN (256)"},
		{"group_by", "SELECT 1 GROUP BY " + strings.Repeat("1,", 256) + "1", "SQLITE_LIMIT_COLUMN (256)"},
		{"like_pattern", "SELECT 'x' LIKE '" + strings.Repeat("x", 4097) + "'", "SQLITE_LIMIT_LIKE_PATTERN_LENGTH (4096)"},
		{"variable_count", "SELECT 1 WHERE 1 IN (" + strings.Repeat("?,", 1000) + "?)", "SQLITE_LIMIT_VARIABLE_NUMBER (1000)"},
		{"variable_number", "SELECT ?1001", "SQLITE_LIMIT_VARIABLE_NUMBER (1000)"},
		{"variable_zero", "SELECT ?0", "SQLITE_LIMIT_VARIABLE_NUMBER (1000)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Confirm the actual driver diagnostic, rather than fabricating errors.
			db, conn, policy, err := openSQLConnection(context.Background(), path, sqlTestConfig(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			defer conn.Close()
			_, err = conn.ExecContext(context.Background(), tt.sql)
			t.Logf("SQLite: %v", err)
			var limitErr *domain.Error
			if err := policy.sqlError(err); !errors.As(err, &limitErr) || limitErr.Code != domain.ErrSQLLimitExceeded || limitErr.HTTPStatus != 413 || !strings.Contains(limitErr.Message, tt.limit) {
				t.Fatalf("expected %s: %v", tt.limit, err)
			}
		})
	}
}
