package sqlite

import (
	"context"
	"database/sql"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/k2b-dev/rsql/internal/domain"
)

// OpenImportedDatabase opens an uploaded namespace file for validation. The
// file is untrusted: defensive mode and trusted_schema=OFF apply before its
// schema is read.
func OpenImportedDatabase(path string) (*sql.DB, error) {
	file := &url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", file.String()+"?_defensive=true&_pragma=trusted_schema(OFF)&_pragma=busy_timeout(1000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// ValidateImportedSchema accepts an uploaded file only when every schema
// object could have been created by rsql or by bound SQL: rsql's internal
// tables with their exact definitions, structured FTS indexes with the exact
// objects rsql generates, and application objects whose views, triggers,
// defaults, checks and indexes compile under the bound-SQL policy. db must
// come from OpenImportedDatabase after EnsureInternalSchema.
func ValidateImportedSchema(ctx context.Context, db *sql.DB, path string) error {
	ftsIndexes, definitions, err := checkImportedObjects(ctx, db)
	if err != nil {
		return err
	}
	if err := replayDefinitions(ctx, definitions); err != nil {
		return err
	}
	pool, conn, policy, err := openSQLConnection(ctx, path, domain.NamespaceConfig{}, false)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer conn.Close()
	policy.importing, policy.importedFTS = true, ftsIndexes
	return validateSQLSchema(ctx, conn, policy)
}

func importRejected(message string) error {
	return domain.NewError(domain.ErrValidationFailed, 400, "invalid imported database: "+message)
}

var internalDefinitions = sync.OnceValues(func() (map[string]string, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := EnsureInternalSchema(db); err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT name, sql FROM sqlite_schema WHERE type = 'table'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			return nil, err
		}
		out[name] = definition
	}
	return out, rows.Err()
})

var ftsContentOption = regexp.MustCompile(`, content='((?:[^']|'')*)', content_rowid='id'\)$`)

type schemaObject struct{ typ, name, table, sql string }

// checkImportedObjects covers what policy compilation cannot: rsql's internal
// tables, its FTS index objects (whose triggers may write internal FTS
// tables), and object kinds bound SQL could never create.
func checkImportedObjects(ctx context.Context, db *sql.DB) (map[string]bool, []string, error) {
	internal, err := internalDefinitions()
	if err != nil {
		return nil, nil, err
	}
	objects, err := schemaObjects(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	managed := make(map[string]bool)
	rows, err := db.QueryContext(ctx, `SELECT entity_name FROM _meta WHERE entity_type = 'table_schema'`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, nil, err
		}
		managed[strings.ToLower(name)] = true
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	reserved := func(name string) bool {
		return strings.HasPrefix(name, "_") || strings.HasPrefix(strings.ToLower(name), "sqlite_")
	}
	// PRAGMA table_list names every virtual table, however its definition is
	// written. Each one is either a structured FTS index exactly as rsql
	// generates it, or an application FTS5 table that passes the SQL policy.
	kinds, err := tableKindsDB(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	ftsIndexes := make(map[string][3]string)
	for _, o := range objects {
		if kinds[o.name] != "virtual" {
			continue
		}
		if o.typ != "table" || fts5Definition.FindStringSubmatch(strings.TrimSpace(o.sql)) == nil {
			return nil, nil, importRejected("only FTS5 virtual tables are supported")
		}
		if m := ftsContentOption.FindStringSubmatch(o.sql); m != nil {
			columns, err := tableColumnNames(ctx, db, o.name)
			if err != nil {
				return nil, nil, err
			}
			content := strings.ReplaceAll(m[1], "''", "'")
			if vtab, triggers := ftsIndexSQL(o.name, content, columns); vtab == o.sql && sqlObject(content) {
				ftsIndexes[o.name] = triggers
				continue
			}
		}
		if reserved(o.name) {
			return nil, nil, importRejected("unknown internal object " + o.name)
		}
		if err := validateFTS5Definition(o.sql); err != nil {
			return nil, nil, err
		}
	}
	var tables, indexes []string
	for _, o := range objects {
		switch {
		case internal[o.name] != "":
			if o.typ != "table" || strings.Join(strings.Fields(o.sql), " ") != strings.Join(strings.Fields(internal[o.name]), " ") {
				return nil, nil, importRejected("changed internal table " + o.name)
			}
		case o.typ == "index" && strings.HasPrefix(o.name, "sqlite_autoindex_"):
		case internal[o.table] != "" || strings.HasPrefix(strings.ToLower(o.table), "sqlite_") && o.typ != "table":
			return nil, nil, importRejected("object on internal table " + o.table)
		case o.typ == "trigger":
			if reserved(o.table) {
				return nil, nil, importRejected("trigger on internal table " + o.table)
			}
			if reserved(o.name) || managed[strings.ToLower(o.table)] {
				if !generatedFTSTrigger(ftsIndexes, o) {
					return nil, nil, importRejected("unknown trigger " + o.name)
				}
			}
		case o.typ == "table" && ftsIndexes[o.name] != [3]string{}:
		case o.typ == "table" && kinds[o.name] == "shadow":
		case o.name == "sqlite_sequence" || o.name == "sqlite_stat1" || o.name == "sqlite_stat4":
		case reserved(o.name):
			return nil, nil, importRejected("unknown internal object " + o.name)
		case o.typ == "table" && kinds[o.name] == "table":
			tables = append(tables, o.sql)
		case o.typ == "index" && o.sql != "":
			indexes = append(indexes, o.sql)
		}
	}
	verified := make(map[string]bool, len(ftsIndexes))
	for name := range ftsIndexes {
		verified[name] = true
	}
	return verified, append(tables, indexes...), nil
}

// replayDefinitions runs application table and index definitions in an empty
// database under the bound-SQL policy. SQLite authorizes functions in CHECK,
// DEFAULT, generated-column and index expressions only while it parses their
// CREATE statement, never when it later compiles a write.
func replayDefinitions(ctx context.Context, definitions []string) error {
	db, err := sql.Open("sqlite", "file::memory:?_defensive=true&_pragma=trusted_schema(OFF)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := EnsureInternalSchema(db); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	policy, err := loadSQLPolicy(ctx, conn)
	if err != nil {
		return err
	}
	if err := setSQLAuthorizer(conn, policy.authorize); err != nil {
		return err
	}
	defer func() { _ = setSQLAuthorizer(conn, nil) }()
	for _, definition := range definitions {
		if _, err := conn.ExecContext(ctx, definition); err != nil {
			if policy.denied {
				return policy.sqlError(err)
			}
			return importRejected("schema definition does not apply: " + err.Error())
		}
	}
	return nil
}

func generatedFTSTrigger(indexes map[string][3]string, o schemaObject) bool {
	for i, suffix := range []string{"_ai", "_ad", "_au"} {
		index, ok := strings.CutSuffix(o.name, suffix)
		if ok && indexes[index][i] == o.sql {
			return true
		}
	}
	return false
}

func schemaObjects(ctx context.Context, db *sql.DB) ([]schemaObject, error) {
	rows, err := db.QueryContext(ctx, `SELECT type, name, tbl_name, coalesce(sql, '') FROM sqlite_schema`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []schemaObject
	for rows.Next() {
		var o schemaObject
		if err := rows.Scan(&o.typ, &o.name, &o.table, &o.sql); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func tableColumnNames(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func tableKindsDB(ctx context.Context, db *sql.DB) (map[string]string, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return tableKinds(ctx, conn)
}
