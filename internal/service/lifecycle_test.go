package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
	"github.com/k2b-dev/rsql/internal/namespace"
	"github.com/k2b-dev/rsql/internal/store/control"
	"github.com/k2b-dev/rsql/internal/store/sqlite"
)

func seedOldNamespaceWAL(t *testing.T, svc *Service) {
	t.Helper()
	if err := svc.WithNamespaceWrite("target", func(db *sql.DB) error {
		if _, err := db.Exec("CREATE TABLE old_rows (v TEXT)"); err != nil {
			return err
		}
		for i := range 200 {
			if _, err := db.Exec("INSERT INTO old_rows VALUES (?)", fmt.Sprintf("%0500d", i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// This opens the separate SQL pool with mode=ro, alongside the writer.
	if _, err := svc.Query("target", sqlite.QueryRequest{SQL: "SELECT count(*) FROM old_rows"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(control.PathFor(svc.dataDir, "target") + "-wal")
	if err != nil || info.Size() == 0 {
		t.Fatalf("fixture did not leave committed WAL frames: %v", err)
	}
}

func TestDeleteCorruptNamespace(t *testing.T) {
	for _, kind := range []string{"not a database", "corrupt page"} {
		t.Run(kind, func(t *testing.T) {
			svc := newTestService(t)
			if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "target", Config: defaultNamespaceConfig()}); err != nil {
				t.Fatal(err)
			}
			if err := svc.ns.CloseHandle("target"); err != nil {
				t.Fatal(err)
			}
			path := control.PathFor(svc.dataDir, "target")
			content := []byte("not a sqlite database")
			if kind == "corrupt page" {
				var err error
				content, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				content[100] = 0xff // Invalid page-one b-tree type, with a valid file header.
			}
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, suffix := range []string{"-wal", "-shm"} {
				if err := os.WriteFile(path+suffix, []byte("leftover"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := svc.DeleteNamespace("target"); err != nil {
				t.Fatalf("corruption must not make a namespace undeletable: %v", err)
			}
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("delete left namespace file %s: %v", suffix, err)
				}
			}
			if _, err := svc.registry.Get("target"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("delete retained registry entry: %v", err)
			}
		})
	}
}

func TestProvisioningDiscardsLegacySidecars(t *testing.T) {
	for _, operation := range []string{"duplicate", "create"} {
		t.Run(operation, func(t *testing.T) {
			svc := newTestService(t)
			importFixture(t, svc)
			seedOldNamespaceWAL(t, svc)
			path := control.PathFor(svc.dataDir, "target")
			legacy := make(map[string][]byte)
			for _, suffix := range []string{"-wal", "-shm"} {
				data, err := os.ReadFile(path + suffix)
				if err != nil {
					t.Fatal(err)
				}
				legacy[suffix] = data
			}
			if err := svc.DeleteNamespace("target"); err != nil {
				t.Fatal(err)
			}
			// Simulate an older server that unlinked the database but left its
			// committed WAL and shared-memory index next to the reusable path.
			for suffix, data := range legacy {
				if err := os.WriteFile(path+suffix, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			if operation == "duplicate" {
				_, err = svc.DuplicateNamespace("source", "target")
			} else {
				_, err = svc.CreateNamespace(domain.NamespaceDefinition{Name: "target", Config: defaultNamespaceConfig()})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.WithNamespaceRead("target", func(db *sql.DB) error {
				var integrity string
				if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
					return err
				}
				if integrity != "ok" {
					return fmt.Errorf("legacy WAL corrupted new namespace: %s", integrity)
				}
				var old, copied int
				if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='old_rows'").Scan(&old); err != nil {
					return err
				}
				if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='people'").Scan(&copied); err != nil {
					return err
				}
				wantCopied := 0
				if operation == "duplicate" {
					wantCopied = 1
				}
				if old != 0 || copied != wantCopied {
					return fmt.Errorf("legacy WAL changed new schema: old_rows=%d people=%d", old, copied)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDuplicatePreservesUnexpectedTargetFiles(t *testing.T) {
	svc := newTestService(t)
	importFixture(t, svc)
	seedOldNamespaceWAL(t, svc)
	path := control.PathFor(svc.dataDir, "target")
	files := make(map[string][]byte)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		files[suffix] = data
	}
	if err := svc.DeleteNamespace("target"); err != nil {
		t.Fatal(err)
	}
	// An unregistered database must retain both its file and committed WAL,
	// even though the registry permits reusing its name.
	for suffix, data := range files {
		if err := os.WriteFile(path+suffix, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err := svc.DuplicateNamespace("source", "target")
	assertDomainCode(t, err, domain.ErrConflict)
	for suffix, want := range files {
		got, err := os.ReadFile(path + suffix)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("duplicate changed unexpected target file %s: %v", suffix, err)
		}
	}
	if _, err := svc.registry.Get("target"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed duplicate left a registry entry: %v", err)
	}
}

func TestReplacementDiscardsOldNamespaceWAL(t *testing.T) {
	for _, operation := range []string{"import", "delete then duplicate", "delete then create"} {
		t.Run(operation, func(t *testing.T) {
			svc := newTestService(t)
			content := importFixture(t, svc)
			seedOldNamespaceWAL(t, svc)
			path := control.PathFor(svc.dataDir, "target")
			if operation == "import" {
				if err := svc.ImportNamespaceDB("target", bytes.NewReader(content)); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := svc.DeleteNamespace("target"); err != nil {
					t.Fatal(err)
				}
				for _, suffix := range []string{"", "-wal", "-shm"} {
					if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("delete left namespace file %s: %v", suffix, err)
					}
				}
				var err error
				if operation == "delete then duplicate" {
					_, err = svc.DuplicateNamespace("source", "target")
				} else {
					_, err = svc.CreateNamespace(domain.NamespaceDefinition{Name: "target", Config: defaultNamespaceConfig()})
				}
				if err != nil {
					t.Fatal(err)
				}
				if operation == "delete then create" {
					if err := svc.ns.CloseHandle("target"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if info, err := os.Stat(path + "-wal"); err == nil && info.Size() != 0 {
				t.Fatalf("old WAL survived replacement: %d bytes", info.Size())
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if err := svc.WithNamespaceRead("target", func(db *sql.DB) error {
				var integrity string
				if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
					return err
				}
				if integrity != "ok" {
					return fmt.Errorf("replacement integrity: %s", integrity)
				}
				var old, imported int
				if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='old_rows'").Scan(&old); err != nil {
					return err
				}
				if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='people'").Scan(&imported); err != nil {
					return err
				}
				wantImported := 1
				if operation == "delete then create" {
					wantImported = 0
				}
				if old != 0 || imported != wantImported {
					return fmt.Errorf("old WAL contaminated replacement: old_rows=%d people=%d", old, imported)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNamespaceReplacementRequiresCompleteCheckpoint(t *testing.T) {
	for _, operation := range []string{"import", "delete"} {
		t.Run(operation, func(t *testing.T) {
			svc := newTestService(t)
			content := importFixture(t, svc)
			seedOldNamespaceWAL(t, svc)
			path := control.PathFor(svc.dataDir, "target")
			// An independent read-only snapshot prevents TRUNCATE from resetting
			// the WAL. SQLite reports busy in its result row, without an SQL error.
			reader, err := sqlite.OpenSQLPool(path, true, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			ctx, cancel := context.WithTimeout(context.Background(), namespace.DefaultLifecycleTimeout)
			defer cancel()
			tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var count int
			if err := tx.QueryRow("SELECT count(*) FROM old_rows").Scan(&count); err != nil {
				t.Fatal(err)
			}
			replace := func() error {
				if operation == "import" {
					return svc.ImportNamespaceDB("target", bytes.NewReader(content))
				}
				return svc.DeleteNamespace("target")
			}
			err = replace()
			var e *domain.Error
			if !errors.As(err, &e) || e.Code != domain.ErrDatabaseBusy || e.HTTPStatus != 503 {
				t.Fatalf("incomplete checkpoint must reject replacement with 503: %v", err)
			}
			if _, err := svc.registry.Get("target"); err != nil {
				t.Fatalf("failed checkpoint removed registry row: %v", err)
			}
			if err := svc.WithNamespaceRead("target", func(db *sql.DB) error {
				if err := db.QueryRow("SELECT count(*) FROM old_rows").Scan(&count); err != nil {
					return err
				}
				if count != 200 {
					t.Fatalf("failed checkpoint lost committed rows: %d", count)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}
			if err := replace(); err != nil {
				t.Fatalf("retry after the snapshot finishes: %v", err)
			}
		})
	}
}

func pausedTargetClose(t *testing.T, svc *Service, maxRetained int) (<-chan struct{}, func()) {
	t.Helper()
	if err := svc.ns.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), namespace.DefaultLifecycleTimeout)
	t.Cleanup(cancel)
	closing, resume := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(resume) }) }
	t.Cleanup(release)
	svc.ns = namespace.NewManager(namespace.Config{
		MaxRetained: maxRetained,
		BeforeOpen:  svc.beforeNamespaceOpen,
		OnWriteOpen: func(name, _ string, db *sql.DB) error { return configureNamespaceWrite(name, db) },
		OnWriteClose: func(name, _ string, _ *sql.DB) {
			if name == "target" {
				once.Do(func() {
					close(closing)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				})
			}
		},
	})
	return closing, release
}

func TestDeleteWaitsForEvictionAndTimeoutPreservesNamespace(t *testing.T) {
	svc := newTestService(t)
	for _, name := range []string{"source", "target"} {
		if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: name, Config: defaultNamespaceConfig()}); err != nil {
			t.Fatal(err)
		}
		if err := svc.WithNamespaceWrite(name, func(db *sql.DB) error {
			_, err := db.Exec("CREATE TABLE items (value TEXT); INSERT INTO items VALUES (?)", name)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	closing, resume := pausedTargetClose(t, svc, 1)
	if err := svc.WithNamespaceWrite("target", func(db *sql.DB) error {
		_, err := db.Exec("INSERT INTO items VALUES ('old WAL')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	evicted := make(chan error, 1)
	go func() { evicted <- svc.WithNamespaceRead("source", func(*sql.DB) error { return nil }) }()
	select {
	case <-closing:
	case <-time.After(namespace.DefaultLifecycleTimeout):
		t.Fatal("eviction did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	err := svc.deleteNamespace(ctx, "target")
	cancel()
	var e *domain.Error
	if !errors.As(err, &e) || e.HTTPStatus != 408 || !strings.Contains(e.Message, "namespace deletion timed out") {
		t.Fatalf("delete did not time out while the old pool was closing: %v", err)
	}
	path := control.PathFor(svc.dataDir, "target")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("timed-out delete removed the database: %v", err)
	}
	if _, err := svc.registry.Get("target"); err != nil {
		t.Fatalf("timed-out delete removed the registry row: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		if err := svc.DeleteNamespace("target"); err != nil {
			done <- err
			return
		}
		_, err := svc.DuplicateNamespace("source", "target")
		done <- err
	}()
	resume()
	for _, result := range []<-chan error{evicted, done} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(namespace.DefaultLifecycleTimeout):
			t.Fatal("replacement did not finish")
		}
	}
	if err := svc.WithNamespaceWrite("target", func(db *sql.DB) error {
		_, err := db.Exec("INSERT INTO items VALUES ('fresh WAL')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.WithNamespaceRead("target", func(db *sql.DB) error {
		var values, integrity string
		if err := db.QueryRow("SELECT group_concat(value, ',') FROM items").Scan(&values); err != nil {
			return err
		}
		if values != "source,fresh WAL" {
			t.Fatalf("old WAL contaminated replacement: %s", values)
		}
		if err := db.QueryRow("PRAGMA quick_check").Scan(&integrity); err != nil {
			return err
		}
		if integrity != "ok" {
			t.Fatalf("replacement integrity: %s", integrity)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestImportReservesTargetThroughReplacement(t *testing.T) {
	svc := newTestService(t)
	content := importFixture(t, svc)
	closing, resume := pausedTargetClose(t, svc, 128)
	if err := svc.WithNamespaceWrite("target", func(*sql.DB) error { return nil }); err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	done := make(chan error, 1)
	go func() {
		defer reader.Close()
		done <- svc.ImportNamespaceDB("target", reader)
	}()
	// Pause the upload after its first byte. Requests and configuration updates
	// must keep working until the completed file is ready for replacement.
	uploaded := make(chan error, 1)
	go func() { _, err := writer.Write(content[:1]); uploaded <- err }()
	select {
	case err := <-uploaded:
		if err != nil {
			t.Fatal(err)
		}
	case <-closing:
		t.Fatal("import reserved the namespace before receiving the upload")
	case <-time.After(namespace.DefaultLifecycleTimeout):
		t.Fatal("import did not start receiving its upload")
	}
	if err := svc.WithNamespaceWrite("target", func(db *sql.DB) error {
		_, err := db.Exec("CREATE TABLE during_upload (value TEXT)")
		return err
	}); err != nil {
		t.Fatalf("upload blocked an ordinary request: %v", err)
	}
	cfg, err := svc.GetNamespaceConfig("target")
	if err != nil {
		t.Fatal(err)
	}
	cfg.QueryTimeout = 4321
	cfg.MaxDBSize = 4 << 20
	if _, err := svc.UpdateNamespaceConfig("target", cfg); err != nil {
		t.Fatalf("upload blocked a config update: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(svc.dataDir, "namespaces", ".staging", "import-*.db"))
	if err != nil || len(files) != 1 {
		t.Fatalf("upload must use private import staging: %v, %v", files, err)
	}
	go func() {
		_, err := writer.Write(content[1:])
		uploaded <- errors.Join(err, writer.Close())
	}()
	select {
	case <-closing:
	case <-time.After(namespace.DefaultLifecycleTimeout):
		t.Fatal("import did not close target for replacement")
	}
	err = svc.WithNamespaceWrite("target", func(db *sql.DB) error {
		_, err := db.Exec("CREATE TABLE lost_write (value TEXT)")
		return err
	})
	assertDomainCode(t, err, domain.ErrConflict)
	if _, err := os.Stat(control.PathFor(svc.dataDir, "target")); err != nil {
		t.Fatalf("replacement removed the old path before publication: %v", err)
	}
	resume()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(namespace.DefaultLifecycleTimeout):
		t.Fatal("import did not finish")
	}
	select {
	case err := <-uploaded:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(namespace.DefaultLifecycleTimeout):
		t.Fatal("import upload did not finish")
	}
	current, err := svc.GetNamespaceConfig("target")
	if err != nil {
		t.Fatal(err)
	}
	if current.QueryTimeout != cfg.QueryTimeout || current.MaxDBSize != cfg.MaxDBSize {
		t.Fatalf("import overwrote a config update made during upload: %+v", current)
	}
	if _, err := os.Stat(files[0]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed import left its staging file: %v", err)
	}
	if _, err := svc.InsertRows("target", "people", []map[string]any{{"name": "persisted"}}, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.ns.CloseHandle("target"); err != nil {
		t.Fatal(err)
	}
	if err := svc.WithNamespaceRead("target", func(db *sql.DB) error {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM people WHERE name='persisted'").Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			t.Fatalf("post-import write was lost: %d", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestImportRechecksNamespaceAfterUpload(t *testing.T) {
	for _, change := range []string{"deleted", "recreated", "quota reduced"} {
		t.Run(change, func(t *testing.T) {
			svc := newTestService(t)
			content := importFixture(t, svc)
			reader, writer := io.Pipe()
			t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
			done := make(chan error, 1)
			go func() {
				defer reader.Close()
				done <- svc.ImportNamespaceDB("target", reader)
			}()
			uploaded := make(chan error, 1)
			go func() { _, err := writer.Write(content[:1]); uploaded <- err }()
			select {
			case err := <-uploaded:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(namespace.DefaultLifecycleTimeout):
				t.Fatal("import did not start receiving its upload")
			}
			want := domain.ErrNamespaceNotFound
			if change == "deleted" || change == "recreated" {
				if err := svc.DeleteNamespace("target"); err != nil {
					t.Fatalf("upload blocked deletion: %v", err)
				}
				if change == "recreated" {
					if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "target", Config: defaultNamespaceConfig()}); err != nil {
						t.Fatal(err)
					}
					want = domain.ErrConflict
				}
			} else {
				cfg, err := svc.GetNamespaceConfig("target")
				if err != nil {
					t.Fatal(err)
				}
				// The empty target fits, but the imported fixture needs at least
				// one more SQLite page than this new quota permits.
				cfg.MaxDBSize = int64(len(content)) - 4096
				if _, err := svc.UpdateNamespaceConfig("target", cfg); err != nil {
					t.Fatal(err)
				}
				want = domain.ErrQuotaExceeded
			}
			go func() {
				_, err := writer.Write(content[1:])
				uploaded <- errors.Join(err, writer.Close())
			}()
			select {
			case err := <-done:
				assertDomainCode(t, err, want)
			case <-time.After(namespace.DefaultLifecycleTimeout):
				t.Fatal("import did not finish")
			}
			select {
			case err := <-uploaded:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(namespace.DefaultLifecycleTimeout):
				t.Fatal("upload did not finish")
			}
			path := control.PathFor(svc.dataDir, "target")
			if change == "deleted" {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("import resurrected deleted namespace file: %v", err)
				}
				if _, err := svc.registry.Get("target"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("import resurrected deleted registry row: %v", err)
				}
			} else if err := svc.WithNamespaceRead("target", func(db *sql.DB) error {
				var count int
				if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='people'").Scan(&count); err != nil {
					return err
				}
				if count != 0 {
					t.Fatal("over-quota import replaced the current file")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
