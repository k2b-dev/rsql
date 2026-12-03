package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/k2b-dev/rsql/internal/domain"
)

// Purge removes obsolete FTS5 index entries and truncates the WAL. The caller
// holds the namespace writer slot and supplies a bounded context. secure_delete
// overwrites freed B-tree content, but FTS5 tombstones need an explicit merge.
func Purge(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_list WHERE schema = 'main' AND type = 'virtual'`)
	if err != nil {
		return err
	}
	var indexes []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		indexes = append(indexes, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, name := range indexes {
		// Only FTS5 virtual tables are accepted by rsql's schema/import policy.
		index := quotedIdentifier(name)
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+index+` (`+index+`) VALUES ('optimize')`); err != nil {
			return fmt.Errorf("purge FTS5 index: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var busy, frames, checkpointed int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil {
		return err
	}
	// SQLite reports an incomplete checkpoint as a successful PRAGMA row.
	// Never acknowledge the purge while a reader still pins an old WAL frame.
	if busy != 0 || frames != checkpointed {
		return domain.NewError(domain.ErrDatabaseBusy, 503, "namespace WAL checkpoint is busy; retry purge shortly")
	}
	return nil
}
