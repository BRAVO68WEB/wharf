package analytics

import (
	"strings"
	"testing"
	"time"
)

const dokployDigest = `2026-12-31T04:57:38.150238908Z 2026/12/31 04:57:38 INFO http request method=GET path=/v2/postgres/manifests/sha256:3a2df9b1cc96f88fd0e8b1be255ab584146d2c67362bacd82b25bef5e4d0f33c status=200 duration=331.372µs bytes=841 request_id=5f08f83df0b0d8424c98c3de2dde6297 authorization=REDACTED`

const dokployBlob = `2026-12-31T04:57:39.100000000Z 2026/12/31 04:57:39 INFO http request method=GET path=/v2/postgres/blobs/sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa status=200 duration=1.2ms bytes=4096 request_id=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb authorization=REDACTED`

func TestParseLine_dokployAndSlog(t *testing.T) {
	parsed, ok := ParseLine(dokployDigest)
	if !ok {
		t.Fatal("dokploy line did not parse")
	}
	if parsed.Method != "GET" || parsed.Status != 200 || parsed.Bytes != 841 {
		t.Fatalf("parsed = %+v", parsed)
	}
	if parsed.RequestID != "5f08f83df0b0d8424c98c3de2dde6297" {
		t.Fatalf("request_id = %q", parsed.RequestID)
	}
	want := time.Date(2026, 12, 31, 4, 57, 38, 150238908, time.UTC)
	if !parsed.At.Equal(want) {
		t.Fatalf("at = %s, want %s", parsed.At, want)
	}
	if !strings.Contains(parsed.Path, "/manifests/sha256:3a2df9b1") {
		t.Fatalf("path = %s", parsed.Path)
	}

	ev, ok := EventFromLine(dokployDigest)
	if !ok || ev.Kind != KindDigest || ev.Repo != "postgres" || ev.Bytes != 841 {
		t.Fatalf("event = %+v ok=%v", ev, ok)
	}

	blob, ok := EventFromLine(dokployBlob)
	if !ok || blob.Kind != KindBlob || blob.Bytes != 4096 || blob.Repo != "postgres" {
		t.Fatalf("blob = %+v ok=%v", blob, ok)
	}

	slogLine := `2026/12/30 23:15:01 INFO http request method=GET path=/v2/library/postgres/manifests/16 status=200 duration=5ms bytes=1200 request_id=abc123`
	tag, ok := EventFromLine(slogLine)
	if !ok || tag.Kind != KindTag || tag.Repo != "library/postgres" || tag.Ref != "16" {
		t.Fatalf("slog tag = %+v ok=%v", tag, ok)
	}
	if !tag.At.Equal(time.Date(2026, 12, 30, 23, 15, 1, 0, time.UTC)) {
		t.Fatalf("slog time = %s", tag.At)
	}

	// The container prefix is UTC and wins over the slog clock.
	shifted := `2026-12-30T23:00:00Z 2026/12/31 04:57:38 INFO http request method=GET path=/v2/postgres/manifests/16 status=200 bytes=10 request_id=shift1`
	got, ok := EventFromLine(shifted)
	if !ok || !got.At.Equal(time.Date(2026, 12, 30, 23, 0, 0, 0, time.UTC)) || got.Kind != KindTag {
		t.Fatalf("shifted = %+v ok=%v", got, ok)
	}
}

func TestEventFromLine_skipsNonPulls(t *testing.T) {
	cases := []string{
		`2026/12/31 04:57:38 INFO http request method=HEAD path=/v2/postgres/manifests/16 status=200 bytes=0 request_id=head1`,
		`2026/12/31 04:57:38 INFO http request method=GET path=/v2/postgres/manifests/16 status=404 bytes=80 request_id=miss1`,
		`2026/12/31 04:57:38 INFO http request method=GET path=/v2/postgres/blobs/uploads/uuid status=202 bytes=0 request_id=up1`,
		`2026/12/31 04:57:38 INFO http request method=PUT path=/v2/postgres/manifests/16 status=201 bytes=100 request_id=put1`,
		`noise without an access record`,
		``,
	}
	for _, line := range cases {
		if _, ok := EventFromLine(line); ok {
			t.Fatalf("counted %q", line)
		}
	}
}

func TestEventFromLine_missingRequestID_isStable(t *testing.T) {
	line := `2026/12/31 04:57:38 INFO http request method=GET path=/v2/postgres/manifests/16 status=200 bytes=4`
	first, ok := EventFromLine(line)
	second, ok2 := EventFromLine(line)
	if !ok || !ok2 || first.RequestID == "" || first.RequestID != second.RequestID {
		t.Fatalf("ids = %q %q", first.RequestID, second.RequestID)
	}
	if !strings.HasPrefix(first.RequestID, "line:") {
		t.Fatalf("id = %q", first.RequestID)
	}
}
