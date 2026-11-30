package httpapi

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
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
	return newTransferServerWithTimeout(t, maxImport, transferTimeout)
}

func newTransferServerWithTimeout(t *testing.T, maxImport int64, timeout time.Duration) (*httptest.Server, *service.Service) {
	return newTransferServerWith(t, maxImport, timeout, false)
}

func newTransferServerWith(t *testing.T, maxImport int64, timeout time.Duration, http2 bool) (*httptest.Server, *service.Service) {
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
		ReadTimeout:    timeout,
		WriteTimeout:   timeout,
		MaxImportBytes: maxImport,
	})
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout = timeout
	srv.Config.WriteTimeout = timeout
	// As in production (idle-timeout-ms): without it Go applies ReadTimeout to
	// the keep-alive wait that starts while a slow client still drains the
	// last response bytes.
	srv.Config.IdleTimeout = time.Minute
	if http2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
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
	// A single export write can wait for the client to drain socket buffers;
	// under a loaded race run that wait alone can approach 300 ms.
	const timeout = time.Second
	srv, svc := newTransferServerWithTimeout(t, 1<<30, timeout)
	if _, err := svc.InsertRows("source", "items", []map[string]any{{"body": strings.Repeat("x", 4<<20)}, {"body": strings.Repeat("y", 4<<20)}}, "", nil); err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(authorized(must(http.NewRequest(http.MethodGet, srv.URL+"/v1/namespaces/source/export", nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Read 128 KiB, then pause briefly: the transfer outlasts the timeout
	// several times while no single server write waits close to it.
	buf := make([]byte, 128<<10)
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
		time.Sleep(60 * time.Millisecond)
	}
	if resp.StatusCode != http.StatusOK || int64(n) != resp.ContentLength || n < 8<<20 {
		t.Fatalf("slow export: status %d, %d of %d bytes", resp.StatusCode, n, resp.ContentLength)
	}
	if elapsed := time.Since(start); elapsed < 2*timeout {
		t.Fatalf("export finished in %v; the test must outlast the timeout", elapsed)
	}
}

func TestEventStreamOutlastsRequestTimeouts(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "http1", true: "http2"}[http2], func(t *testing.T) {
			testEventStreamOutlastsRequestTimeouts(t, http2)
		})
	}
}

// Under HTTP/2 a write deadline left armed after a message resets the stream
// while it waits for the next one; it must cover only each write and flush.
func testEventStreamOutlastsRequestTimeouts(t *testing.T, http2 bool) {
	srv, svc := newTransferServerWith(t, 1<<30, transferTimeout, http2)
	resp, err := srv.Client().Do(authorized(must(http.NewRequest(http.MethodGet, srv.URL+"/v1/source/subscribe?tables=items", nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if http2 && resp.ProtoMajor != 2 {
		t.Fatalf("protocol %s, want HTTP/2", resp.Proto)
	}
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

// A body on an export or event-stream request is refused before the handler
// lifts the read deadline, so a withheld body cannot hold the handler.
func TestLongTransfersRefuseWithheldBodies(t *testing.T) {
	srv, _ := newTransferServer(t, 1<<30)
	addr := strings.TrimPrefix(srv.URL, "http://")
	for _, path := range []string{"/v1/namespaces/source/export", "/v1/source/subscribe"} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		// Announce one body byte and never send it.
		if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: rsql\r\nAuthorization: Bearer secret\r\nContent-Length: 1\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%s: no response: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !resp.Close {
			t.Fatalf("%s: status %d, close %v", path, resp.StatusCode, resp.Close)
		}
		// The server ends the connection instead of waiting for the byte.
		if _, err := conn.Read(make([]byte, 1)); err == nil {
			t.Fatalf("%s: connection stayed open", path)
		} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatalf("%s: connection still open after 3 s", path)
		}
		_ = conn.Close()
	}
}
