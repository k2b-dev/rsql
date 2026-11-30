package httpapi

import (
	"errors"
	"io"
	"net/http"
	"time"
)

// Long transfers (database import and export, event streams) can outlast the
// server's whole-request ReadTimeout and WriteTimeout. They are bounded by
// progress instead: each read or write must finish within that timeout.

// errImportTooLarge reports an upload above Dependencies.MaxImportBytes.
var errImportTooLarge = errors.New("import exceeds the maximum import size")

type progressReader struct {
	r       io.Reader
	rc      *http.ResponseController
	timeout time.Duration
}

func (p progressReader) Read(b []byte) (int, error) {
	if p.timeout > 0 {
		_ = p.rc.SetReadDeadline(time.Now().Add(p.timeout))
	}
	n, err := p.r.Read(b)
	if err == io.EOF {
		// The server keeps reading in the background to notice a closed
		// connection; that read must not expire while the import is validated.
		_ = p.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// progressWriter hides io.ReaderFrom, so large copies arrive as bounded writes.
type progressWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

func (p progressWriter) Write(b []byte) (int, error) {
	extendWrite(p.rc, p.timeout)
	return p.ResponseWriter.Write(b)
}

func extendWrite(rc *http.ResponseController, timeout time.Duration) {
	if timeout > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(timeout))
	}
}

// maxBytesReader fails with errImportTooLarge after limit bytes. exceeded
// stays set because callers may replace the error with their own.
type maxBytesReader struct {
	r        io.Reader
	limit    int64
	exceeded bool
}

func (m *maxBytesReader) Read(b []byte) (int, error) {
	if m.limit <= 0 {
		var probe [1]byte
		if n, _ := m.r.Read(probe[:]); n > 0 {
			m.exceeded = true
			return 0, errImportTooLarge
		}
		return m.r.Read(b)
	}
	if int64(len(b)) > m.limit {
		b = b[:m.limit]
	}
	n, err := m.r.Read(b)
	m.limit -= int64(n)
	return n, err
}

// rejectRequestBody refuses a body on export and event-stream requests before
// they lift the read deadline: the server would otherwise wait without a bound
// for a body the client withholds. The connection closes after the reply, and
// the server's read deadline still bounds anything it reads meanwhile.
func rejectRequestBody(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength == 0 && len(r.TransferEncoding) == 0 {
		return false
	}
	w.Header().Set("Connection", "close")
	writeError(w, http.StatusBadRequest, "invalid_request", "this request does not accept a body")
	return true
}
