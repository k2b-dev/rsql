package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/k2b-dev/rsql/internal/domain"
	"github.com/k2b-dev/rsql/internal/store/sqlite"
)

func TestPurgeHTTPAuthorizationMethodsAndErrors(t *testing.T) {
	h, svc := newAPIForTest(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "purged"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "readonly", Config: domain.NamespaceConfig{ReadOnly: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExecSQL(context.Background(), "purged", sqlite.TransactionStatement{SQL: `CREATE VIRTUAL TABLE search USING fts5(body)`}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/purged/purge", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 409 || body.Error != "fts_purge_disabled" {
		t.Fatalf("FTS purge requirement: %d %s %v", rec.Code, rec.Body.String(), err)
	}
	if _, err := svc.ExecSQL(context.Background(), "purged", sqlite.TransactionStatement{SQL: `DROP TABLE search`}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, ns, token string
		canceled          bool
		status            int
	}{
		{"POST", "purged", "", false, 401},
		{"POST", "purged", "wrong", false, 401},
		{"GET", "purged", "secret", false, 405},
		{"POST", "missing", "secret", false, 404},
		{"POST", "readonly", "secret", false, 204},
		{"POST", "purged", "secret", true, 408},
		{"POST", "purged", "secret", false, 204},
		{"POST", "purged", "secret", false, 204},
	} {
		req := httptest.NewRequest(tc.method, "/v1/"+tc.ns+"/purge", nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.canceled {
			ctx, cancel := context.WithCancel(req.Context())
			cancel()
			req = req.WithContext(ctx)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%s %s (canceled=%v): %d %s, want %d", tc.method, tc.ns, tc.canceled, rec.Code, rec.Body.String(), tc.status)
		}
		if rec.Code == http.StatusNoContent && rec.Body.Len() != 0 {
			t.Errorf("204 response has a body: %s", rec.Body.String())
		}
	}
}

func TestFTSSchemaAPICannotRetargetControlTriggers(t *testing.T) {
	h, svc := newAPIForTest(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "protected", Config: domain.NamespaceConfig{FTSSecureDelete: true}}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE switches(id INTEGER PRIMARY KEY)`,
		`CREATE TABLE foo(foo TEXT, rank INTEGER)`,
		`CREATE VIRTUAL TABLE search USING fts5(body)`,
		`CREATE TRIGGER disable_overwrites AFTER INSERT ON switches BEGIN INSERT INTO foo(foo,rank) VALUES('secure-delete',0); END`,
		`CREATE TRIGGER enable_overwrites AFTER DELETE ON switches BEGIN INSERT INTO foo(foo,rank) VALUES('secure-delete',1); END`,
	} {
		mustStatus(t, doReq(t, h, "POST", "/v1/protected/query/exec", map[string]any{"sql": query}, nil), 200)
	}
	mustStatus(t, doReq(t, h, "DELETE", "/v1/protected/tables/foo", nil, nil), 204)
	rec := doReq(t, h, "POST", "/v1/protected/tables/notes/indexes", map[string]any{"type": "fts", "name": "foo", "columns": []string{"body"}}, nil)
	var result struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != 400 || result.Error != "sql_forbidden" {
		t.Fatalf("control triggers retargeted: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	// The failing DDL is atomic: no FTS table may be published under foo.
	mustStatus(t, doReq(t, h, "GET", "/v1/protected/tables/foo", nil, nil), 404)
	mustStatus(t, doReq(t, h, "POST", "/v1/protected/purge", nil, nil), 204)
}

func TestFTSResidueSurvivesSchemaAPIRename(t *testing.T) {
	h, svc := newAPIForTest(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "late"}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`CREATE VIRTUAL TABLE search USING fts5(body)`,
		`INSERT INTO search(body) VALUES('historic residue')`,
		`DELETE FROM search`,
	} {
		mustStatus(t, doReq(t, h, "POST", "/v1/late/query/exec", map[string]any{"sql": query}, nil), 200)
	}
	cfg, err := svc.GetNamespaceConfig("late")
	if err != nil {
		t.Fatal(err)
	}
	cfg.FTSSecureDelete = true
	if _, err := svc.UpdateNamespaceConfig("late", cfg); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, doReq(t, h, "PUT", "/v1/late/tables/search", map[string]any{"rename": "renamed"}, nil), 200)
	// An unrelated DDL operation must not discard the renamed table's marker.
	mustStatus(t, doReq(t, h, "POST", "/v1/late/query/exec", map[string]any{"sql": `CREATE TABLE notes(body TEXT)`}, nil), 200)
	rec := doReq(t, h, "POST", "/v1/late/purge", nil, nil)
	var result struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != 409 || result.Error != "fts_residue" {
		t.Fatalf("renamed residue accepted: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
}

func TestPurgeHTTPUnprotectedFTSIsConflict(t *testing.T) {
	h, svc := newAPIForTest(t)
	if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: "protected", Config: domain.NamespaceConfig{FTSSecureDelete: true}}); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, doReq(t, h, "POST", "/v1/protected/query/exec", map[string]any{"sql": `CREATE VIRTUAL TABLE search USING fts5(body)`}, nil), 200)
	if err := svc.WithNamespaceWrite("protected", func(db *sql.DB) error {
		_, err := db.Exec(`INSERT INTO search(search,rank) VALUES('secure-delete',0)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, h, "POST", "/v1/protected/purge", nil, nil)
	var result struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != 409 || result.Error != "fts_residue" {
		t.Fatalf("unprotected FTS purge response: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
}
