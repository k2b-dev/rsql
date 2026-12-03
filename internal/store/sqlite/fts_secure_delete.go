package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

type ftsConfigConnection interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// EnsureFTSSecureDelete enables incremental overwrites on accepted FTS5 tables.
// It touches only configuration, never the existing index segments. Call after
// schema validation, outside the application SQL authorizer, with a deadline.
// Existing tables persist the setting, so later opens perform no config writes.
func EnsureFTSSecureDelete(ctx context.Context, conn ftsConfigConnection) error {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='virtual'`)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		names = append(names, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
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
	for _, name := range names {
		var enabled int
		err := conn.QueryRowContext(ctx, `SELECT v FROM `+quotedIdentifier(name+"_config")+` WHERE k='secure-delete'`).Scan(&enabled)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if enabled != 1 {
			if err := enableFTSSecureDelete(ctx, conn, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func enableFTSSecureDelete(ctx context.Context, conn ftsConfigConnection, name string) error {
	index := quotedIdentifier(name)
	_, err := conn.ExecContext(ctx, `INSERT INTO `+index+` (`+index+`, rank) VALUES ('secure-delete', 1)`)
	if err != nil {
		return fmt.Errorf("enable FTS5 deleted-content overwrites: %w", err)
	}
	return nil
}
