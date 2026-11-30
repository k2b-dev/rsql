package httpapi

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/k2b-dev/rsql/internal/domain"
	"github.com/k2b-dev/rsql/internal/observability"
	"github.com/k2b-dev/rsql/internal/service"
)

const transferTimeout = 300 * time.Millisecond

// newTransferServer runs the API behind real HTTP timeouts that are shorter
// than the transfers below.
func newTransferServer(t *testing.T, maxImport int64) (*httptest.Server, *service.Service) {
	t.Helper()
	svc, err := service.New(t.TempDir(), 0, 128, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	h := NewHandler(Dependencies{
		Token:          "secret",
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:        observability.NewMetrics(),
		Service:        svc,
		ReadTimeout:    transferTimeout,
		WriteTimeout:   transferTimeout,
		MaxImportBytes: maxImport,
	})
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout = transferTimeout
	srv.Config.WriteTimeout = transferTimeout
	srv.Start()
	t.Cleanup(srv.Close)
	for _, name := range []string{"source", "target"} {
		if _, err := svc.CreateNamespace(domain.NamespaceDefinition{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.CreateTableOrView("source", domain.TableCreateRequest{Type: "table", Name: "items", Columns: []domain.ColumnDefinition{{Name: "body", Type: "text"}}}); err != nil {
		t.Fatal(err)
	}
	return srv, svc
}

func authorized(req *http.Request) *http.Request {
	req.Header.Set("Authorization", "Bearer secret")
	return req
}

// slowReader delivers its content in small pieces with pauses, so the whole
// transfer takes several times the server timeouts while every read progresses.
type slowReader struct {
	r     io.Reader
	chunk int
	pause time.Duration
}

func (s *slowReader) Read(p []byte) (int, error) {
	time.Sleep(s.pause)
	if len(p) > s.chunk {
		p = p[:s.chunk]
	}
	return s.r.Read(p)
}

func exportSource(t *testing.T, svc *service.Service) []byte {
	t.Helper()
	path, err := svc.ExportNamespace("source")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func multipartFile(t *testing.T, name string, content []byte) (*bytes.Buffer, string) {
	t.Helper()
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(content)
	_ = mw.Close()
	return &form, mw.FormDataContentType()
}

func TestSlowImportOutlastsRequestTimeouts(t *testing.T) {
	srv, svc := newTransferServer(t, 1<<30)
	form, contentType := multipartFile(t, "db.db", exportSource(t, svc))
	chunk := form.Len()/10 + 1 // ten reads, about 1 s in total
	req := authorized(httptest.NewRequest(http.MethodPost, srv.URL+"/v1/namespaces/target/import", &slowReader{r: form, chunk: chunk, pause: 100 * time.Millisecond}))
	req.RequestURI = ""
	req.Header.Set("Content-Type", contentType)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("slow import: %d %s", resp.StatusCode, body)
	}
	if err := svc.AssertTableOrViewExists("target", "items"); err != nil {
		t.Fatalf("imported schema: %v", err)
	}
}

func TestImportLargerThanMaximumIsRejected(t *testing.T) {
	srv, svc := newTransferServer(t, 4096)
	form, contentType := multipartFile(t, "db.db", exportSource(t, svc))
	req := authorized(httptest.NewRequest(http.MethodPost, srv.URL+"/v1/namespaces/target/import", form))
	req.RequestURI = ""
	req.Header.Set("Content-Type", contentType)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(body), "import_too_large") {
		t.Fatalf("oversized import: %d %s", resp.StatusCode, body)
	}
}

func TestSlowExportOutlastsRequestTimeouts(t *testing.T) {
	srv, svc := newTransferServer(t, 1<<30)
	if _, err := svc.InsertRows("source", "items", []map[string]any{{"body": strings.Repeat("x", 4<<20)}, {"body": strings.Repeat("y", 4<<20)}}, "", nil); err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(authorized(must(http.NewRequest(http.MethodGet, srv.URL+"/v1/namespaces/source/export", nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Read 256 KiB, then pause briefly: the transfer outlasts the timeout
	// several times while no single server write waits close to it.
	buf := make([]byte, 256<<10)
	var n int
	start := time.Now()
	for {
		read, err := io.ReadFull(resp.Body, buf)
		n += read
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			t.Fatalf("slow export after %d bytes: %v", n, err)
		}
		time.Sleep(40 * time.Millisecond)
	}
	if resp.StatusCode != http.StatusOK || int64(n) != resp.ContentLength || n < 8<<20 {
		t.Fatalf("slow export: status %d, %d of %d bytes", resp.StatusCode, n, resp.ContentLength)
	}
	if elapsed := time.Since(start); elapsed < 3*transferTimeout {
		t.Fatalf("export finished in %v; the test must outlast the timeout", elapsed)
	}
}

func TestEventStreamOutlastsRequestTimeouts(t *testing.T) {
	srv, svc := newTransferServer(t, 1<<30)
	resp, err := srv.Client().Do(authorized(must(http.NewRequest(http.MethodGet, srv.URL+"/v1/source/subscribe?tables=items", nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := make(chan string, 16)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()
	time.Sleep(3 * transferTimeout)
	if _, err := svc.InsertRows("source", "items", []map[string]any{{"body": "late"}}, "", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("event stream closed before the event")
			}
			if strings.HasPrefix(line, "event: insert") {
				return
			}
		case <-deadline:
			t.Fatal("no event after the request timeouts")
		}
	}
}

func must(req *http.Request, err error) *http.Request {
	if err != nil {
		panic(err)
	}
	return req
}
