package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	driver "modernc.org/sqlite"
)

// Pause VACUUM after it has attached (and created) the output file, but
// before it starts copying. This exposes the lazy-open race without timing
// assumptions, large databases, or a production test hook.
func pauseDuplicate(t *testing.T, svc *Service, source string, fail bool) (<-chan struct{}, func()) {
	t.Helper()
	paused := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), statementTimeout(defaultNamespaceConfig().QueryTimeout))
	t.Cleanup(cancel)
	var releaseOnce, pauseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	if err := svc.WithNamespaceWrite(source, func(db *sql.DB) error {
		conn, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		return conn.Raw(func(raw any) error {
			registerer, ok := raw.(driver.AuthorizerRegisterer)
			if !ok {
				return fmt.Errorf("SQLite authorizer unavailable")
			}
			attached := false
			return registerer.RegisterAuthorizer(func(action driver.AuthorizerActionCode, a, b, database, origin string) driver.AuthorizerReturnCode {
				if action == driver.AuthAttach {
					attached = true
				}
				if attached && action == driver.AuthTransaction && strings.EqualFold(a, "BEGIN") {
					attached = false
					deny := false
					pauseOnce.Do(func() {
						close(paused)
						select {
						case <-release:
							deny = fail
						case <-ctx.Done():
							deny = true
						}
					})
					if deny {
						return driver.AuthorizerDeny
					}
				}
				return driver.AuthorizerOK
			})
		})
	}); err != nil {
		t.Fatal(err)
	}
	return paused, unblock
}

func TestDuplicateExcludesTargetRequests(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "source", Config: defaultNamespaceConfig()}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExecSQL(context.Background(), "source", sqlite.TransactionStatement{SQL: "CREATE TABLE items (value TEXT)"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExecSQL(context.Background(), "source", sqlite.TransactionStatement{SQL: "INSERT INTO items VALUES ('copied')"}); err != nil {
		t.Fatal(err)
	}
	paused, release := pauseDuplicate(t, svc, "source", false)
	done := make(chan error, 1)
	go func() {
		_, err := svc.DuplicateNamespace("source", "target")
		done <- err
	}()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("duplicate did not reach copy: %v", err)
	case <-time.After(statementTimeout(defaultNamespaceConfig().QueryTimeout)):
		t.Fatal("duplicate did not start")
	}
	// This is the writer from #17, scheduled in the file-creation window.
	_, requestErr := svc.ExecSQL(context.Background(), "target", sqlite.TransactionStatement{SQL: "INSERT INTO items VALUES ('racing')"})
	// The control plane, ordinary reads/writes, and SSE must all honor the
	// same reservation. In particular delete must not remove its registry row.
	for name, request := range map[string]func() error{
		"read": func() error { _, err := svc.TablesList("target"); return err },
		"write": func() error {
			return svc.CreateTableOrView("target", domain.TableCreateRequest{Type: "table", Name: "intruder"})
		},
		"get":            func() error { _, err := svc.GetNamespace("target"); return err },
		"configure":      func() error { _, err := svc.UpdateNamespaceConfig("target", defaultNamespaceConfig()); return err },
		"create":         func() error { _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "target"}); return err },
		"delete":         func() error { return svc.DeleteNamespace("target") },
		"duplicate into": func() error { _, err := svc.DuplicateNamespace("source", "target"); return err },
		"duplicate from": func() error { _, err := svc.DuplicateNamespace("target", "other_copy"); return err },
		"export":         func() error { _, err := svc.ExportNamespace("target"); return err },
		"import":         func() error { return svc.ImportNamespaceDB("target", strings.NewReader("invalid")) },
		"subscribe":      func() error { _, _, err := svc.Subscribe("target", nil); return err },
	} {
		t.Run(name, func(t *testing.T) {
			err := request()
			assertDomainCode(t, err, domain.ErrConflict)
			var domainErr *domain.Error
			if !errors.As(err, &domainErr) || domainErr.HTTPStatus != 409 {
				t.Fatalf("expected HTTP 409, got %v", err)
			}
			if domainErr.Message != "namespace name is busy; retry shortly" {
				t.Fatalf("busy name must be distinguishable from a constraint conflict: %s", domainErr.Message)
			}
		})
	}
	// Unrelated namespaces remain available while this copy is paused.
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "unrelated"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNamespace("unrelated"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(control.PathFor(svc.dataDir, "target")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete target was published: %v", err)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("duplicate under target pressure: %v (target request: %v)", err, requestErr)
		}
	case <-time.After(statementTimeout(defaultNamespaceConfig().QueryTimeout)):
		t.Fatal("duplicate did not finish")
	}
	assertDomainCode(t, requestErr, domain.ErrConflict)
	if err := svc.WithNamespaceRead("target", func(db *sql.DB) error {
		var value, integrity string
		var count int
		if err := db.QueryRow("PRAGMA quick_check").Scan(&integrity); err != nil {
			return err
		}
		if integrity != "ok" {
			return fmt.Errorf("target integrity: %s", integrity)
		}
		if err := db.QueryRow("SELECT value FROM items").Scan(&value); err != nil {
			return err
		}
		if value != "copied" {
			return fmt.Errorf("target value: %s", value)
		}
		if err := db.QueryRow("SELECT count(*) FROM items").Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("target row count: %d", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(control.PathFor(svc.dataDir, "target")); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteExcludesReopeningBeforeDuplicate(t *testing.T) {
	svc := newTestService(t)
	if err := svc.ns.Close(); err != nil {
		t.Fatal(err)
	}
	closing := make(chan struct{})
	resume := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), statementTimeout(defaultNamespaceConfig().QueryTimeout))
	defer cancel()
	var releaseOnce, closeOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(resume) }) }
	defer release()
	svc.ns = namespace.NewManager(namespace.Config{
		BeforeOpen: svc.beforeNamespaceOpen,
		OnWriteOpen: func(name, _ string, db *sql.DB) error {
			return configureNamespaceWrite(name, db)
		},
		OnWriteClose: func(name, _ string, _ *sql.DB) {
			if name == "target" {
				closeOnce.Do(func() {
					close(closing)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				})
			}
		},
	})
	for _, name := range []string{"source", "target"} {
		if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: name, Config: defaultNamespaceConfig()}); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- svc.DeleteNamespace("target") }()
	select {
	case <-closing:
	case <-ctx.Done():
		t.Fatal("delete did not close the target handle")
	}
	// CloseHandle used to allow a second handle to open here, before the file
	// was removed. That stale handle then blocked or corrupted the replacement.
	err := svc.WithNamespaceWrite("target", func(*sql.DB) error { return nil })
	assertDomainCode(t, err, domain.ErrConflict)
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("delete did not finish")
	}
	if _, err := svc.DuplicateNamespace("source", "target"); err != nil {
		t.Fatalf("replacement after delete: %v", err)
	}
	if _, err := svc.GetNamespace("target"); err != nil {
		t.Fatal(err)
	}
}

func TestFailedDuplicateReleasesTarget(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "source", Config: defaultNamespaceConfig()}); err != nil {
		t.Fatal(err)
	}
	paused, release := pauseDuplicate(t, svc, "source", true)
	done := make(chan error, 1)
	go func() {
		_, err := svc.DuplicateNamespace("source", "target")
		done <- err
	}()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("duplicate did not reach copy: %v", err)
	case <-time.After(statementTimeout(defaultNamespaceConfig().QueryTimeout)):
		t.Fatal("duplicate did not start")
	}
	release()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("injected copy failure succeeded")
		}
	case <-time.After(statementTimeout(defaultNamespaceConfig().QueryTimeout)):
		t.Fatal("failed duplicate did not finish")
	}
	_, err := svc.GetNamespace("target")
	assertDomainCode(t, err, domain.ErrNamespaceNotFound)
	_, err = svc.TablesList("target")
	assertDomainCode(t, err, domain.ErrNamespaceNotFound)
	path := control.PathFor(svc.dataDir, "target")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed duplicate left a target: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(svc.dataDir, "namespaces", ".staging", "duplicate-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("failed duplicate left temporary files %v: %v", files, err)
	}
	if _, err := svc.DuplicateNamespace("source", "target"); err != nil {
		t.Fatalf("retry after failed copy: %v", err)
	}
}
