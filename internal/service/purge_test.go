package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
	"github.com/k2b-dev/rsql/internal/store/control"
	"github.com/k2b-dev/rsql/internal/store/sqlite"
)

func TestPurgeOverwritesDeletedContentAndExports(t *testing.T) {
	for _, mode := range []string{"wal", "persist", "delete", "truncate", "memory"} {
		t.Run(mode, func(t *testing.T) { testPurgeOverwritesDeletedContentAndExports(t, mode) })
	}
}

func testPurgeOverwritesDeletedContentAndExports(t *testing.T, mode string) {
	for _, api := range []string{"rows", "sql"} {
		for _, mutation := range []string{"delete", "null"} {
			t.Run(api+"/"+mutation, func(t *testing.T) {
				svc := newTestService(t)
				const ns = "purged"
				if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: ns, Config: domain.NamespaceConfig{JournalMode: mode, FTSSecureDelete: true}}); err != nil {
					t.Fatal(err)
				}
				exec := func(q string, params ...any) {
					t.Helper()
					if _, err := svc.ExecSQL(context.Background(), ns, sqlite.TransactionStatement{SQL: q, Params: params}); err != nil {
						t.Fatal(err)
					}
				}
				exec(`CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT, large TEXT, created_at TEXT, updated_at TEXT)`)
				exec(`CREATE INDEX notes_body ON notes(body)`)
				if api == "rows" {
					if err := svc.CreateIndex(ns, "notes", domain.IndexCreateRequest{Type: "fts", Columns: []string{"body"}}); err != nil {
						t.Fatal(err)
					}
				}
				const pattern = "rsqluniquedeletedcontentabcdefghijklm"
				if api == "sql" {
					exec(`INSERT INTO notes(id, body, large) VALUES(1, ?, ?), (2, 'kept', 'kept')`, pattern, strings.Repeat(pattern, 1024))
				} else if _, err := svc.InsertRows(ns, "notes", []map[string]any{{"id": 1, "body": pattern, "large": strings.Repeat(pattern, 1024)}, {"id": 2, "body": "kept", "large": "kept"}}, "", nil); err != nil {
					t.Fatal(err)
				}
				if err := svc.Purge(context.Background(), ns); err != nil {
					t.Fatal(err)
				}
				path := control.PathFor(svc.dataDir, ns)
				initial, err := os.ReadFile(path)
				if err != nil || !bytes.Contains(initial, []byte(pattern)) {
					t.Fatalf("fixture did not persist its pattern: %v", err)
				}
				if mode == "wal" {
					// Put a fresh copy in committed WAL frames after the initial
					// checkpoint. The later deletion must leave these older frames
					// present until purge; testing an empty WAL would miss regressions.
					if api == "sql" {
						exec(`UPDATE notes SET body='temporary', large='temporary' WHERE id=1`)
						exec(`UPDATE notes SET body=?, large=? WHERE id=1`, pattern, strings.Repeat(pattern, 1024))
					} else {
						for _, values := range []map[string]any{{"body": "temporary", "large": "temporary"}, {"body": pattern, "large": strings.Repeat(pattern, 1024)}} {
							if _, err := svc.UpdateRow(ns, "notes", 1, values, "", nil); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				if api == "sql" {
					if mutation == "delete" {
						exec(`DELETE FROM notes WHERE id=1`)
					} else {
						exec(`UPDATE notes SET body=NULL, large=NULL WHERE id=1`)
					}
				} else if mutation == "delete" {
					if _, err := svc.DeleteRow(ns, "notes", 1, "", nil); err != nil {
						t.Fatal(err)
					}
				} else if _, err := svc.UpdateRow(ns, "notes", 1, map[string]any{"body": nil, "large": nil}, "", nil); err != nil {
					t.Fatal(err)
				}
				if mode == "wal" {
					wal, err := os.ReadFile(path + "-wal")
					if err != nil || !bytes.Contains(wal, []byte(pattern)) {
						t.Fatalf("fixture has no old pattern in WAL before purge: %v", err)
					}
				}
				if err := svc.Purge(context.Background(), ns); err != nil {
					t.Fatal(err)
				}
				for _, suffix := range []string{"", "-wal", "-journal"} {
					content, err := os.ReadFile(path + suffix)
					if errors.Is(err, os.ErrNotExist) && suffix != "" {
						continue
					}
					if err != nil {
						t.Fatal(err)
					}
					if bytes.Contains(content, []byte(pattern)) {
						t.Errorf("deleted pattern remains in database%s", suffix)
					}
					if suffix != "" && len(content) != 0 {
						t.Errorf("journal %s not truncated: %d bytes", suffix, len(content))
					}
				}
				export, err := svc.ExportNamespace(ns)
				if err != nil {
					t.Fatal(err)
				}
				content, err := os.ReadFile(export)
				if err != nil || bytes.Contains(content, []byte(pattern)) {
					t.Fatalf("post-purge export contains deleted bytes: %v", err)
				}
				result, err := svc.Transaction(context.Background(), ns, sqlite.TransactionRequest{Statements: []sqlite.TransactionStatement{{SQL: `SELECT body FROM notes WHERE id=2`, Mode: "query"}}})
				if err != nil || (*result.Results[0].Data)[0]["body"] != "kept" {
					t.Fatalf("live row changed: %v %v", result, err)
				}
				if !t.Failed() {
					t.Log("unique pattern absent from database, WAL and post-purge export; live row retained")
				}
			})
		}
	}
}

func TestPurgeAllowsReadOnlyAndHonorsWriterCancellation(t *testing.T) {
	svc := newTestService(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "readonly", Config: domain.NamespaceConfig{ReadOnly: true}}); err != nil {
		t.Fatal(err)
	}
	var e *domain.Error
	if err := svc.Purge(context.Background(), "readonly"); err != nil {
		t.Fatalf("read-only namespace maintenance: %v", err)
	}
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "waiting"}); err != nil {
		t.Fatal(err)
	}
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- svc.WithNamespaceWrite("waiting", func(*sql.DB) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	err := svc.Purge(ctx, "waiting")
	close(release)
	if waitErr := <-done; waitErr != nil {
		t.Fatal(waitErr)
	}
	if !errors.As(err, &e) || e.Code != domain.ErrSQLTimeout {
		t.Fatalf("writer admission must be cancelable: %v", err)
	}
	if err := svc.Purge(context.Background(), "waiting"); err != nil {
		t.Fatalf("retry after canceled admission: %v", err)
	}
}
