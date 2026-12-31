package analytics

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/middleware"
)

// Middleware counts a finished registry response. The count is appended
// after the handler returns, and the append does not write to SQLite, so a
// docker pull is not waiting on the rollup.
func (b *Batcher) Middleware(next http.Handler) http.Handler {
	if b == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		ev, ok := observe(r, rec.status, rec.bytes, time.Now())
		if !ok {
			return
		}
		b.Record(ev)
	})
}

// observe decides whether a finished response is a pull, an egress-only
// blob read, or neither. now is the clock for the day bucket; live traffic
// uses the wall clock because the response just completed.
func observe(r *http.Request, status int, nbytes int64, now time.Time) (Event, bool) {
	if r.Method != http.MethodGet || status != http.StatusOK || nbytes < 0 {
		return Event{}, false
	}
	kind, repo, ref, ok := Classify(r.URL.Path)
	if !ok {
		return Event{}, false
	}
	return Event{
		RequestID: requestID(r),
		Repo:      repo,
		Ref:       ref,
		Kind:      kind,
		Bytes:     nbytes,
		At:        now.UTC(),
	}, true
}

func requestID(r *http.Request) string {
	if id, ok := middleware.RequestID(r.Context()); ok {
		return boundID(id)
	}
	if id := boundID(r.Header.Get(middleware.RequestIDHeader)); id != "" {
		return id
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return lineRequestID(r.Method + " " + r.URL.Path + " " + time.Now().UTC().Format(time.RFC3339Nano))
	}
	return hex.EncodeToString(buf[:])
}

// statusRecorder captures status and body bytes without holding the body.
// Flush and Unwrap stay intact so a streamed blob download still flushes
// and http.ResponseController can see the real writer.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
}

func (w *statusRecorder) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(p []byte) (int, error) {
	if !w.wrote {
		w.status = http.StatusOK
		w.wrote = true
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusRecorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusRecorder) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
