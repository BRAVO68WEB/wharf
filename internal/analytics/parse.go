package analytics

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// kvPattern pulls the slog attributes the access line always carries.
// Values run to the next whitespace. Quoted values lose their quotes.
var kvPattern = regexp.MustCompile(`(?:^|\s)(method|path|status|bytes|request_id)=("[^"]*"|\S+)`)

// Parsed is one "http request" log line, docker-prefixed or plain slog.
type Parsed struct {
	At        time.Time
	Method    string
	Path      string
	Status    int
	Bytes     int64
	RequestID string
}

// ParseLine reads one Wharf access log line.
//
// Dokploy prefixes the container clock, then the process writes slog's
// default text format:
//
//	2026-12-31T04:57:38.150238908Z 2026/12/31 04:57:38 INFO http request method=GET path=/v2/postgres/manifests/sha256:… status=200 duration=331.372µs bytes=841 request_id=… authorization=REDACTED
//
// A line without that prefix is accepted when it starts with slog's
// timestamp. The docker prefix wins when both are present, and a slog
// clock with no zone is read as UTC, which is the Dokploy container clock.
// Lines that are not access logs report ok false.
func ParseLine(line string) (Parsed, bool) {
	line = strings.TrimSpace(line)
	if line == "" || !strings.Contains(line, "http request") {
		return Parsed{}, false
	}

	at, ok := dockerTime(line)
	if !ok {
		at, ok = slogTime(line)
	}
	if !ok {
		return Parsed{}, false
	}

	fields := scanKV(line)
	method, path, statusRaw := fields["method"], fields["path"], fields["status"]
	if method == "" || path == "" || statusRaw == "" {
		return Parsed{}, false
	}
	status, err := strconv.Atoi(statusRaw)
	if err != nil {
		return Parsed{}, false
	}
	var nbytes int64
	if raw, exists := fields["bytes"]; exists {
		nbytes, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || nbytes < 0 {
			return Parsed{}, false
		}
	}
	return Parsed{
		At:        at,
		Method:    method,
		Path:      path,
		Status:    status,
		Bytes:     nbytes,
		RequestID: boundID(fields["request_id"]),
	}, true
}

// EventFromLine classifies a log line into a countable event. HEAD, non-200,
// and paths that are not a manifest or blob GET are skipped. A line with no
// request_id is keyed by a hash of itself so a second import of the same
// export still deduplicates.
func EventFromLine(line string) (Event, bool) {
	parsed, ok := ParseLine(line)
	if !ok || parsed.Method != "GET" || parsed.Status != 200 {
		return Event{}, false
	}
	kind, repo, ref, ok := Classify(parsed.Path)
	if !ok {
		return Event{}, false
	}
	id := parsed.RequestID
	if id == "" {
		id = lineRequestID(line)
	}
	return Event{
		RequestID: id,
		Repo:      repo,
		Ref:       ref,
		Kind:      kind,
		Bytes:     parsed.Bytes,
		At:        parsed.At,
	}, true
}

// lineRequestID is a stable watermark for an access line that named no
// request id.
func lineRequestID(line string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(line)))
	return "line:" + hex.EncodeToString(sum[:])
}

// boundID keeps a request id inside the column we index. Over-long values
// are hashed so two copies of the same id still collide.
func boundID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if len(id) > 128 {
		sum := sha256.Sum256([]byte(id))
		return hex.EncodeToString(sum[:])
	}
	return id
}

func dockerTime(line string) (time.Time, bool) {
	sp := strings.IndexByte(line, ' ')
	// 2006-01-02T15:04:05Z is 20 characters. Anything shorter is not a timestamp.
	if sp < 20 {
		return time.Time{}, false
	}
	token := line[:sp]
	if !strings.Contains(token, "T") {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, token)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func slogTime(line string) (time.Time, bool) {
	if len(line) < 19 {
		return time.Time{}, false
	}
	if len(line) > 19 && line[19] != ' ' {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006/01/02 15:04:05", line[:19], time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func scanKV(line string) map[string]string {
	out := make(map[string]string, 5)
	for _, match := range kvPattern.FindAllStringSubmatch(line, -1) {
		out[match[1]] = strings.Trim(match[2], `"`)
	}
	return out
}
