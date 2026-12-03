package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
)

var sourceTableRe = regexp.MustCompile(`(?i)\b(?:from|join)\s+([A-Za-z][A-Za-z0-9_]*)`)
var internalIdentRe = regexp.MustCompile(`^[_A-Za-z][_A-Za-z0-9]*$`)
var formulaAllowedRe = regexp.MustCompile(`^[A-Za-z0-9_+\-*/%(),.<>=!&| \t\r\n]+$`)
var formulaBlockedKeywordRe = regexp.MustCompile(`(?i)\b(SELECT|FROM|WHERE|DROP|ALTER|CREATE|DELETE|UPDATE|INSERT|PRAGMA|ATTACH|DETACH|VACUUM|REINDEX|TRUNCATE|TRIGGER|TABLE|VIEW|INDEX|UNION|WITH)\b`)

// reservedColumnNames are managed by rsql itself: id is the auto-incremented
// primary key, created_at/updated_at are auto-maintained timestamps, and
// _meta is the audit-meta passthrough wire key. None of these may be created,
// renamed, or dropped by user requests.
var reservedColumnNames = map[string]struct{}{
	"id":         {},
	"created_at": {},
	"updated_at": {},
	"_meta":      {},
}

// ViewSource describes the tables referenced by one SQLite view.
type ViewSource struct {
	Name   string
	Tables []string
}

// validateColumnName enforces the column-naming contract on user input:
// it must pass the SQL identifier regex, must not start with `_` (reserved
// for rsql-managed columns and internal tables), and must not be one of the
// hard-reserved names listed in reservedColumnNames.
func validateColumnName(name string) error {
	if err := validateIdentifier(name); err != nil {
		return err
	}
	if _, reserved := reservedColumnNames[name]; reserved {
		return fmt.Errorf("invalid column name %q: reserved by rsql", name)
	}
	if strings.HasPrefix(name, "_") {
		return fmt.Errorf("invalid column name %q: leading underscore is reserved", name)
	}
	return nil
}

// assertColumnMutable rejects attempts to mutate (rename, drop) a column
// whose lifecycle rsql owns. Used at the entry of the update paths so the
// rejection is uniform across rename_columns/drop_columns.
//
// Error messages start with "invalid" so the service layer's mapErr maps
// them to a 400 instead of a generic 500.
func assertColumnMutable(name string) error {
	if err := validateIdentifier(name); err != nil {
		return err
	}
	if _, reserved := reservedColumnNames[name]; reserved {
		return fmt.Errorf("invalid column %q: reserved by rsql, cannot be renamed or dropped", name)
	}
	if strings.HasPrefix(name, "_") {
		return fmt.Errorf("invalid column %q: rsql-internal, cannot be renamed or dropped", name)
	}
	return nil
}

// ListTables lists non-internal tables and views.
func ListTables(db *sql.DB) ([]map[string]any, error) {
	rows, err := db.Query(`SELECT name, type, sql FROM sqlite_master WHERE type IN ('table','view') AND name NOT GLOB '_*' AND name != 'sqlite_sequence' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list sqlite_master: %w", err)
	}

	var entries []struct {
		name    string
		typ     string
		sqlText sql.NullString
	}
	for rows.Next() {
		var entry struct {
			name    string
			typ     string
			sqlText sql.NullString
		}
		if err := rows.Scan(&entry.name, &entry.typ, &entry.sqlText); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan sqlite_master row: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close sqlite_master rows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sqlite_master rows: %w", err)
	}

	out := make([]map[string]any, 0, len(entries))
	for _, source := range entries {
		entry := map[string]any{"name": source.name, "type": source.typ}

		countCols, err := columnCount(db, source.name)
		if err != nil {
			return nil, err
		}
		entry["column_count"] = countCols

		if source.typ == "table" {
			rowCount, err := countRows(db, source.name)
			if err != nil {
				return nil, err
			}
			entry["row_count"] = rowCount
		} else {
			if source.sqlText.Valid {
				entry["sql"] = source.sqlText.String
				entry["source_tables"] = extractSourceTables(source.sqlText.String)
			}
		}
		out = append(out, entry)
	}

	return out, nil
}

// ListViewSources reads only view dependency metadata from sqlite_master.
func ListViewSources(db *sql.DB) ([]ViewSource, error) {
	rows, err := db.Query(`
		SELECT name, sql
		FROM sqlite_master
		WHERE type = 'view' AND name NOT GLOB '_*'
		ORDER BY name
	`)
	if err != nil {
		return nil, fmt.Errorf("list view sources: %w", err)
	}
	defer rows.Close()

	var views []ViewSource
	for rows.Next() {
		var name string
		var sqlText sql.NullString
		if err := rows.Scan(&name, &sqlText); err != nil {
			return nil, fmt.Errorf("scan view source: %w", err)
		}
		if !sqlText.Valid {
			continue
		}
		views = append(views, ViewSource{Name: name, Tables: extractSourceTables(sqlText.String)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate view sources: %w", err)
	}
	return views, nil
}

func columnCount(db *sql.DB, table string) (int, error) {
	if err := validateIdentifier(table); err != nil {
		return 0, err
	}
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_xinfo(%s)", quotedIdentifier(table)))
	if err != nil {
		return 0, fmt.Errorf("table_xinfo: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
	}
	return count, rows.Err()
}

func countRows(db *sql.DB, table string) (int, error) {
	if err := validateIdentifier(table); err != nil {
		return 0, err
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + quotedIdentifier(table)).Scan(&n); err != nil {
		return 0, fmt.Errorf("count rows: %w", err)
	}
	return n, nil
}

// CreateTableOrView creates a table or view.
func CreateTableOrView(db *sql.DB, req domain.TableCreateRequest) error {
	defer InvalidateRuntime(db)
	if err := validateIdentifier(req.Name); err != nil {
		return err
	}
	if strings.HasPrefix(req.Name, "_") {
		return fmt.Errorf("table names with _ prefix are reserved")
	}

	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin create table/view: %w", err)
	}
	defer tx.Rollback()

	schema := TableSchema{Name: req.Name, Type: req.Type, Metadata: req.Metadata}

	switch req.Type {
	case "table":
		colsSQL, colsMeta, err := buildCreateColumns(req.Columns)
		if err != nil {
			return err
		}
		schema.Columns = colsMeta
		createSQL := fmt.Sprintf(`CREATE TABLE %s (%s)`, quotedIdentifier(req.Name), strings.Join(colsSQL, ", "))
		if _, err := tx.Exec(createSQL); err != nil {
			return fmt.Errorf("create table: %w", err)
		}
		if _, err := tx.Exec(`CREATE INDEX ` + quotedIdentifier("idx_"+req.Name+"_created_at") + ` ON ` + quotedIdentifier(req.Name) + `(created_at)`); err != nil {
			return fmt.Errorf("create created_at index: %w", err)
		}
		for _, c := range colsMeta {
			if c.Unique {
				idx := "ux_" + req.Name + "_" + c.Name
				if _, err := tx.Exec(`CREATE UNIQUE INDEX ` + quotedIdentifier(idx) + ` ON ` + quotedIdentifier(req.Name) + `(` + quotedIdentifier(c.Name) + `)`); err != nil {
					return fmt.Errorf("create unique index: %w", err)
				}
			}
			if c.Index {
				idx := "idx_" + req.Name + "_" + c.Name
				if _, err := tx.Exec(`CREATE INDEX ` + quotedIdentifier(idx) + ` ON ` + quotedIdentifier(req.Name) + `(` + quotedIdentifier(c.Name) + `)`); err != nil {
					return fmt.Errorf("create index: %w", err)
				}
			}
		}
	case "view":
		if strings.TrimSpace(req.SQL) == "" {
			return fmt.Errorf("view sql must not be empty")
		}
		if err := validateViewSQL(conn, req.SQL); err != nil {
			return err
		}
		schema.SQL = req.SQL
		schema.SourceTables = extractSourceTables(req.SQL)
		createSQL := fmt.Sprintf(`CREATE VIEW %s AS %s`, quotedIdentifier(req.Name), req.SQL)
		if _, err := tx.Exec(createSQL); err != nil {
			return fmt.Errorf("create view: %w", err)
		}
	default:
		return fmt.Errorf("type must be table or view")
	}

	if err := putMetaTx(tx, "table_schema", req.Name, schema); err != nil {
		return err
	}
	if len(req.Metadata) > 0 {
		if err := putMetaTx(tx, "table_meta", req.Name, json.RawMessage(req.Metadata)); err != nil {
			return err
		}
	}
	if err := appendSchemaLogTx(tx, "create", req.Name, req, req.Meta); err != nil {
		return err
	}

	return commitSchemaChange(tx, nil)
}

func commitSchemaChange(tx *sql.Tx, before map[string]bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), MaxSQLDuration)
	defer cancel()
	var cfg domain.NamespaceConfig
	if _, err := getMetaTx(tx, "namespace_config", "self", &cfg); err != nil {
		return err
	}
	if err := completeFTSSchemaChange(ctx, tx, before, cfg.FTSSecureDelete); err != nil {
		return err
	}
	return tx.Commit()
}

func buildCreateColumns(cols []domain.ColumnDefinition) ([]string, []domain.ColumnDefinition, error) {
	sqlCols := []string{
		`id INTEGER PRIMARY KEY AUTOINCREMENT`,
		`created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))`,
		`updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))`,
	}
	metaCols := []domain.ColumnDefinition{
		{Name: "id", Type: "integer", PrimaryKey: true, ReadOnly: true},
		{Name: "created_at", Type: "datetime", Auto: true},
		{Name: "updated_at", Type: "datetime", Auto: true},
	}

	for _, c := range cols {
		if err := validateColumnName(c.Name); err != nil {
			return nil, nil, err
		}
		storage, err := storageType(c.Type)
		if err != nil {
			return nil, nil, err
		}
		colSQL := quotedIdentifier(c.Name) + " " + storage
		if c.Formula != "" {
			if err := validateGeneratedFormula(c.Formula); err != nil {
				return nil, nil, err
			}
			colSQL = quotedIdentifier(c.Name) + " " + storage + " GENERATED ALWAYS AS (" + c.Formula + ") VIRTUAL"
			c.ReadOnly = true
		}
		if c.NotNull && c.Formula == "" {
			colSQL += " NOT NULL"
		}
		if c.Default != nil && c.Formula == "" {
			colSQL += " DEFAULT " + sqlLiteral(c.Default)
		}
		sqlCols = append(sqlCols, colSQL)
		metaCols = append(metaCols, c)
	}

	return sqlCols, metaCols, nil
}

func storageType(logical string) (string, error) {
	switch strings.ToLower(logical) {
	case "text", "date", "datetime", "json", "select":
		return "TEXT", nil
	case "integer", "boolean":
		return "INTEGER", nil
	case "real":
		return "REAL", nil
	case "blob":
		return "BLOB", nil
	default:
		return "", fmt.Errorf("unsupported column type %q", logical)
	}
}

func sqlLiteral(v any) string {
	switch t := v.(type) {
	case nil:
		return "NULL"
	case bool:
		if t {
			return "1"
		}
		return "0"
	case int, int64, float64, float32:
		return fmt.Sprintf("%v", t)
	case string:
		return "'" + strings.ReplaceAll(t, "'", "''") + "'"
	default:
		b, _ := json.Marshal(t)
		return "'" + strings.ReplaceAll(string(b), "'", "''") + "'"
	}
}

// GetTable returns schema details for a table or view.
func GetTable(db *sql.DB, name string) (map[string]any, error) {
	if err := validateIdentifier(name); err != nil {
		return nil, err
	}

	var typ, sqlText string
	row := db.QueryRow(`SELECT type, COALESCE(sql,'') FROM sqlite_master WHERE name=? AND type IN ('table','view')`, name)
	if err := row.Scan(&typ, &sqlText); err != nil {
		if err == sql.ErrNoRows {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("read object type: %w", err)
	}

	out := map[string]any{"name": name, "type": typ}

	columns, err := tableColumns(db, name)
	if err != nil {
		return nil, err
	}
	out["columns"] = columns

	indexes, err := tableIndexes(db, name)
	if err != nil {
		return nil, err
	}
	out["indexes"] = indexes

	if typ == "view" {
		out["sql"] = sqlText
		out["source_tables"] = extractSourceTables(sqlText)
	}

	var metadata json.RawMessage
	ok, err := GetMeta(db, "table_meta", name, &metadata)
	if err != nil {
		return nil, err
	}
	if ok {
		out["metadata"] = metadata
	}

	return out, nil
}

func tableColumns(db *sql.DB, table string) ([]map[string]any, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_xinfo(%s)", quotedIdentifier(table)))
	if err != nil {
		return nil, fmt.Errorf("table_xinfo: %w", err)
	}
	defer rows.Close()

	var out []map[string]any
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull int
		var dflt sql.NullString
		var pk int
		var hidden int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk, &hidden); err != nil {
			return nil, fmt.Errorf("scan table_xinfo: %w", err)
		}
		entry := map[string]any{
			"name":        name,
			"type":        strings.ToLower(typ),
			"not_null":    notnull == 1,
			"primary_key": pk == 1,
		}
		if dflt.Valid {
			entry["default"] = dflt.String
		}
		if hidden > 0 {
			entry["read_only"] = true
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate table_xinfo: %w", err)
	}
	return out, nil
}

func tableIndexes(db *sql.DB, table string) ([]IndexSchema, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA index_list(%s)", quotedIdentifier(table)))
	if err != nil {
		return nil, fmt.Errorf("index_list: %w", err)
	}

	type indexEntry struct {
		name   string
		unique bool
	}
	var entries []indexEntry
	for rows.Next() {
		var seq int
		var name string
		var unique int
		var origin string
		var partial int
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			return nil, fmt.Errorf("scan index_list: %w", err)
		}
		_ = origin
		_ = partial
		entries = append(entries, indexEntry{name: name, unique: unique == 1})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate index_list: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close index_list: %w", err)
	}

	out := make([]IndexSchema, 0, len(entries))
	for _, entry := range entries {
		cols, err := indexColumns(db, entry.name)
		if err != nil {
			return nil, err
		}
		typ := "index"
		if entry.unique {
			typ = "unique"
		}
		if strings.HasPrefix(entry.name, "_fts_") {
			typ = "fts"
		}
		out = append(out, IndexSchema{Name: entry.name, Type: typ, Columns: cols})
	}

	// Include synthetic FTS entries even if not returned by index_list.
	ftsName := "_fts_" + table
	ftsRows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, ftsName)
	if err == nil {
		defer ftsRows.Close()
		for ftsRows.Next() {
			var name string
			if err := ftsRows.Scan(&name); err == nil {
				out = append(out, IndexSchema{Name: name, Type: "fts", Columns: nil})
			}
		}
	}

	return out, nil
}

func indexColumns(db *sql.DB, idx string) ([]string, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA index_info(%s)", quotedIdentifier(idx)))
	if err != nil {
		return nil, fmt.Errorf("index_info: %w", err)
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var seqno, cid int
		var name string
		if err := rows.Scan(&seqno, &cid, &name); err != nil {
			return nil, fmt.Errorf("scan index_info: %w", err)
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

// UpdateTableOrView applies schema mutations.
func UpdateTableOrView(db *sql.DB, name string, req domain.TableUpdateRequest) error {
	defer InvalidateRuntime(db)
	if err := validateIdentifier(name); err != nil {
		return err
	}

	obj, err := GetTable(db, name)
	if err != nil {
		return err
	}
	typ := obj["type"].(string)

	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin update table/view: %w", err)
	}
	defer tx.Rollback()
	var previousFTS map[string]bool
	if req.Rename != "" {
		names, err := ftsTableNames(context.Background(), tx)
		if err != nil {
			return err
		}
		previousFTS = make(map[string]bool, len(names))
		for _, name := range names {
			previousFTS[strings.ToLower(name)] = true
		}
	}

	if typ == "view" {
		// Views support either an SQL replacement, a rename, or both.
		if strings.TrimSpace(req.SQL) == "" && req.Rename == "" && len(req.Metadata) == 0 {
			return fmt.Errorf("invalid view update: requires sql, rename, or metadata")
		}

		// Load existing schema so renames without an explicit SQL update
		// can carry the existing definition over to the new view name.
		var current TableSchema
		_, _ = getMetaTx(tx, "table_schema", name, &current)

		viewName := name
		if req.Rename != "" {
			if err := validateIdentifier(req.Rename); err != nil {
				return err
			}
			viewName = req.Rename
		}

		// SQLite does not support ALTER TABLE … RENAME TO on views; for a
		// rename or SQL replacement we drop the old view and recreate it
		// under the (possibly new) name with the (possibly new) SQL.
		newSQL := strings.TrimSpace(req.SQL)
		if newSQL == "" {
			newSQL = current.SQL
		}
		if req.Rename != "" || strings.TrimSpace(req.SQL) != "" {
			if newSQL == "" {
				return fmt.Errorf("invalid view update: rename without an existing or new sql is not possible")
			}
			if err := validateViewSQL(conn, newSQL); err != nil {
				return err
			}
			if _, err := tx.Exec(`DROP VIEW ` + quotedIdentifier(name)); err != nil {
				return fmt.Errorf("drop old view: %w", err)
			}
			if _, err := tx.Exec(`CREATE VIEW ` + quotedIdentifier(viewName) + ` AS ` + newSQL); err != nil {
				return fmt.Errorf("create updated view: %w", err)
			}
		}

		// Schema metadata: write under the new name, drop any stale entry
		// under the old name when a rename happened.
		schema := TableSchema{Name: viewName, Type: "view", SQL: newSQL, SourceTables: extractSourceTables(newSQL), Metadata: req.Metadata}
		if len(schema.Metadata) == 0 {
			schema.Metadata = current.Metadata
		}
		if err := putMetaTx(tx, "table_schema", viewName, schema); err != nil {
			return err
		}
		if viewName != name {
			if err := deleteMetaTx(tx, "table_schema", name); err != nil {
				return err
			}
			if err := deleteMetaTx(tx, "table_meta", name); err != nil {
				return err
			}
		}
		if len(req.Metadata) > 0 {
			if err := putMetaTx(tx, "table_meta", viewName, json.RawMessage(req.Metadata)); err != nil {
				return err
			}
		}
		if err := appendSchemaLogTx(tx, "update_view", viewName, req, req.Meta); err != nil {
			return err
		}
		return commitSchemaChange(tx, previousFTS)
	}

	// Load the persisted schema once; we keep it in sync with every column
	// mutation below so validation reads stay accurate after rename / add /
	// drop operations.
	var stored TableSchema
	hadSchema, _ := getMetaTx(tx, "table_schema", name, &stored)

	newName := name
	if req.Rename != "" {
		if err := validateIdentifier(req.Rename); err != nil {
			return err
		}
		if _, err := tx.Exec(`ALTER TABLE ` + quotedIdentifier(name) + ` RENAME TO ` + quotedIdentifier(req.Rename)); err != nil {
			return fmt.Errorf("rename table: %w", err)
		}
		newName = req.Rename
	}

	for oldCol, newCol := range req.RenameColumns {
		if err := assertColumnMutable(oldCol); err != nil {
			return err
		}
		if err := validateColumnName(newCol); err != nil {
			return err
		}
		if _, err := tx.Exec(`ALTER TABLE ` + quotedIdentifier(newName) + ` RENAME COLUMN ` + quotedIdentifier(oldCol) + ` TO ` + quotedIdentifier(newCol)); err != nil {
			return fmt.Errorf("rename column: %w", err)
		}
		if hadSchema {
			for i := range stored.Columns {
				if stored.Columns[i].Name == oldCol {
					stored.Columns[i].Name = newCol
					break
				}
			}
		}
	}

	for _, col := range req.AddColumns {
		if err := validateColumnName(col.Name); err != nil {
			return err
		}
		storage, err := storageType(col.Type)
		if err != nil {
			return err
		}
		stmt := `ALTER TABLE ` + quotedIdentifier(newName) + ` ADD COLUMN ` + quotedIdentifier(col.Name) + ` ` + storage
		if col.Formula != "" {
			if err := validateGeneratedFormula(col.Formula); err != nil {
				return err
			}
			stmt = `ALTER TABLE ` + quotedIdentifier(newName) + ` ADD COLUMN ` + quotedIdentifier(col.Name) + ` ` + storage + ` GENERATED ALWAYS AS (` + col.Formula + `) VIRTUAL`
		} else {
			if col.NotNull {
				stmt += ` NOT NULL`
			}
			if col.Default != nil {
				stmt += ` DEFAULT ` + sqlLiteral(col.Default)
			}
		}
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("add column: %w", err)
		}
		if hadSchema {
			stored.Columns = append(stored.Columns, col)
		}
	}

	for _, col := range req.DropColumns {
		if err := assertColumnMutable(col); err != nil {
			return err
		}
		if _, err := tx.Exec(`ALTER TABLE ` + quotedIdentifier(newName) + ` DROP COLUMN ` + quotedIdentifier(col)); err != nil {
			return fmt.Errorf("drop column: %w", err)
		}
		if hadSchema {
			for i := range stored.Columns {
				if stored.Columns[i].Name == col {
					stored.Columns = append(stored.Columns[:i], stored.Columns[i+1:]...)
					break
				}
			}
		}
	}

	if len(req.Metadata) > 0 {
		if err := putMetaTx(tx, "table_meta", newName, json.RawMessage(req.Metadata)); err != nil {
			return err
		}
	}

	// Re-persist the updated table_schema if we held one, mirroring any
	// rename and column mutations applied above.
	if hadSchema {
		stored.Name = newName
		if err := putMetaTx(tx, "table_schema", newName, stored); err != nil {
			return err
		}
		if newName != name {
			if err := deleteMetaTx(tx, "table_schema", name); err != nil {
				return err
			}
		}
	}

	if err := appendSchemaLogTx(tx, "update_table", newName, req, req.Meta); err != nil {
		return err
	}

	return commitSchemaChange(tx, previousFTS)
}

// DeleteTableOrView drops an object and its metadata.
func DeleteTableOrView(db *sql.DB, name string, meta json.RawMessage) error {
	defer InvalidateRuntime(db)
	if err := validateIdentifier(name); err != nil {
		return err
	}
	obj, err := GetTable(db, name)
	if err != nil {
		return err
	}
	typ := obj["type"].(string)

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin delete table/view: %w", err)
	}
	defer tx.Rollback()

	stmt := "DROP TABLE "
	if typ == "view" {
		stmt = "DROP VIEW "
	}
	if _, err := tx.Exec(stmt + quotedIdentifier(name)); err != nil {
		return fmt.Errorf("drop object: %w", err)
	}
	_ = deleteMetaTx(tx, "table_schema", name)
	_ = deleteMetaTx(tx, "table_meta", name)
	if err := appendSchemaLogTx(tx, "delete", name, map[string]string{"type": typ}, meta); err != nil {
		return err
	}

	return commitSchemaChange(tx, nil)
}

// CreateIndex creates index, unique index, or FTS index.
func CreateIndex(db *sql.DB, table string, req domain.IndexCreateRequest) error {
	defer InvalidateRuntime(db)
	if err := validateIdentifier(table); err != nil {
		return err
	}
	for _, col := range req.Columns {
		if err := validateIdentifier(col); err != nil {
			return err
		}
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin create index: %w", err)
	}
	defer tx.Rollback()

	switch req.Type {
	case "index", "unique":
		name := req.Name
		if name == "" {
			prefix := "idx_"
			if req.Type == "unique" {
				prefix = "ux_"
			}
			name = prefix + table + "_" + strings.Join(req.Columns, "_")
		}
		if err := validateIdentifier(name); err != nil {
			return err
		}
		q := "CREATE "
		if req.Type == "unique" {
			q += "UNIQUE "
		}
		q += `INDEX ` + quotedIdentifier(name) + ` ON ` + quotedIdentifier(table) + `(`
		for i, col := range req.Columns {
			if i > 0 {
				q += ","
			}
			q += quotedIdentifier(col)
		}
		q += `)`
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	case "fts":
		name := req.Name
		if name == "" {
			name = "_fts_" + table
		}
		if !internalIdentRe.MatchString(name) {
			return fmt.Errorf("invalid identifier %q", name)
		}
		// FTS5's CREATE VIRTUAL TABLE column list is bare-name only —
		// validate each column name strictly so the joined string cannot
		// smuggle SQL.
		for _, c := range req.Columns {
			if err := validateIdentifier(c); err != nil {
				return err
			}
		}
		colList := strings.Join(req.Columns, ",")
		vtab, triggers := ftsIndexSQL(name, table, req.Columns)
		if _, err := tx.Exec(vtab); err != nil {
			return fmt.Errorf("create fts table: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM _meta WHERE entity_type='fts_residue_possible' AND entity_name=?`, name); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), MaxSQLDuration)
		defer cancel()
		var secureDelete bool
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(json_extract((SELECT metadata_json FROM _meta WHERE entity_type='namespace_config' AND entity_name='self'), '$.fts_secure_delete'), 0)`).Scan(&secureDelete); err != nil {
			return err
		}
		if err := setFTSSecureDelete(ctx, tx, name, secureDelete); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO ` + quotedIdentifier(name) + ` (rowid, ` + colList + `) SELECT id, ` + colList + ` FROM ` + quotedIdentifier(table)); err != nil {
			return fmt.Errorf("seed fts table: %w", err)
		}
		for i, kind := range []string{"insert", "delete", "update"} {
			if _, err := tx.Exec(triggers[i] + ";"); err != nil {
				return fmt.Errorf("create fts %s trigger: %w", kind, err)
			}
		}
	default:
		return fmt.Errorf("unsupported index type %q", req.Type)
	}

	if err := appendSchemaLogTx(tx, "create_index", table, req, req.Meta); err != nil {
		return err
	}

	return commitSchemaChange(tx, nil)
}

// ftsIndexSQL returns the FTS5 table and its insert, delete and update
// triggers (<name>_ai, _ad, _au) as SQLite stores them. Imports compare
// stored index objects with this text.
func ftsIndexSQL(name, table string, cols []string) (string, [3]string) {
	colList := strings.Join(cols, ",")
	fts, content := quotedIdentifier(name), quotedIdentifier(table)
	return `CREATE VIRTUAL TABLE ` + fts + ` USING fts5(` + colList + `, content=` + sqlLiteral(table) + `, content_rowid='id')`, [3]string{
		`CREATE TRIGGER ` + quotedIdentifier(name+"_ai") + ` AFTER INSERT ON ` + content + ` BEGIN INSERT INTO ` + fts + ` (rowid, ` + colList + `) VALUES (new.id, ` + prefixedList("new.", cols) + `); END`,
		`CREATE TRIGGER ` + quotedIdentifier(name+"_ad") + ` AFTER DELETE ON ` + content + ` BEGIN INSERT INTO ` + fts + `(` + fts + `, rowid, ` + colList + `) VALUES('delete', old.id, ` + prefixedList("old.", cols) + `); END`,
		`CREATE TRIGGER ` + quotedIdentifier(name+"_au") + ` AFTER UPDATE ON ` + content + ` BEGIN INSERT INTO ` + fts + `(` + fts + `, rowid, ` + colList + `) VALUES('delete', old.id, ` + prefixedList("old.", cols) + `); INSERT INTO ` + fts + `(rowid, ` + colList + `) VALUES(new.id, ` + prefixedList("new.", cols) + `); END`,
	}
}

func prefixedList(prefix string, cols []string) string {
	parts := make([]string, 0, len(cols))
	for _, c := range cols {
		parts = append(parts, prefix+quotedIdentifier(c))
	}
	return strings.Join(parts, ",")
}

func validateGeneratedFormula(formula string) error {
	expr := strings.TrimSpace(formula)
	if expr == "" {
		return fmt.Errorf("formula must not be empty")
	}
	// DDL is assembled as string; reject obvious injection primitives.
	if strings.Contains(expr, ";") || strings.Contains(expr, "--") || strings.Contains(expr, "/*") || strings.Contains(expr, "*/") {
		return fmt.Errorf("formula contains forbidden SQL tokens")
	}
	if strings.ContainsAny(expr, "'\"`") {
		return fmt.Errorf("formula contains unsupported quoting")
	}
	if !formulaAllowedRe.MatchString(expr) {
		return fmt.Errorf("formula contains unsupported characters")
	}
	if formulaBlockedKeywordRe.MatchString(expr) {
		return fmt.Errorf("formula contains forbidden SQL keywords")
	}
	return nil
}

// DeleteIndex deletes index or FTS helper objects.
func DeleteIndex(db *sql.DB, table, idx string, meta json.RawMessage) error {
	defer InvalidateRuntime(db)
	if err := validateIdentifier(table); err != nil {
		return err
	}
	if !internalIdentRe.MatchString(idx) {
		return fmt.Errorf("invalid identifier %q", idx)
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin delete index: %w", err)
	}
	defer tx.Rollback()

	if strings.HasPrefix(idx, "_fts_") {
		_, _ = tx.Exec(`DROP TRIGGER IF EXISTS ` + quotedIdentifier(idx+"_ai"))
		_, _ = tx.Exec(`DROP TRIGGER IF EXISTS ` + quotedIdentifier(idx+"_ad"))
		_, _ = tx.Exec(`DROP TRIGGER IF EXISTS ` + quotedIdentifier(idx+"_au"))
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + quotedIdentifier(idx)); err != nil {
			return fmt.Errorf("drop fts table: %w", err)
		}
	} else {
		if _, err := tx.Exec(`DROP INDEX IF EXISTS ` + quotedIdentifier(idx)); err != nil {
			return fmt.Errorf("drop index: %w", err)
		}
	}

	if err := appendSchemaLogTx(tx, "delete_index", table, map[string]any{"index": idx}, meta); err != nil {
		return err
	}
	return commitSchemaChange(tx, nil)
}

func extractSourceTables(sqlText string) []string {
	matches := sourceTableRe.FindAllStringSubmatch(sqlText, -1)
	uniq := make(map[string]struct{})
	for _, m := range matches {
		if len(m) > 1 {
			uniq[m[1]] = struct{}{}
		}
	}
	out := make([]string, 0, len(uniq))
	for t := range uniq {
		out = append(out, t)
	}
	return out
}

func putMetaTx(tx *sql.Tx, entityType, entityName string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal meta: %w", err)
	}
	_, err = tx.Exec(`
INSERT INTO _meta (entity_type, entity_name, metadata_json)
VALUES (?, ?, ?)
ON CONFLICT(entity_type, entity_name) DO UPDATE SET metadata_json=excluded.metadata_json
`, entityType, entityName, string(b))
	if err != nil {
		return fmt.Errorf("upsert meta: %w", err)
	}
	return nil
}

func getMetaTx(tx *sql.Tx, entityType, entityName string, dst any) (bool, error) {
	row := tx.QueryRow(`SELECT metadata_json FROM _meta WHERE entity_type=? AND entity_name=?`, entityType, entityName)
	var raw string
	if err := row.Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, fmt.Errorf("read meta: %w", err)
	}
	if err := json.Unmarshal([]byte(raw), dst); err != nil {
		return false, fmt.Errorf("unmarshal meta: %w", err)
	}
	return true, nil
}

func deleteMetaTx(tx *sql.Tx, entityType, entityName string) error {
	_, err := tx.Exec(`DELETE FROM _meta WHERE entity_type=? AND entity_name=?`, entityType, entityName)
	if err != nil {
		return fmt.Errorf("delete meta: %w", err)
	}
	return nil
}

func appendSchemaLogTx(tx *sql.Tx, action, table string, detail, meta any) error {
	detailRaw, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("marshal detail: %w", err)
	}
	var metaRaw []byte
	if meta != nil {
		metaRaw, err = json.Marshal(meta)
		if err != nil {
			return fmt.Errorf("marshal meta: %w", err)
		}
	}
	_, err = tx.Exec(`INSERT INTO _schema_log (timestamp, action, table_name, detail_json, meta_json) VALUES (?, ?, ?, ?, ?)`,
		nowUTC(), action, table, string(detailRaw), nullableString(metaRaw))
	if err != nil {
		return fmt.Errorf("insert schema log: %w", err)
	}
	return nil
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339)
}
