package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/BRAVO68WEB/wharf/internal/db"
)

// errAfter returns err once data is exhausted. io.Copy treats that as a
// failed chunk rather than a clean EOF.
type errAfter struct {
	rest []byte
	err  error
}

func (e *errAfter) Read(p []byte) (int, error) {
	if len(e.rest) == 0 {
		return 0, e.err
	}
	n := copy(p, e.rest)
	e.rest = e.rest[n:]
	if len(e.rest) == 0 {
		return n, e.err
	}
	return n, nil
}

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func uploadLog(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("log line %s: %v", line, err)
		}
		if _, ok := rec["upload_uuid"]; ok {
			return rec
		}
	}
	t.Fatalf("no upload log in %s", buf.String())
	return nil
}

func sessionUpload(t *testing.T, q db.Querier, loc string) db.Upload {
	t.Helper()
	uuid := loc[strings.LastIndex(loc, "/")+1:]
	sess, err := q.GetUpload(t.Context(), uuid)
	if err != nil {
		t.Fatalf("GetUpload: %v", err)
	}
	return sess
}

func Test_UploadChunked_when_Interrupted_then_RetryDoesNotDuplicate(t *testing.T) {
	h, q, _ := uploadTestRouter(t)
	loc := uploadTestSession(t, h)
	logs := captureSlog(t)

	req := httptest.NewRequest(http.MethodPatch, loc, &errAfter{rest: []byte("HELL"), err: io.ErrUnexpectedEOF})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 499 {
		t.Fatalf("interrupted patch = %d, want 499 (body %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "BLOB_UPLOAD_INVALID") {
		t.Fatalf("body = %s, want BLOB_UPLOAD_INVALID", rec.Body.String())
	}
	fields := uploadLog(t, logs)
	sess := sessionUpload(t, q, loc)
	if fields["upload_uuid"] != sess.Uuid || fields["repo"] != "test" {
		t.Fatalf("log = %#v, want uuid %s repo test", fields, sess.Uuid)
	}
	if fields["bytes_received"] != float64(4) {
		t.Fatalf("bytes_received = %v, want 4", fields["bytes_received"])
	}
	if !strings.Contains(fields["err"].(string), "unexpected EOF") {
		t.Fatalf("err = %v", fields["err"])
	}
	if fields["level"] != "WARN" {
		t.Fatalf("level = %v, want WARN", fields["level"])
	}

	status := serve(t, h, http.MethodGet, loc, nil)
	if status.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", status.Code)
	}
	assertHeader(t, status.Header(), "Range", "0-0")
	if info, err := os.Stat(sess.TempPath); err != nil || info.Size() != 0 {
		t.Fatalf("spool size = %v, %v; want 0", info, err)
	}

	rec = uploadTestBody(t, h, http.MethodPatch, loc, "hello", map[string]string{"Content-Range": "0-4"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("retry patch = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	body := []byte("hello")
	rec = uploadTestBody(t, h, http.MethodPut, loc+"?digest="+digestOf(body), "", nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("put = %d, want 201 (body %s)", rec.Code, rec.Body.String())
	}
	got := serve(t, h, http.MethodGet, "/v2/test/blobs/"+digestOf(body), nil)
	if got.Code != http.StatusOK || got.Body.String() != "hello" {
		t.Fatalf("blob = %d %q, want 200 hello", got.Code, got.Body.String())
	}
}

func Test_UploadChunked_when_RangeRetried_then_NoDuplicateBytes(t *testing.T) {
	h, q, _ := uploadTestRouter(t)
	loc := uploadTestSession(t, h)
	header := map[string]string{"Content-Range": "bytes 0-4/5"}
	rec := uploadTestBody(t, h, http.MethodPatch, loc, "hello", header)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("patch = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	rec = uploadTestBody(t, h, http.MethodPatch, loc, "hello", header)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("retry = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	assertHeader(t, rec.Header(), "Range", "0-4")
	sess := sessionUpload(t, q, loc)
	data, err := os.ReadFile(sess.TempPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello" || sess.Offset != 5 {
		t.Fatalf("spool %q offset %d, want hello at 5", data, sess.Offset)
	}
}

// The conformance suite skips ahead, then later resends an earlier chunk
// after a subsequent chunk has been committed. Both are 416. A retry that
// ends on the last committed byte stays idempotent.
func Test_UploadChunked_when_OutOfOrderReplay_then_RangeNotSatisfiable(t *testing.T) {
	h, q, _ := uploadTestRouter(t)
	loc := uploadTestSession(t, h)

	rec := uploadTestBody(t, h, http.MethodPatch, loc, "EFGH", map[string]string{"Content-Range": "4-7"})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("skip-ahead = %d, want 416 (body %s)", rec.Code, rec.Body.String())
	}
	assertHeader(t, rec.Header(), "Range", "0-0")

	rec = uploadTestBody(t, h, http.MethodPatch, loc, "ABCD", map[string]string{"Content-Range": "0-3"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("first chunk = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}

	rec = uploadTestBody(t, h, http.MethodPatch, loc, "IJKL", map[string]string{"Content-Range": "8-11"})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("gap = %d, want 416 (body %s)", rec.Code, rec.Body.String())
	}
	assertHeader(t, rec.Header(), "Range", "0-3")

	rec = uploadTestBody(t, h, http.MethodPatch, loc, "EFGH", map[string]string{"Content-Range": "4-7"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("second chunk = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}

	rec = uploadTestBody(t, h, http.MethodPatch, loc, "ABCD", map[string]string{"Content-Range": "0-3"})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("prefix replay = %d, want 416 (body %s)", rec.Code, rec.Body.String())
	}
	assertHeader(t, rec.Header(), "Range", "0-7")

	status := serve(t, h, http.MethodGet, loc, nil)
	if status.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", status.Code)
	}
	assertHeader(t, status.Header(), "Range", "0-7")
	sess := sessionUpload(t, q, loc)
	data, err := os.ReadFile(sess.TempPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "ABCDEFGH" || sess.Offset != 8 {
		t.Fatalf("spool %q offset %d, want ABCDEFGH at 8", data, sess.Offset)
	}

	rec = uploadTestBody(t, h, http.MethodPatch, loc, "IJKL", map[string]string{"Content-Range": "8-11"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("third chunk = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	rec = uploadTestBody(t, h, http.MethodPatch, loc, "IJKL", map[string]string{"Content-Range": "8-11"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("last-chunk retry = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	rec = uploadTestBody(t, h, http.MethodPatch, loc, "ABCDEFGHIJKL", map[string]string{"Content-Range": "0-11"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("full-range retry = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	assertHeader(t, rec.Header(), "Range", "0-11")
	sess = sessionUpload(t, q, loc)
	data, err = os.ReadFile(sess.TempPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "ABCDEFGHIJKL" || sess.Offset != 12 {
		t.Fatalf("spool %q offset %d, want ABCDEFGHIJKL at 12", data, sess.Offset)
	}
}

func Test_UploadChunked_when_PutChunkOutOfOrder_then_RangeNotSatisfiable(t *testing.T) {
	h, _, _ := uploadTestRouter(t)
	loc := uploadTestSession(t, h)
	rec := uploadTestBody(t, h, http.MethodPatch, loc, "ABCD", map[string]string{"Content-Range": "0-3"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("patch = %d, want 202 (body %s)", rec.Code, rec.Body.String())
	}
	body := []byte("ABCDEFGH")
	rec = uploadTestBody(t, h, http.MethodPut, loc+"?digest="+digestOf(body), "EFGH", map[string]string{"Content-Range": "8-11"})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("put = %d, want 416 (body %s)", rec.Code, rec.Body.String())
	}
	assertHeader(t, rec.Header(), "Range", "0-3")
	requireCode(t, serve(t, h, http.MethodGet, "/v2/test/blobs/"+digestOf(body), nil),
		http.StatusNotFound, "BLOB_UNKNOWN")
	status := serve(t, h, http.MethodGet, loc, nil)
	if status.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", status.Code)
	}
	assertHeader(t, status.Header(), "Range", "0-3")
}

func Test_UploadChunked_when_RangeLengthMismatch_then_SpoolUnchanged(t *testing.T) {
	h, q, _ := uploadTestRouter(t)
	loc := uploadTestSession(t, h)
	rec := uploadTestBody(t, h, http.MethodPatch, loc, "XXXXXXX", map[string]string{"Content-Range": "0-9"})
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("status = %d, want 416 (body %s)", rec.Code, rec.Body.String())
	}
	sess := sessionUpload(t, q, loc)
	info, err := os.Stat(sess.TempPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 || sess.Offset != 0 {
		t.Fatalf("spool %d bytes, offset %d; want both 0", info.Size(), sess.Offset)
	}
}

func Test_UploadChunked_when_ConcurrentAppend_then_ChunksStayWhole(t *testing.T) {
	h, q, _ := uploadTestRouter(t)
	loc := uploadTestSession(t, h)
	chunks := []string{strings.Repeat("A", 32), strings.Repeat("B", 32)}
	var wg sync.WaitGroup
	codes := make([]int, len(chunks))
	wg.Add(len(chunks))
	for i, chunk := range chunks {
		go func() {
			defer wg.Done()
			rec := uploadTestBody(t, h, http.MethodPatch, loc, chunk, nil)
			codes[i] = rec.Code
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusAccepted {
			t.Fatalf("patch %d = %d, want 202", i, code)
		}
	}
	sess := sessionUpload(t, q, loc)
	data, err := os.ReadFile(sess.TempPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	ab := chunks[0] + chunks[1]
	ba := chunks[1] + chunks[0]
	if (got != ab && got != ba) || sess.Offset != int64(len(got)) {
		t.Fatalf("spool %q offset %d, want %q or %q", got, sess.Offset, ab, ba)
	}
}

func Test_UploadChunked_when_SpoolMissing_then_LoggedNotInternal(t *testing.T) {
	h, q, _ := uploadTestRouter(t)
	loc := uploadTestSession(t, h)
	sess := sessionUpload(t, q, loc)
	if err := os.Remove(sess.TempPath); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	rec := uploadTestBody(t, h, http.MethodPatch, loc, "x", nil)
	requireCode(t, rec, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN")
	fields := uploadLog(t, logs)
	if fields["upload_uuid"] != sess.Uuid || fields["repo"] != "test" {
		t.Fatalf("log = %#v", fields)
	}
	if _, ok := fields["bytes_received"]; !ok || fields["err"] == nil || fields["level"] != "ERROR" {
		t.Fatalf("log = %#v, want bytes_received, err, and ERROR", fields)
	}
}
