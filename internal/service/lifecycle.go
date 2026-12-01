package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/k2b-dev/rsql/internal/domain"
)

func (s *Service) reserveNamespace(ctx context.Context, name, operation string) (func(), error) {
	release, err := s.ns.CloseAndReserve(ctx, name)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, domain.NewError(domain.ErrSQLTimeout, 408, "namespace "+operation+" timed out waiting for active operations or closing pools")
	}
	if err != nil {
		return nil, mapErr(err)
	}
	return release, nil
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Only known transient directories are swept. Tenant hash directories and
// registry rows are not enumerated, and unknown files and directories survive.
func cleanupStaging(dataDir string) error {
	for _, target := range []struct{ dir, prefix string }{
		{filepath.Join(dataDir, "namespaces", ".staging"), "duplicate-"},
		{filepath.Join(dataDir, "namespaces", ".staging"), "import-"},
		{filepath.Join(dataDir, "exports"), "export-"},
	} {
		dir, err := os.Open(target.dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("open staging directory: %w", err)
		}
		err = func() error {
			for {
				entries, err := dir.ReadDir(128)
				if err != nil && !errors.Is(err, io.EOF) {
					return err
				}
				for _, entry := range entries {
					if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), target.prefix) {
						continue
					}
					name := entry.Name()
					for _, suffix := range []string{"-journal", "-wal", "-shm"} {
						name = strings.TrimSuffix(name, suffix)
					}
					if strings.HasSuffix(name, ".db") {
						if err := os.Remove(filepath.Join(target.dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
							return err
						}
					}
				}
				if errors.Is(err, io.EOF) {
					return nil
				}
			}
		}()
		if err := errors.Join(err, dir.Close()); err != nil {
			return fmt.Errorf("clean staging directory: %w", err)
		}
	}
	return nil
}
