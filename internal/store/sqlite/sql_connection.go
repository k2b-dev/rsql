package sqlite

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"fmt"
	"net/url"

	"github.com/k2b-dev/rsql/internal/domain"
	driver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	maxSQLExpressionDepth = 100
	maxSQLColumns         = 256
	maxSQLCompoundSelects = 100
	maxSQLLikePattern     = 4096
)

// OpenSQLPool opens the connections that bound SQL uses for one namespace
// file. Raw SQL never runs on a CRUD connection. A pooled SQL connection keeps
// SQLite's parsed schema between requests; each request installs its own
// policy, limits and namespace configuration (acquireSQLConnection) and
// removes its policy when it ends. A connection that ran a write is closed
// after that request, so per-connection values such as last_insert_rowid()
// never reach another request.
func OpenSQLPool(path string, readOnly bool, conns int) (*sql.DB, error) {
	file := &url.URL{Scheme: "file", Path: path}
	dsn := file.String() + "?_defensive=true&_pragma=secure_delete(ON)&_pragma=journal_size_limit(0)&_pragma=trusted_schema(OFF)&_pragma=temp_store(FILE)&_pragma=busy_timeout(1000)"
	if readOnly {
		dsn += "&mode=ro&_pragma=query_only(ON)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(max(1, conns))
	db.SetMaxIdleConns(max(1, conns))
	return db, nil
}

// openSQLConnection opens a one-off pool for callers without a namespace
// handle; closing the returned *sql.DB releases everything.
func openSQLConnection(ctx context.Context, path string, cfg domain.NamespaceConfig, readOnly bool) (*sql.DB, *sql.Conn, *sqlPolicy, error) {
	db, err := OpenSQLPool(path, readOnly, 1)
	if err != nil {
		return nil, nil, nil, err
	}
	conn, policy, _, err := acquireSQLConnection(ctx, db, cfg, readOnly)
	if err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	return db, conn, policy, nil
}

// acquireSQLConnection takes one connection of an SQL pool for a request.
// release(discard) removes the request's policy and returns the connection,
// or drops it when its state is unknown.
func acquireSQLConnection(ctx context.Context, db *sql.DB, cfg domain.NamespaceConfig, readOnly bool) (*sql.Conn, *sqlPolicy, func(discard bool), error) {
	if !readOnly {
		// The pool of a writable namespace has one connection, used under the
		// writer slot; quota and pragmas follow the current configuration.
		if cfg.BusyTimeout <= 0 || cfg.BusyTimeout > 1000 {
			cfg.BusyTimeout = 1000
		}
		if err := ApplyNamespaceConfigContext(ctx, db, cfg); err != nil {
			return nil, nil, nil, err
		}
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	release := func(discard bool) {
		if setSQLAuthorizer(conn, nil) != nil || discard {
			_ = conn.Raw(func(any) error { return sqldriver.ErrBadConn })
		}
		_ = conn.Close()
	}
	fail := func(err error) (*sql.Conn, *sqlPolicy, func(bool), error) {
		release(true)
		return nil, nil, nil, err
	}
	for _, limit := range [][2]int{
		{sqlite3.SQLITE_LIMIT_LENGTH, MaxSQLResultBytes},
		{sqlite3.SQLITE_LIMIT_SQL_LENGTH, MaxSQLBytes},
		{sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, MaxSQLParams},
		{sqlite3.SQLITE_LIMIT_ATTACHED, 0},
		{sqlite3.SQLITE_LIMIT_EXPR_DEPTH, maxSQLExpressionDepth},
		{sqlite3.SQLITE_LIMIT_COLUMN, maxSQLColumns},
		{sqlite3.SQLITE_LIMIT_COMPOUND_SELECT, maxSQLCompoundSelects},
		{sqlite3.SQLITE_LIMIT_LIKE_PATTERN_LENGTH, maxSQLLikePattern},
		{sqlite3.SQLITE_LIMIT_VDBE_OP, 100000},
	} {
		if _, err := driver.Limit(conn, limit[0], limit[1]); err != nil {
			return fail(err)
		}
	}
	policy, err := loadSQLPolicy(ctx, conn, cfg.FTSSecureDelete)
	if err != nil {
		return fail(err)
	}
	policy.readOnly = readOnly
	if err := setSQLAuthorizer(conn, policy.authorize); err != nil {
		return fail(err)
	}
	return conn, policy, release, nil
}

func setSQLAuthorizer(conn *sql.Conn, fn driver.AuthorizerFn) error {
	return conn.Raw(func(c any) error {
		a, ok := c.(driver.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("SQLite authorizer unavailable")
		}
		return a.RegisterAuthorizer(fn)
	})
}

// ColumnInfo prepares without stepping. Cap every result value before SQLite
// allocates output registers or the driver copies them. Total output registers
// are bounded by 4 MiB; scan counts JSON escaping before retaining values.
func boundSQLResult(conn *sql.Conn, query string) error {
	if _, err := driver.Limit(conn, sqlite3.SQLITE_LIMIT_LENGTH, MaxSQLResultBytes); err != nil {
		return err
	}
	var columns []driver.ColumnInfo
	err := conn.Raw(func(c any) error {
		ci, ok := c.(interface {
			ColumnInfo(string) ([]driver.ColumnInfo, error)
		})
		if !ok {
			return fmt.Errorf("SQLite column metadata unavailable")
		}
		var err error
		columns, err = ci.ColumnInfo(query)
		return err
	})
	if err != nil {
		return err
	}
	limit := MaxSQLResultBytes
	if len(columns) > 0 {
		// Keys are bounded by the 64 KiB SQL text / schema budget; scan checks
		// their exact encoded size before retaining a row.
		limit = max(1, MaxSQLResultBytes/len(columns))
	}
	_, err = driver.Limit(conn, sqlite3.SQLITE_LIMIT_LENGTH, limit)
	return err
}
