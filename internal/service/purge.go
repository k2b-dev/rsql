package service

import (
	"context"
	"database/sql"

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
		if cfg.ReadOnly {
			return domain.NewError(domain.ErrReadOnly, 405, "namespace is read-only")
		}
		ctx, cancel := context.WithTimeout(ctx, statementTimeout(cfg.QueryTimeout))
		defer cancel()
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
