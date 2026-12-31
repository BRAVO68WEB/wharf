package analytics

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/db"
)

func TestQueries_rollupAndBackfillIdempotent(t *testing.T) {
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

	day := time.Date(2026, 12, 31, 4, 57, 38, 0, time.UTC)
	events := []Event{
		{RequestID: "tag-1", Repo: "library/postgres", Ref: "16", Kind: KindTag, Bytes: 100, At: day},
		{RequestID: "digest-1", Repo: "library/postgres", Ref: "sha256:" + strings.Repeat("ab", 32), Kind: KindDigest, Bytes: 80, At: day},
		{RequestID: "blob-1", Repo: "postgres", Ref: "sha256:" + strings.Repeat("a", 64), Kind: KindBlob, Bytes: 4096, At: day},
		{RequestID: "tag-1", Repo: "library/postgres", Ref: "16", Kind: KindTag, Bytes: 100, At: day},
		{RequestID: "missing-1", Repo: "no/such", Ref: "latest", Kind: KindTag, Bytes: 10, At: day},
	}

	dry, err := Apply(t.Context(), sqlDB, events, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.PullsImported != 2 || dry.DuplicatesSkipped != 1 || dry.UnknownRepos != 1 || dry.EgressBytes != 100+80+4096 {
		t.Fatalf("dry-run summary = %+v", dry)
	}
	if len(dry.UnknownNames) != 1 || dry.UnknownNames[0] != "no/such" {
		t.Fatalf("unknown = %v", dry.UnknownNames)
	}
	assertTotals(t, q, "library/postgres", 0, 0, 0, 0)

	got, err := Apply(t.Context(), sqlDB, events, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.PullsImported != 2 || got.DuplicatesSkipped != 1 || got.UnknownRepos != 1 || got.EgressBytes != 4276 {
		t.Fatalf("apply = %+v", got)
	}
	assertTotals(t, q, "library/postgres", 2, 1, 1, 180)
	assertTotals(t, q, "postgres", 0, 0, 0, 4096)

	again, err := Apply(t.Context(), sqlDB, events, false)
	if err != nil {
		t.Fatal(err)
	}
	if again.PullsImported != 0 || again.DuplicatesSkipped != 4 || again.EgressBytes != 0 {
		t.Fatalf("second apply = %+v", again)
	}
	assertTotals(t, q, "library/postgres", 2, 1, 1, 180)

	tags, err := q.ListTagPullTotals(t.Context(), mustRepo(t, q, "library/postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 1 || tags[0].Tag != "16" || tags[0].Pulls != 1 {
		t.Fatalf("tags = %+v", tags)
	}

	rows, err := q.ListRepoAnalyticsDaily(t.Context(), db.ListRepoAnalyticsDailyParams{
		RepoID: mustRepo(t, q, "library/postgres"),
		Since:  DayUnix(day),
		Until:  DayUnix(day),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Pulls != 2 || rows[0].Day != DayUnix(day) {
		t.Fatalf("days = %+v", rows)
	}

	log := dokployDigest + "\n" + dokployDigest + "\n" + dokployBlob + "\n" +
		"2026/12/31 04:57:38 INFO http request method=HEAD path=/v2/postgres/manifests/16 status=200 bytes=0 request_id=head1\n" +
		"2026/12/31 04:57:38 INFO http request method=GET path=/v2/missing/manifests/latest status=200 bytes=12 request_id=missrepo\n"
	first, err := Backfill(t.Context(), sqlDB, strings.NewReader(log), false)
	if err != nil {
		t.Fatal(err)
	}
	if first.LinesScanned != 5 || first.PullsImported != 1 || first.DuplicatesSkipped != 1 || first.UnknownRepos != 1 || first.EgressBytes != 841+4096 {
		t.Fatalf("backfill = %+v", first)
	}
	second, err := Backfill(t.Context(), sqlDB, strings.NewReader(log), false)
	if err != nil {
		t.Fatal(err)
	}
	if second.PullsImported != 0 || second.DuplicatesSkipped != 3 || second.EgressBytes != 0 || second.UnknownRepos != 1 {
		t.Fatalf("second backfill = %+v", second)
	}
	assertTotals(t, q, "postgres", 1, 0, 1, 4096+4096+841)
}

func assertTotals(t *testing.T, q *db.Queries, name string, pulls, tagPulls, digestPulls, egress int64) {
	t.Helper()
	row, err := q.SumRepoAnalyticsSince(t.Context(), db.SumRepoAnalyticsSinceParams{
		RepoID: mustRepo(t, q, name),
		Since:  0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Pulls != pulls || row.TagPulls != tagPulls || row.DigestPulls != digestPulls || row.EgressBytes != egress {
		t.Fatalf("%s totals = %+v, want pulls=%d tag=%d digest=%d egress=%d", name, row, pulls, tagPulls, digestPulls, egress)
	}
}

func mustRepo(t *testing.T, q *db.Queries, name string) int64 {
	t.Helper()
	repo, err := q.GetRepositoryByName(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return repo.ID
}
