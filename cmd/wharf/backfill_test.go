package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BRAVO68WEB/wharf/internal/db"
)

func TestBackfillAnalytics_dryRunThenIdempotent(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "registry.db")
	sqlDB, err := db.OpenAndMigrate(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.New(sqlDB).CreateRepository(t.Context(), "postgres"); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yml")
	if err := writeBackfillConfig(cfgPath, dir, dbPath); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REGISTRY_SESSION_SECRET", strings.Repeat("s", 32))

	logPath := filepath.Join(dir, "wharf.log")
	logBody := dokployLine + "\n" + dokployLine + "\n" +
		"2026/12/31 05:00:00 INFO http request method=GET path=/v2/missing/repo/manifests/latest status=200 bytes=12 request_id=missing1\n"
	if err := osWrite(logPath, logBody); err != nil {
		t.Fatal(err)
	}

	dryOut := runBackfillArgs(t, []string{"--config", cfgPath, "--file", logPath, "--dry-run"})
	if !strings.Contains(dryOut, "dry-run: no changes written") || !strings.Contains(dryOut, "pulls imported:       1") || !strings.Contains(dryOut, "unknown names:        missing/repo") {
		t.Fatalf("dry-run output:\n%s", dryOut)
	}
	assertPulls(t, dbPath, 0)

	out := runBackfillArgs(t, []string{"--config", cfgPath, "--file", logPath})
	if strings.Contains(out, "dry-run:") || !strings.Contains(out, "pulls imported:       1") || !strings.Contains(out, "duplicates skipped:   1") || !strings.Contains(out, "egress bytes:         841") {
		t.Fatalf("import output:\n%s", out)
	}
	assertPulls(t, dbPath, 1)

	again := runBackfillArgs(t, []string{"--config", cfgPath, "--file", logPath})
	if !strings.Contains(again, "pulls imported:       0") || !strings.Contains(again, "duplicates skipped:   2") || !strings.Contains(again, "egress bytes:         0") {
		t.Fatalf("second import:\n%s", again)
	}
	assertPulls(t, dbPath, 1)

	var stdin bytes.Buffer
	stdin.WriteString("2026/12/31 06:00:00 INFO http request method=GET path=/v2/postgres/blobs/sha256:" + strings.Repeat("a", 64) + " status=200 bytes=50 request_id=blobstdin\n")
	var stdout bytes.Buffer
	if err := runBackfillIO([]string{"--config", cfgPath, "--file", "-", "--dry-run"}, &stdout, &stdin); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "dry-run: no changes written") || !strings.Contains(stdout.String(), "egress bytes:         50") || !strings.Contains(stdout.String(), "pulls imported:       0") {
		t.Fatalf("stdin dry-run:\n%s", stdout.String())
	}
	assertPulls(t, dbPath, 1)
}

func TestBackfillAnalytics_requiresFlags(t *testing.T) {
	if err := run([]string{"backfill-analytics"}); err == nil {
		t.Fatal("missing flags returned nil")
	}
	if err := run([]string{"backfill-analytics", "--help"}); err != nil {
		t.Fatal(err)
	}
}

func runBackfillArgs(t *testing.T, args []string) string {
	t.Helper()
	var stdout bytes.Buffer
	if err := runBackfillIO(args, &stdout, strings.NewReader("")); err != nil {
		t.Fatalf("backfill: %v\n%s", err, stdout.String())
	}
	return stdout.String()
}

func assertPulls(t *testing.T, dbPath string, want int64) {
	t.Helper()
	sqlDB, err := db.OpenAndMigrate(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	var pulls int64
	if err := sqlDB.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(pulls), 0) FROM repo_analytics_daily`).Scan(&pulls); err != nil {
		t.Fatal(err)
	}
	if pulls != want {
		t.Fatalf("pulls = %d, want %d", pulls, want)
	}
}

func writeBackfillConfig(cfgPath, dir, dbPath string) error {
	body := `server:
  port: 5000
  read_timeout: 0s
  write_timeout: 0s
  max_upload_size: 0
  public_url: ""
storage:
  type: filesystem
  path: ` + yamlQuote(filepath.Join(dir, "blobs")) + `
  s3:
    endpoint: ""
    region: us-east-1
    bucket: registry-blobs
    access_key_env: ""
    secret_key_env: ""
    force_path_style: true
database:
  path: ` + yamlQuote(dbPath) + `
auth:
  jwt:
    private_key_path: ` + yamlQuote(filepath.Join(dir, "jwt.pem")) + `
    issuer: wharf
    service: registry.docker.io
    token_ttl: 15m
  session:
    secret_env: REGISTRY_SESSION_SECRET
    ttl: 24h
gc:
  batch_size: 8
  interval: 0s
logging:
  level: info
`
	return osWrite(cfgPath, body)
}

func osWrite(path, body string) error {
	return os.WriteFile(path, []byte(body), 0o644)
}

func yamlQuote(path string) string {
	return `"` + path + `"`
}

const dokployLine = `2026-12-31T04:57:38.150238908Z 2026/12/31 04:57:38 INFO http request method=GET path=/v2/postgres/manifests/sha256:3a2df9b1cc96f88fd0e8b1be255ab584146d2c67362bacd82b25bef5e4d0f33c status=200 duration=331.372µs bytes=841 request_id=5f08f83df0b0d8424c98c3de2dde6297 authorization=REDACTED`
