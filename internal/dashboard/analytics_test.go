package dashboard_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/analytics"
	"github.com/BRAVO68WEB/wharf/internal/db"
)

func TestAPI_analyticsRespectsVisibilityAndWindows(t *testing.T) {
	h, q, _ := apiTestRouter(t)
	apiSeed(t, q, "library/postgres", "16", "sha256:"+strings.Repeat("a", 64), 1_800_000_000, 10)
	apiSeed(t, q, "private", "latest", "sha256:"+strings.Repeat("b", 64), 1_800_000_000, 10)
	if _, err := q.SetRepositoryPublished(t.Context(), db.SetRepositoryPublishedParams{Published: true, Name: "library/postgres"}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	lib := mustID(t, q, "library/postgres")
	priv := mustID(t, q, "private")
	seedRollup(t, q, lib, now, 2, 1, 1, 300)
	seedRollup(t, q, lib, now.AddDate(0, 0, -10), 1, 1, 0, 40)
	seedRollup(t, q, lib, now.AddDate(0, 0, -40), 4, 4, 0, 90)
	seedRollup(t, q, priv, now, 9, 9, 0, 1000)
	if err := q.AddTagAnalyticsDaily(t.Context(), db.AddTagAnalyticsDailyParams{
		RepoID: lib,
		Tag:    "16",
		Day:    analytics.DayUnix(now),
		Pulls:  3,
	}); err != nil {
		t.Fatal(err)
	}

	body := apiGetJSON(t, h, "/api/repo/library/postgres/analytics")
	if body["name"] != "library/postgres" || body["pulls"].(float64) != 7 || body["pulls7d"].(float64) != 2 || body["pulls30d"].(float64) != 3 {
		t.Fatalf("analytics = %#v", body)
	}
	if body["tagPulls"].(float64) != 6 || body["digestPulls"].(float64) != 1 || body["egressBytes"].(float64) != 430 {
		t.Fatalf("split = %#v", body)
	}
	days := body["days"].([]any)
	if len(days) != 30 {
		t.Fatalf("days = %d", len(days))
	}
	last := days[len(days)-1].(map[string]any)
	if last["day"] != now.Format("2006-01-02") || last["pulls"].(float64) != 2 {
		t.Fatalf("today = %#v", last)
	}
	tags := body["tags"].([]any)
	if len(tags) != 1 || tags[0].(map[string]any)["name"] != "16" || tags[0].(map[string]any)["pulls"].(float64) != 3 {
		t.Fatalf("tag pulls = %#v", tags)
	}

	tagList := apiGetJSON(t, h, "/api/repo/library/postgres")
	row := tagList["tags"].([]any)[0].(map[string]any)
	if row["name"] != "16" || row["pulls"].(float64) != 3 {
		t.Fatalf("tag row = %#v", row)
	}

	repos := apiGetJSON(t, h, "/api/repos")
	found := findRepo(repos, "library/postgres")
	if found["pulls"].(float64) != 7 || found["pulls30d"].(float64) != 3 {
		t.Fatalf("catalog pulls = %#v", found)
	}

	public := apiGetJSON(t, h, "/api/public/repos")
	if findRepo(public, "private") != nil {
		t.Fatal("public catalog listed a private repository")
	}
	shown := findRepo(public, "library/postgres")
	if shown["pulls"].(float64) != 7 || shown["pulls30d"].(float64) != 3 {
		t.Fatalf("public pulls = %#v", shown)
	}

	pub := apiGetJSON(t, h, "/api/public/repo/library/postgres/analytics")
	if pub["pulls"].(float64) != 7 {
		t.Fatalf("public analytics = %#v", pub)
	}
	hidden := apiStatus(t, h, "/api/public/repo/private/analytics")
	if hidden != http.StatusNotFound {
		t.Fatalf("private public-analytics = %d", hidden)
	}
	if apiStatus(t, h, "/api/repo/private/analytics") != http.StatusOK {
		t.Fatal("signed-in analytics route rejected a private repository")
	}
	if apiStatus(t, h, "/api/repo/missing/analytics") != http.StatusNotFound {
		t.Fatal("missing repository was not 404")
	}
}

func seedRollup(t *testing.T, q db.Querier, repoID int64, at time.Time, pulls, tagPulls, digestPulls, egress int64) {
	t.Helper()
	err := q.AddRepoAnalyticsDaily(t.Context(), db.AddRepoAnalyticsDailyParams{
		RepoID:      repoID,
		Day:         analytics.DayUnix(at),
		Pulls:       pulls,
		TagPulls:    tagPulls,
		DigestPulls: digestPulls,
		EgressBytes: egress,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func mustID(t *testing.T, q db.Querier, name string) int64 {
	t.Helper()
	repo, err := q.GetRepositoryByName(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return repo.ID
}

func findRepo(body map[string]any, name string) map[string]any {
	if mounted, ok := body["mounted"].(map[string]any); ok && mounted["name"] == name {
		return mounted
	}
	for _, item := range body["repos"].([]any) {
		row := item.(map[string]any)
		if row["name"] == name {
			return row
		}
	}
	return nil
}

func apiStatus(t *testing.T, h http.Handler, path string) int {
	t.Helper()
	return apiDo(t, h, http.MethodGet, path, "").Code
}
