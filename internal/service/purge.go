package service

import (
	"context"
	"database/sql"
	"errors"

	"github.com/k2b-dev/rsql/internal/domain"
	"github.com/k2b-dev/rsql/internal/store/sqlite"
)

// Purge finalizes previously committed deletions without changing live rows.
// It shares admission with all namespace writers; active readers may make the
// checkpoint busy, in which case callers must retry before confirming a purge.
func (s *Service) Purge(ctx context.Context, ns string) error {
	ctx, cancel := context.WithTimeout(ctx, sqlite.MaxSQLDuration)
	defer cancel()
	path, err := s.pathForNamespace(ns)
	if err != nil {
		return err
	}
	err = s.ns.WithWriteContext(ctx, ns, path, func(db *sql.DB) error {
		cfg := defaultNamespaceConfig()
		if _, err := sqlite.GetMeta(db, "namespace_config", "self", &cfg); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, statementTimeout(cfg.QueryTimeout))
		defer cancel()
		if !cfg.FTSSecureDelete {
			var hasFTS bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_list WHERE schema='main' AND type='virtual')`).Scan(&hasFTS); err != nil {
				return err
			}
			if hasFTS {
				return domain.NewError(domain.ErrFTSPurgeDisabled, 409, "FTS purge requires namespace fts_secure_delete enabled before deleting indexed content; enabling it later does not erase older index entries")
			}
		}
		if cfg.FTSSecureDelete {
			if err := sqlite.CheckFTSSecureDelete(ctx, db); err != nil {
				var e *domain.Error
				if errors.As(err, &e) && e.Code == domain.ErrSQLForbidden {
					return domain.NewError(domain.ErrFTSResidue, 409, "FTS5 overwrite configuration changed; recreate the affected FTS tables with fts_secure_delete enabled before confirming purge")
				}
				return err
			}
		}
		if err := sqlite.CheckFTSResidue(ctx, db); err != nil {
			return err
		}
		err := sqlite.Purge(ctx, db)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	})
	if err != nil {
		return mapSQLError(err)
	}
	return nil
}
