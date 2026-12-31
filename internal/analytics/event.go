// Package analytics counts OCI pulls and egress bandwidth.
//
// A pull is a GET /v2/<repo>/manifests/<ref> that returns 200. Tag references
// and digest references are stored apart, so a multi-arch pull (the index by
// tag, then the child manifest by digest) stays visible. Egress is the body
// bytes of those manifest responses plus GET /v2/<repo>/blobs/<digest> 200s.
// HEAD and any non-200 are ignored.
//
// Registry requests never wait on SQLite. Middleware appends to an in-memory
// batch, and a background flush writes the rollup. The same writer is the
// log backfill, and both share the analytics_seen watermark.
package analytics

import (
	"net/url"
	"strings"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/api"
	"github.com/BRAVO68WEB/wharf/internal/repopath"
)

// Kind is the registry read that produced an event.
type Kind uint8

const (
	// KindBlob is a blob GET. It adds egress and not a pull.
	KindBlob Kind = iota + 1
	// KindTag is a manifest GET addressed by tag.
	KindTag
	// KindDigest is a manifest GET addressed by digest.
	KindDigest
)

// Event is one countable registry response.
type Event struct {
	RequestID string
	Repo      string
	Ref       string
	Kind      Kind
	Bytes     int64
	At        time.Time
}

// Pull reports whether the event is a manifest fetch.
func (e Event) Pull() bool {
	return e.Kind == KindTag || e.Kind == KindDigest
}

// DayStart is t truncated to UTC midnight.
func DayStart(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// DayUnix is UTC midnight of t, as unix seconds. Rollup rows use this key.
func DayUnix(t time.Time) int64 {
	return DayStart(t).Unix()
}

// Classify reports how path should be counted. path is a URL path, with or
// without a /v2 prefix. Blob upload sessions are not blob downloads.
func Classify(path string) (kind Kind, repo, ref string, ok bool) {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	name, named := repopath.Name(path)
	suffix, suffixed := repopath.Suffix(path)
	if !named || !suffixed {
		return 0, "", "", false
	}
	name, err := url.PathUnescape(name)
	if err != nil || name == "" {
		return 0, "", "", false
	}

	switch {
	case strings.HasPrefix(suffix, "/manifests/"):
		ref = strings.TrimPrefix(suffix, "/manifests/")
		if ref == "" || strings.Contains(ref, "/") {
			return 0, "", "", false
		}
		ref, err = url.PathUnescape(ref)
		if err != nil || ref == "" {
			return 0, "", "", false
		}
		if api.ValidDigest(ref) {
			return KindDigest, name, ref, true
		}
		if api.ValidTag(ref) {
			return KindTag, name, ref, true
		}
		return 0, "", "", false
	case strings.HasPrefix(suffix, "/blobs/"):
		if strings.HasPrefix(suffix, "/blobs/uploads") {
			return 0, "", "", false
		}
		ref = strings.TrimPrefix(suffix, "/blobs/")
		if ref == "" || strings.Contains(ref, "/") {
			return 0, "", "", false
		}
		ref, err = url.PathUnescape(ref)
		if err != nil || !api.ValidDigest(ref) {
			return 0, "", "", false
		}
		return KindBlob, name, ref, true
	default:
		return 0, "", "", false
	}
}
