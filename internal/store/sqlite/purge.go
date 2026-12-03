package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
)

// Purge drains journals without rewriting indexes or changing live rows. The
// caller holds the namespace writer slot and supplies a bounded context.
func Purge(ctx context.Context, db *sql.DB) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var busyTimeout, queryOnly int
	restorePersist := false
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		return err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil {
		return err
	}
	// Restore settings even after cancellation; discard a connection whose
	// maintenance permissions or shorter busy timeout cannot be restored.
	defer func() {
		restoreCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var restoreErr error
		if restorePersist {
			_, restoreErr = conn.ExecContext(restoreCtx, "PRAGMA journal_mode=PERSIST")
		}
		_, settingsErr := conn.ExecContext(restoreCtx, fmt.Sprintf("PRAGMA query_only=%d; PRAGMA busy_timeout=%d", queryOnly, busyTimeout))
		restoreErr = errors.Join(restoreErr, settingsErr)
		if restoreErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		err = errors.Join(err, restoreErr)
	}()
	remaining := time.Second
	if deadline, ok := ctx.Deadline(); ok {
		remaining = min(remaining, time.Until(deadline))
	}
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d; PRAGMA query_only=0; PRAGMA journal_size_limit=0", remaining.Milliseconds())); err != nil {
		return err
	}
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if mode == "persist" {
		// journal_size_limit applies on commit; DELETE also removes a journal
		// left by an older connection without requiring another row write.
		var applied string
		restorePersist = true
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&applied); err != nil {
			return err
		}
		if applied != "delete" {
			return domain.NewError(domain.ErrDatabaseBusy, 503, "namespace journal is busy; retry purge shortly")
		}
	}
	// Other maintenance may have consumed part of the deadline. SQLite's busy
	// handler must use the current remainder when the checkpoint starts.
	if deadline, ok := ctx.Deadline(); ok {
		remaining = min(time.Second, time.Until(deadline))
		if remaining <= 0 {
			return context.DeadlineExceeded
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", remaining.Milliseconds())); err != nil {
			return err
		}
	}
	var busy, frames, checkpointed int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 || frames != checkpointed {
		return domain.NewError(domain.ErrDatabaseBusy, 503, "namespace WAL checkpoint is busy; retry purge shortly")
	}
	var seq int
	var name, path string
	if err := conn.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		return err
	}
	if path != "" {
		for _, suffix := range []string{"-wal", "-journal"} {
			info, err := os.Stat(path + suffix)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err == nil && info.Size() != 0 {
				return domain.NewError(domain.ErrDatabaseBusy, 503, "namespace journal is not drained; retry purge shortly")
			}
		}
	}
	return nil
}
