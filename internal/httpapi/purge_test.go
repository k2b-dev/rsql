package httpapi

import (
	"context"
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
