package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/k2b-dev/rsql/internal/domain"
	driver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type sqlPolicy struct {
	control, checking, dml, insert, schema, alter, denied, internalWrite, readOnly bool
	// dirty records that an authorized statement may have left state on the
	// connection (row IDs, change counts, rebuilt indexes); the pool retires it.
	dirty bool
	// importing validates an uploaded file: every table compiles, and rsql's
	// FTS indexes (checked by text first) may write and read their tables.
	importing       bool
	importedFTS     map[string]bool
	changes         map[string]bool
	existing        map[string]bool
	managed         map[string]bool
	managedSQL      map[string]string
	ftsTables       map[string]bool
	ftsSecureDelete bool
}

// Explicit built-in allowlist: new extension or filesystem functions are denied
// by default. SQLite's rename helpers are required by ALTER TABLE.
var sqlFunctions = func() map[string]bool {
	m := make(map[string]bool)
	for _, name := range strings.Fields(`
abs avg changes char coalesce concat concat_ws count cume_dist current_date
current_time current_timestamp date datetime dense_rank first_value format
glob group_concat hex if ifnull iif instr julianday lag last_insert_rowid
last_value lead length like likelihood likely ln log log10 log2 lower ltrim
max min mod nth_value ntile nullif octet_length percent_rank pi pow power
printf quote random randomblob rank replace round row_number rtrim sign sin
cos tan asin acos atan atan2 sinh cosh tanh asinh acosh atanh sqrt exp ceil degrees radians
ceiling floor trunc soundex sqlite_source_id sqlite_version strftime string_agg
substr substring sum time timediff total total_changes trim typeof unhex
unicode unixepoch unlikely upper zeroblob
json json_array json_array_length json_error_position json_extract json_group_array
json_group_object json_insert json_object json_patch json_pretty json_quote
json_remove json_replace json_set json_type json_valid jsonb jsonb_array
jsonb_extract jsonb_group_array jsonb_group_object jsonb_insert jsonb_object
jsonb_patch jsonb_remove jsonb_replace jsonb_set -> ->>
sqlite_rename_column sqlite_rename_table sqlite_rename_test sqlite_drop_column
sqlite_rename_quotefix match bm25 highlight snippet`) {
		m[name] = true
	}
	return m
}()

// Reserve the eponymous modules compiled into this SQLite build. CTE names
// need not exist in sqlite_schema (count(*) can authorize a CTE-level read).
func sqlObject(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "pragma_") {
		return false
	}
	switch lower {
	case "dbstat", "fts5", "fts5vocab", "geopoly", "rtree", "rtree_i32":
		return false
	}
	return identRe.MatchString(name) && !strings.HasPrefix(name, "_") && !strings.HasPrefix(strings.ToLower(name), "sqlite_")
}

func (p *sqlPolicy) authorize(action driver.AuthorizerActionCode, a, b, db, source string) driver.AuthorizerReturnCode {
	if p.internalWrite && a == "_schema_log" && action == driver.AuthInsert {
		return driver.AuthorizerOK
	}
	if p.importing && (source != "" && action == driver.AuthInsert && ftsIndexTrigger(source, a) ||
		source == "" && action == driver.AuthRead && p.importedFTS[ftsShadowOwner(a)]) {
		return driver.AuthorizerOK
	}
	allow := false
	if p.readOnly && action != driver.AuthSelect && action != driver.AuthRecursive && action != driver.AuthRead && action != driver.AuthFunction && action != driver.AuthPragma {
		return p.deny()
	}
	// ALTER TABLE checks the isolated, empty TEMP catalog as part of rename. It also
	// issues an UPDATE against that catalog; clients cannot create TEMP objects.
	if p.schema && db == "temp" && a == "sqlite_temp_master" && (action == driver.AuthRead || action == driver.AuthUpdate) {
		return driver.AuthorizerOK
	}
	// SQLITE_ALTER_TABLE carries the database in a; for DROP COLUMN SQLite puts
	// the column name in the database slot, so that action checks a instead.
	if db != "" && db != "main" && action != driver.AuthAlterTable {
		return p.deny()
	}
	switch action {
	case driver.AuthSelect, driver.AuthRecursive:
		allow = true
	case driver.AuthTransaction:
		allow = p.control
	case driver.AuthFunction:
		allow = sqlFunctions[strings.ToLower(b)]
	case driver.AuthRead:
		// ALTER TABLE ADD COLUMN verifies existing rows of STRICT, CHECK, NOT NULL
		// and generated-column tables with a nested quick_check of that table.
		allow = sqlObject(a) || a == "sqlite_master" || a == "sqlite_schema" || (a == "sqlite_sequence" && p.schema) ||
			(a == "pragma_quick_check" && p.alter)
	case driver.AuthInsert, driver.AuthUpdate, driver.AuthDelete:
		// SQLite itself writes its schema catalog for DDL. Defensive mode prevents
		// explicit catalog mutation, and writable_schema cannot be enabled.
		if a == "sqlite_master" || a == "sqlite_schema" || (a == "sqlite_sequence" && p.schema) {
			return driver.AuthorizerOK
		}
		allow = sqlObject(a)
		if allow && !p.checking {
			p.dml = true
			p.insert = p.insert || action == driver.AuthInsert
			if _, ok := p.changes[a]; !ok {
				p.changes[a] = false
			}
		}
	case driver.AuthCreateTable, driver.AuthCreateView, driver.AuthDropTable, driver.AuthDropView:
		allow = sqlObject(a) && !p.managed[strings.ToLower(a)]
		if allow {
			p.recordSchema(a)
		}
	case driver.AuthCreateIndex, driver.AuthDropIndex:
		// SQLite-generated UNIQUE/PRIMARY KEY indexes are harmless catalog entries.
		allow = (sqlObject(a) || strings.HasPrefix(a, "sqlite_autoindex_")) && sqlObject(b) && !p.managed[strings.ToLower(b)]
		if allow {
			p.recordSchema(b)
		}
	case driver.AuthCreateTrigger, driver.AuthDropTrigger:
		// a is the trigger, b its table. SQLite compiles a body under this same
		// policy; validateSQLSchema compiles every body before commit.
		allow = sqlObject(a) && sqlObject(b) && !p.managed[strings.ToLower(b)]
		if allow {
			p.recordSchema(b)
		}
	case driver.AuthCreateVTable, driver.AuthDropVTable:
		// Only FTS5; validateSQLSchema checks its content table option.
		allow = sqlObject(a) && strings.EqualFold(b, "fts5") && !p.managed[strings.ToLower(a)]
		if allow {
			p.recordSchema(a)
		}
	case driver.AuthAlterTable:
		allow = a == "main" && sqlObject(b) && !p.managed[strings.ToLower(b)]
		if allow {
			p.alter = true
			p.recordSchema(b)
		}
	case driver.AuthReindex:
		allow = sqlObject(a) || strings.HasPrefix(a, "sqlite_autoindex_")
	case driver.AuthPragma:
		switch strings.ToLower(a) {
		case "table_info", "table_xinfo", "index_info", "index_xinfo", "index_list", "foreign_key_list":
			allow = sqlObject(b)
		case "page_count", "page_size", "freelist_count":
			allow = b == ""
		case "quick_check":
			allow = p.alter && sqlObject(b) && !p.managed[strings.ToLower(b)]
		case "data_version":
			// FTS5 reads it to notice changes from other connections.
			allow = b == ""
		case "table_list":
			allow = p.checking
		}
		// Attach/detach (including VACUUM INTO), transaction control, TEMP objects,
		// other virtual-table modules, ANALYZE and every unknown operation fail closed.
	}
	if !allow {
		return p.deny()
	}
	switch action {
	case driver.AuthSelect, driver.AuthRecursive, driver.AuthRead, driver.AuthFunction, driver.AuthPragma, driver.AuthTransaction:
	default:
		if !p.checking {
			p.dirty = true
		}
	}
	return driver.AuthorizerOK
}

// authorizeStoredBody guards pooled namespace connections. rsql's own
// statements run unchanged; SQL compiled from a stored trigger or view body
// (source names it) gets the bound-SQL rules on every connection, so a body
// that reached the file without that policy cannot touch internal objects.
// rsql's FTS index triggers (<index>_ai, _ad, _au) may write their index.
func authorizeStoredBody(action driver.AuthorizerActionCode, a, b, db, source string) driver.AuthorizerReturnCode {
	if source == "" {
		return driver.AuthorizerOK
	}
	if db != "" && db != "main" {
		return driver.AuthorizerDeny
	}
	allow := false
	switch action {
	case driver.AuthSelect, driver.AuthRecursive:
		allow = true
	case driver.AuthFunction:
		allow = sqlFunctions[strings.ToLower(b)]
	case driver.AuthRead:
		allow = sqlObject(a) || a == "sqlite_master" || a == "sqlite_schema"
	case driver.AuthInsert, driver.AuthUpdate, driver.AuthDelete:
		allow = sqlObject(a) || action == driver.AuthInsert && ftsIndexTrigger(source, a)
	}
	if !allow {
		return driver.AuthorizerDeny
	}
	return driver.AuthorizerOK
}

func ftsIndexTrigger(trigger, index string) bool {
	if internalTables[index] {
		return false
	}
	for _, suffix := range []string{"_ai", "_ad", "_au"} {
		if trigger == index+suffix {
			return true
		}
	}
	return false
}

// ftsShadowOwner returns the FTS5 table that owns a shadow table name.
func ftsShadowOwner(name string) string {
	for _, suffix := range []string{"_data", "_idx", "_content", "_docsize", "_config"} {
		if owner, ok := strings.CutSuffix(name, suffix); ok {
			return owner
		}
	}
	return ""
}

// internalTables are rsql's own tables; nothing but rsql writes them.
var internalTables = map[string]bool{"_meta": true, "_schema_log": true}

func (p *sqlPolicy) deny() driver.AuthorizerReturnCode { p.denied = true; return driver.AuthorizerDeny }
func (p *sqlPolicy) recordSchema(table string) {
	if p.checking {
		return
	}
	p.schema = true
	p.changes[table] = true
}

func (p *sqlPolicy) sqlError(err error) error {
	if err == nil {
		return nil
	}
	if p.denied {
		return domain.NewError(domain.ErrSQLForbidden, 400, "SQL operation is not allowed")
	}
	if strings.HasPrefix(err.Error(), "missing argument with index ") || strings.HasPrefix(err.Error(), "missing named argument ") {
		return domain.NewError(domain.ErrInvalidRequest, 400, "SQL parameters do not match the statement")
	}
	var e *driver.Error
	if errors.As(err, &e) {
		switch e.Code() & 0xff {
		case sqlite3.SQLITE_TOOBIG, sqlite3.SQLITE_NOMEM:
			return domain.NewError(domain.ErrSQLLimitExceeded, 413, "SQLite resource limit exceeded")
		case sqlite3.SQLITE_ERROR:
			// These limits share SQLITE_ERROR with syntax errors. Match SQLite's
			// diagnostic, never arbitrary substrings in SQL identifiers or values.
			message := strings.TrimSuffix(strings.TrimPrefix(e.Error(), "SQL logic error: "), " (1)")
			var limit string
			switch {
			case strings.HasPrefix(message, "Expression tree is too large (maximum depth "), message == "VIEWs and/or subqueries nested too deep":
				limit = fmt.Sprintf("SQLITE_LIMIT_EXPR_DEPTH (%d)", maxSQLExpressionDepth)
			case message == "too many terms in compound SELECT":
				limit = fmt.Sprintf("SQLITE_LIMIT_COMPOUND_SELECT (%d)", maxSQLCompoundSelects)
			case strings.HasPrefix(message, "too many columns in "), strings.HasPrefix(message, "too many columns on "),
				message == "too many terms in ORDER BY clause", message == "too many terms in GROUP BY clause":
				limit = fmt.Sprintf("SQLITE_LIMIT_COLUMN (%d)", maxSQLColumns)
			case message == "LIKE or GLOB pattern too complex":
				limit = fmt.Sprintf("SQLITE_LIMIT_LIKE_PATTERN_LENGTH (%d)", maxSQLLikePattern)
			case message == "too many SQL variables", strings.HasPrefix(message, "variable number must be between ?1 and ?"):
				limit = fmt.Sprintf("SQLITE_LIMIT_VARIABLE_NUMBER (%d)", MaxSQLParams)
			}
			if limit != "" {
				return domain.NewError(domain.ErrSQLLimitExceeded, 413, "SQLite limit exceeded: "+limit)
			}
			return domain.NewError(domain.ErrInvalidRequest, 400, "invalid SQL statement or parameters")
		case sqlite3.SQLITE_RANGE, sqlite3.SQLITE_MISMATCH:
			return domain.NewError(domain.ErrInvalidRequest, 400, "invalid SQL statement or parameters")
		}
	}
	return err
}

func loadSQLPolicy(ctx context.Context, conn *sql.Conn, protectFTS bool) (*sqlPolicy, error) {
	p := &sqlPolicy{changes: make(map[string]bool), existing: make(map[string]bool), managed: make(map[string]bool), managedSQL: make(map[string]string)}
	p.ftsSecureDelete = protectFTS
	rows, err := conn.QueryContext(ctx, `SELECT name,tbl_name,coalesce(sql,'') FROM sqlite_schema`)
	if err != nil {
		return nil, err
	}
	type object struct{ name, table, sql string }
	var objects []object
	for rows.Next() {
		var o object
		if err := rows.Scan(&o.name, &o.table, &o.sql); err != nil {
			rows.Close()
			return nil, err
		}
		p.existing[o.name] = true
		objects = append(objects, o)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = conn.QueryContext(ctx, `SELECT entity_name FROM _meta WHERE entity_type='table_schema'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		p.managed[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, o := range objects {
		if p.managed[strings.ToLower(o.table)] {
			p.managedSQL[o.name] = o.sql
		}
	}
	kinds, err := tableKinds(ctx, conn)
	if err != nil {
		return nil, err
	}
	p.trackFTSTables(kinds)
	return p, nil
}

func (p *sqlPolicy) trackFTSTables(kinds map[string]string) {
	p.ftsTables = make(map[string]bool)
	for name, kind := range kinds {
		if kind == "virtual" {
			p.ftsTables[strings.ToLower(name)] = true
		}
	}
}

// SQLite defers compiling view bodies, defaults, CHECKs and foreign keys.
// Compile them before commit so they cannot become a delayed path into internal
// data or forbidden functions when a later structured API uses the schema.
func validateSQLSchema(ctx context.Context, conn *sql.Conn, p *sqlPolicy) error {
	p.checking = true
	defer func() { p.checking = false }()
	// PRAGMA table_list identifies virtual and shadow tables however their
	// definition text is written.
	kinds, err := tableKinds(ctx, conn)
	if err != nil {
		return p.sqlError(err)
	}
	p.trackFTSTables(kinds)
	rows, err := conn.QueryContext(ctx, `SELECT type,name,tbl_name,coalesce(sql,'') FROM sqlite_schema`)
	if err != nil {
		return p.sqlError(err)
	}
	var tables, views []string
	var triggers [][2]string
	seen := make(map[string]bool)
	for rows.Next() {
		var typ, name, owner, definition string
		if err := rows.Scan(&typ, &name, &owner, &definition); err != nil {
			rows.Close()
			return err
		}
		seen[strings.ToLower(name)] = true
		original, managed := p.managedSQL[name]
		if (managed && definition != original) || (!managed && p.managed[strings.ToLower(owner)]) {
			rows.Close()
			return domain.NewError(domain.ErrSQLForbidden, 400, "SQL cannot change structured schema definitions")
		}
		if typ == "trigger" && !managed {
			if p.ftsSecureDelete {
				if err := rejectFTSControlInserts(definition, p.ftsTables); err != nil {
					rows.Close()
					return err
				}
			}
			triggers = append(triggers, [2]string{name, owner})
		}
		if typ != "table" && typ != "view" {
			continue
		}
		if strings.HasPrefix(name, "_") {
			if !p.existing[name] {
				rows.Close()
				return domain.NewError(domain.ErrSQLForbidden, 400, "internal object names are reserved")
			}
			continue
		}
		if strings.HasPrefix(name, "sqlite_") {
			continue
		}
		if !sqlObject(name) {
			rows.Close()
			return domain.NewError(domain.ErrSQLForbidden, 400, "invalid SQL object name")
		}
		if !p.existing[name] {
			p.changes[name] = true
		}
		if typ == "table" && kinds[name] == "virtual" {
			if err := validateFTS5Definition(definition); err != nil {
				rows.Close()
				return err
			}
		}
		if typ == "view" {
			views = append(views, name)
		} else {
			tables = append(tables, name)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// FTS5 tables and their shadow tables are written only by FTS5 itself.
	for name := range p.managedSQL {
		if !seen[strings.ToLower(name)] {
			return domain.NewError(domain.ErrSQLForbidden, 400, "SQL cannot remove structured schema objects")
		}
	}
	prepare := func(query string) error {
		stmt, err := conn.PrepareContext(ctx, query)
		if err != nil {
			return p.sqlError(err)
		}
		// modernc prepares lazily: QueryContext is needed to actually compile EXPLAIN.
		r, err := stmt.QueryContext(ctx)
		if r != nil {
			_ = r.Close()
		}
		_ = stmt.Close()
		return p.sqlError(err)
	}
	for _, view := range views {
		if err := prepare("EXPLAIN SELECT * FROM " + quotedIdentifier(view)); err != nil {
			return err
		}
	}
	// INSTEAD OF triggers would compile only for writes to their view.
	for _, trigger := range triggers {
		for _, view := range views {
			if strings.EqualFold(trigger[1], view) {
				return domain.NewError(domain.ErrSQLForbidden, 400, "triggers on views are not supported")
			}
		}
	}
	for _, table := range tables {
		name := quotedIdentifier(table)
		if kinds[table] == "virtual" || kinds[table] == "shadow" {
			continue
		}
		if !p.managed[strings.ToLower(table)] || p.importing {
			// Compiling each write compiles its triggers; SET of every stored
			// column also compiles UPDATE OF triggers.
			set, err := assignEveryColumn(ctx, conn, name)
			if err != nil {
				return p.sqlError(err)
			}
			for _, q := range []string{"EXPLAIN INSERT INTO " + name + " DEFAULT VALUES", "EXPLAIN DELETE FROM " + name, "EXPLAIN UPDATE " + name + " SET " + set} {
				if err := prepare(q); err != nil {
					return err
				}
			}
		}
		fk, err := conn.QueryContext(ctx, "PRAGMA foreign_key_list("+name+")")
		if err != nil {
			return p.sqlError(err)
		}
		for fk.Next() {
			var id, seq int
			var target string
			var from, to, update, del, match any
			if err := fk.Scan(&id, &seq, &target, &from, &to, &update, &del, &match); err != nil {
				fk.Close()
				return err
			}
			if !sqlObject(target) || (p.managed[strings.ToLower(table)] && !seen[strings.ToLower(target)]) {
				fk.Close()
				return domain.NewError(domain.ErrSQLForbidden, 400, "foreign keys cannot reference internal objects")
			}
		}
		if err := fk.Close(); err != nil {
			return err
		}
		if err := fk.Err(); err != nil {
			return err
		}
	}
	return nil
}

// assignEveryColumn returns "a"="a",... for every column an UPDATE may set;
// generated columns are excluded (table_xinfo hidden 2 and 3).
func assignEveryColumn(ctx context.Context, conn *sql.Conn, quotedTable string) (string, error) {
	rows, err := conn.QueryContext(ctx, "PRAGMA table_xinfo("+quotedTable+")")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var set []string
	for rows.Next() {
		var cid, notNull, pk, hidden int
		var column string
		var typ, dflt any
		if err := rows.Scan(&cid, &column, &typ, &notNull, &dflt, &pk, &hidden); err != nil {
			return "", err
		}
		if hidden == 0 {
			set = append(set, quotedIdentifier(column)+"="+quotedIdentifier(column))
		}
	}
	return strings.Join(set, ","), rows.Err()
}

// tableKinds maps main-schema names to PRAGMA table_list types (table, view,
// virtual, shadow).
func tableKinds(ctx context.Context, conn *sql.Conn) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx, "PRAGMA main.table_list")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	kinds := make(map[string]string)
	for rows.Next() {
		var schema, name, kind string
		var columns, withoutRowid, strict int
		if err := rows.Scan(&schema, &name, &kind, &columns, &withoutRowid, &strict); err != nil {
			return nil, err
		}
		kinds[name] = kind
	}
	return kinds, rows.Err()
}

var (
	fts5Definition = regexp.MustCompile("(?is)^CREATE\\s+VIRTUAL\\s+TABLE\\s+(?:IF\\s+NOT\\s+EXISTS\\s+)?(?:main\\s*\\.\\s*)?(?:\\w+|\"\\w+\"|`\\w+`|\\[\\w+\\])\\s+USING\\s+fts5\\s*\\((.*)\\)$")
)

// validateFTS5Definition accepts FTS5 tables whose external content, if any,
// is an application table. FTS5 reads that table on later queries without
// the authorizer's statement context, so it is checked once here.
func validateFTS5Definition(definition string) error {
	// One statement only: the definition may be executed again (import
	// rebuild), and the driver runs every statement of a string.
	if err := frameSQLStatement(definition); err != nil {
		return domain.NewError(domain.ErrSQLForbidden, 400, "an FTS5 definition must be one statement")
	}
	m := fts5Definition.FindStringSubmatch(strings.TrimSpace(definition))
	if m == nil {
		return domain.NewError(domain.ErrSQLForbidden, 400, "only FTS5 virtual tables are supported")
	}
	// FTS5 accepts any prefix of an option name ("c" means content), and
	// comments would hide text from this check; neither is accepted.
	if strings.Contains(m[1], "--") || strings.Contains(m[1], "/*") {
		return domain.NewError(domain.ErrSQLForbidden, 400, "FTS5 definitions cannot contain comments")
	}
	for _, arg := range splitFTS5Args(m[1]) {
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			continue // a column
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if !fts5Options[key] {
			return domain.NewError(domain.ErrSQLForbidden, 400, "FTS5 option names must be written in full")
		}
		if key != "content" {
			continue
		}
		if table := dequoteFTS5(strings.TrimSpace(value)); table != "" && !sqlObject(table) {
			return domain.NewError(domain.ErrSQLForbidden, 400, "FTS5 content must be an application table")
		}
	}
	return nil
}

var fts5Options = map[string]bool{
	"prefix": true, "tokenize": true, "content": true, "content_rowid": true,
	"contentless_delete": true, "contentless_unindexed": true, "columnsize": true,
	"detail": true, "tokendata": true, "locale": true,
}

// splitFTS5Args splits on commas outside FTS5's quote forms.
func splitFTS5Args(s string) []string {
	var args []string
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '[':
			quote = ']'
		case c == ',':
			args = append(args, s[start:i])
			start = i + 1
		}
	}
	return append(args, s[start:])
}

func dequoteFTS5(v string) string {
	if len(v) >= 2 {
		switch q := v[0]; q {
		case '\'', '"', '`':
			if v[len(v)-1] == q {
				return strings.ReplaceAll(v[1:len(v)-1], string([]byte{q, q}), string(q))
			}
		case '[':
			if v[len(v)-1] == ']' {
				return v[1 : len(v)-1]
			}
		}
	}
	return v
}
