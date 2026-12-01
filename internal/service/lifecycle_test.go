package service

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
	"github.com/k2b-dev/rsql/internal/namespace"
	"github.com/k2b-dev/rsql/internal/store/control"
)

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
	select {
	case <-closing:
	case <-time.After(namespace.DefaultLifecycleTimeout):
		t.Fatal("import did not close target")
	}
	err := svc.WithNamespaceWrite("target", func(db *sql.DB) error {
		_, err := db.Exec("CREATE TABLE lost_write (value TEXT)")
		return err
	})
	assertDomainCode(t, err, domain.ErrConflict)
	resume()
	// Sending only the first byte leaves import waiting for the rest of the
	// upload after the old pools have fully closed, before either rename.
	// A mere close barrier cannot protect this window; the reservation must.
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
	err = svc.WithNamespaceWrite("target", func(db *sql.DB) error {
		_, err := db.Exec("CREATE TABLE lost_write_after_close (value TEXT)")
		return err
	})
	assertDomainCode(t, err, domain.ErrConflict)
	go func() {
		_, err := writer.Write(content[1:])
		uploaded <- errors.Join(err, writer.Close())
	}()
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
