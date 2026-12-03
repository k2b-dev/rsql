package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/k2b-dev/rsql/internal/domain"
)

type ftsConfigConnection interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// completeFTSSchemaChange is the post-DDL boundary shared by SQL and the
// structured schema API. It runs in the DDL transaction, without the SQL
// authorizer. A rename must carry its old FTS names so status moves before
// dropped-table markers are removed. Configuration also rechecks stored
// triggers against the new table kinds before the schema can commit.
func completeFTSSchemaChange(ctx context.Context, conn ftsConfigConnection, before map[string]bool, enabled bool) error {
	if before != nil {
		if err := preserveFTSResidueOnRename(ctx, conn, before); err != nil {
			return err
		}
	}
	return ConfigureFTSSecureDelete(ctx, conn, enabled)
}

func ftsTableNames(ctx context.Context, conn ftsConfigConnection) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='virtual'`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return names, nil
}

// ConfigureFTSSecureDelete applies the namespace's FTS5 overwrite setting.
// It records possibly retained entries before enabling an existing index, but
// never rewrites segments. Call after schema validation, outside the application
// SQL authorizer, with a deadline. Persisted settings avoid repeated writes.
func ConfigureFTSSecureDelete(ctx context.Context, conn ftsConfigConnection, enabled bool) error {
	names, err := ftsTableNames(ctx, conn)
	if err != nil {
		return err
	}
	// SQL DDL calls this after each statement, including DROP TABLE. A later
	// table reusing that name starts with a fresh index and no inherited marker.
	if _, err := conn.ExecContext(ctx, `DELETE FROM _meta WHERE entity_type='fts_residue_possible' AND entity_name NOT IN (SELECT name FROM pragma_table_list WHERE schema='main' AND type='virtual')`); err != nil {
		return err
	}
	if enabled {
		// An existing stored trigger must not turn off the setting on a later row
		// API write. New SQL and imports enforce this same boundary at validation.
		tables := make(map[string]bool, len(names))
		for _, name := range names {
			tables[strings.ToLower(name)] = true
		}
		triggers, err := conn.QueryContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='trigger'`)
		if err != nil {
			return err
		}
		for triggers.Next() {
			var definition string
			if err := triggers.Scan(&definition); err != nil {
				triggers.Close()
				return err
			}
			if err := frameSQLStatement(definition); err != nil {
				triggers.Close()
				return err
			}
			if err := rejectFTSControlInserts(definition, tables); err != nil {
				triggers.Close()
				return err
			}
		}
		if err := errors.Join(triggers.Err(), triggers.Close()); err != nil {
			return err
		}
	}
	want := 0
	if enabled {
		want = 1
	}
	for _, name := range names {
		var current int
		err := conn.QueryRowContext(ctx, `SELECT v FROM `+quotedIdentifier(name+"_config")+` WHERE k='secure-delete'`).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current != want {
			if enabled {
				if err := markFTSResidue(ctx, conn, name); err != nil {
					return err
				}
			}
			if err := setFTSSecureDelete(ctx, conn, name, enabled); err != nil {
				return err
			}
		}
	}
	return nil
}

// MarkFTSResidueOnOptIn records the history boundary before changing the stored
// namespace setting. A table's current secure-delete=1 does not prove that its
// older segments were protected. Only use the stored flag for an existing
// namespace; imported metadata cannot establish protection history.
func MarkFTSResidueOnOptIn(ctx context.Context, conn ftsConfigConnection, enabled bool) error {
	if !enabled {
		return nil
	}
	var wasEnabled bool
	if err := conn.QueryRowContext(ctx, `SELECT coalesce(json_extract((SELECT metadata_json FROM _meta WHERE entity_type='namespace_config' AND entity_name='self'), '$.fts_secure_delete'), 0)`).Scan(&wasEnabled); err != nil {
		return err
	}
	if wasEnabled {
		return nil
	}
	return MarkFTSResidue(ctx, conn)
}

// MarkFTSResidue marks every FTS table with segments, regardless of its current
// configuration. Imports into protected namespaces cannot trust uploaded flags
// or markers, including files originally exported by rsql.
func MarkFTSResidue(ctx context.Context, conn ftsConfigConnection) error {
	names, err := ftsTableNames(ctx, conn)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := markFTSResidue(ctx, conn, name); err != nil {
			return err
		}
	}
	return nil
}

func markFTSResidue(ctx context.Context, conn ftsConfigConnection, name string) error {
	// Check segment blocks, not live rows: an empty or contentless index may
	// still contain deleted entries. IDs 1 and 10 hold averages and structure.
	_, err := conn.ExecContext(ctx, `INSERT INTO _meta(entity_type,entity_name,metadata_json) SELECT 'fts_residue_possible',?, 'true' WHERE EXISTS(SELECT 1 FROM `+quotedIdentifier(name+"_data")+` WHERE id>10) ON CONFLICT DO NOTHING`, name)
	return err
}

// CheckFTSSecureDelete verifies the protected namespace's commit invariant.
// It deliberately does not repair configuration: an unexpected setting must
// roll back the whole application transaction, including any earlier writes.
func CheckFTSSecureDelete(ctx context.Context, conn ftsConfigConnection) error {
	names, err := ftsTableNames(ctx, conn)
	if err != nil {
		return err
	}
	for _, name := range names {
		var current int
		err := conn.QueryRowContext(ctx, `SELECT v FROM `+quotedIdentifier(name+"_config")+` WHERE k='secure-delete'`).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current != 1 {
			return domain.NewError(domain.ErrSQLForbidden, 400, "FTS5 overwrite configuration must remain enabled in this namespace")
		}
	}
	return nil
}

// CheckFTSResidue refuses to confirm erasure for indexes whose protection
// history cannot be verified. Dropped indexes no longer block finalization.
func CheckFTSResidue(ctx context.Context, conn ftsConfigConnection) error {
	var residue bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM _meta m JOIN pragma_table_list t ON t.schema='main' AND t.type='virtual' AND t.name=m.entity_name WHERE m.entity_type='fts_residue_possible')`).Scan(&residue); err != nil {
		return err
	}
	if residue {
		return domain.NewError(domain.ErrFTSResidue, 409, "FTS indexes may retain older entries; recreate the affected FTS tables with fts_secure_delete enabled before confirming purge")
	}
	return nil
}

// ALTER TABLE renames FTS shadow tables without replacing their index segments.
// Move the marker before ConfigureFTSSecureDelete removes dropped-table markers.
func preserveFTSResidueOnRename(ctx context.Context, conn ftsConfigConnection, before map[string]bool) error {
	names, err := ftsTableNames(ctx, conn)
	if err != nil {
		return err
	}
	after := make(map[string]bool, len(names))
	var added, removed []string
	for _, name := range names {
		after[strings.ToLower(name)] = true
		if !before[strings.ToLower(name)] {
			added = append(added, name)
		}
	}
	for name := range before {
		if !after[name] {
			removed = append(removed, name)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return nil
	}
	// One framed ALTER statement can rename only one virtual table.
	if len(added) != 1 || len(removed) != 1 {
		return domain.NewError(domain.ErrSQLForbidden, 400, "FTS table rename could not preserve purge status")
	}
	_, err = conn.ExecContext(ctx, `UPDATE _meta SET entity_name=? WHERE entity_type='fts_residue_possible' AND entity_name=? COLLATE NOCASE`, added[0], removed[0])
	return err
}

func setFTSSecureDelete(ctx context.Context, conn ftsConfigConnection, name string, enabled bool) error {
	index := quotedIdentifier(name)
	value := 0
	if enabled {
		value = 1
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO `+index+` (`+index+`, rank) VALUES ('secure-delete', ?)`, value)
	if err != nil {
		return fmt.Errorf("configure FTS5 deleted-content overwrites: %w", err)
	}
	return nil
}
