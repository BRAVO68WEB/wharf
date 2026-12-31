package analytics

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/db"
	"github.com/BRAVO68WEB/wharf/internal/middleware"
)

func TestMiddleware_countsGet200AndIgnoresTheRest(t *testing.T) {
	sqlDB, err := db.OpenAndMigrate(t.Context(), filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	q := db.New(sqlDB)
	if _, err := q.CreateRepository(t.Context(), "postgres"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateRepository(t.Context(), "library/postgres"); err != nil {
		t.Fatal(err)
	}

	b := NewBatcher(sqlDB)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/postgres/manifests/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("hello"))
		}
	})
	logger := slog.New(slog.NewTextHandler(discardWriter{}, nil))
	h := middleware.RequestLogger(logger, b.Middleware(inner))

	serve := func(method, path, id string) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		if id != "" {
			req.Header.Set(middleware.RequestIDHeader, id)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	serve(http.MethodGet, "/v2/library/postgres/manifests/16", "pull-tag")
	serve(http.MethodGet, "/v2/library/postgres/manifests/sha256:"+sha64("ab"), "pull-digest")
	serve(http.MethodHead, "/v2/library/postgres/manifests/16", "pull-head")
	serve(http.MethodGet, "/v2/postgres/manifests/missing", "pull-404")
	serve(http.MethodGet, "/v2/postgres/blobs/sha256:"+sha64("a"), "blob-1")
	serve(http.MethodGet, "/v2/library/postgres/manifests/16", "pull-tag")

	if err := b.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertTotals(t, q, "library/postgres", 2, 1, 1, 10)
	assertTotals(t, q, "postgres", 0, 0, 0, 5)

	tags, err := q.ListTagPullTotals(t.Context(), mustRepo(t, q, "library/postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 1 || tags[0].Tag != "16" || tags[0].Pulls != 1 {
		t.Fatalf("tags = %+v", tags)
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func sha64(unit string) string {
	out := make([]byte, 0, 64)
	for len(out) < 64 {
		out = append(out, unit...)
	}
	return string(out[:64])
}

func TestObserve_onlySuccessfulGets(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/v2/postgres/manifests/latest", nil)
	if _, ok := observe(req, http.StatusOK, 4, time.Unix(1_700_000_000, 0)); !ok {
		t.Fatal("expected a pull")
	}
	if _, ok := observe(req, http.StatusNotFound, 4, time.Now()); ok {
		t.Fatal("404 counted")
	}
	head := httptest.NewRequest(http.MethodHead, "/v2/postgres/manifests/latest", nil)
	if _, ok := observe(head, http.StatusOK, 0, time.Now()); ok {
		t.Fatal("HEAD counted")
	}
}
