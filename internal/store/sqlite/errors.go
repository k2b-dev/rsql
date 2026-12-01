package sqlite

import (
	"errors"
	"fmt"

	sqlitedriver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrValidation marks an error from row-value validation (type, range,
// pattern, options, NOT NULL, formula). The service layer translates it
// to HTTP 400 via errors.Is so the wire response stays stable even if the
// underlying message text is reworded.
var ErrValidation = errors.New("validation_failed")

// ErrQuotaTooSmall marks a quota that cannot contain the current database.
var ErrQuotaTooSmall = errors.New("quota_too_small")

// validationErrf wraps the sentinel with a per-site message. Callers use
// it as a drop-in for fmt.Errorf when the cause is invalid input data.
func validationErrf(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrValidation}, a...)...)
}

// IsFullError reports whether SQLite rejected a write because the database
// reached its configured page limit.
func IsFullError(err error) bool {
	var sqliteErr *sqlitedriver.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_FULL
}

// IsBusyError reports SQLite busy and locked errors.
func IsBusyError(err error) bool {
	var sqliteErr *sqlitedriver.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code() & 0xff
	return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
}

// IsCorruptError reports a corrupt SQLite file or a file that is not a database.
// Deletion may discard such files, but must still reject I/O and busy errors.
func IsCorruptError(err error) bool {
	var sqliteErr *sqlitedriver.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	code := sqliteErr.Code() & 0xff
	return code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB
}

// IsInvalidFileError reports SQLite errors caused by the database file's own
// content (a schema it cannot load, corruption, not a database), as opposed to
// I/O or resource failures on the server.
func IsInvalidFileError(err error) bool {
	var sqliteErr *sqlitedriver.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code() & 0xff {
	case sqlite3.SQLITE_ERROR, sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_SCHEMA:
		return true
	}
	return false
}
