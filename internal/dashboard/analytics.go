package dashboard

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/BRAVO68WEB/wharf/internal/analytics"
	"github.com/BRAVO68WEB/wharf/internal/db"
)

const (
	analyticsDays = 30
	analyticsWeek = 7
)

type dayJSON struct {
	Day   string `json:"day"`
	Pulls int64  `json:"pulls"`
}

type tagPullJSON struct {
	Name  string `json:"name"`
	Pulls int64  `json:"pulls"`
}

// analyticsJSON is the repository detail strip: totals, the 30-day series,
// and per-tag pulls. tagPulls and digestPulls stay separate so a multi-arch
// index fetch and its child manifest fetches are both visible.
type analyticsJSON struct {
	Name        string        `json:"name"`
	Pulls       int64         `json:"pulls"`
	TagPulls    int64         `json:"tagPulls"`
	DigestPulls int64         `json:"digestPulls"`
	Pulls7d     int64         `json:"pulls7d"`
	Pulls30d    int64         `json:"pulls30d"`
	EgressBytes int64         `json:"egressBytes"`
	Days        []dayJSON     `json:"days"`
	Tags        []tagPullJSON `json:"tags"`
}

func (h *HTTPAPI) repoAnalytics(w http.ResponseWriter, r *http.Request) {
	h.writeRepoAnalytics(w, r, false)
}

func (h *HTTPAPI) repoAnalyticsPublic(w http.ResponseWriter, r *http.Request) {
	h.writeRepoAnalytics(w, r, true)
}

// writeRepoAnalytics serves one repository's rollup. publishedOnly is the
// anonymous route: an unpublished repository answers 404, the same as a
// missing one, so the public catalog cannot be probed for private names.
func (h *HTTPAPI) writeRepoAnalytics(w http.ResponseWriter, r *http.Request, publishedOnly bool) {
	name := RepoPathParam(r)
	if name == "" {
		writeAPIError(w, http.StatusNotFound, "not found")
		return
	}
	ctx := r.Context()
	repo, err := h.q.GetRepositoryByName(ctx, name)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && publishedOnly && !repo.Published) {
		writeAPIError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	now := h.clock()
	since30 := windowStart(now, analyticsDays)
	since7 := windowStart(now, analyticsWeek)
	total, err := h.q.SumRepoAnalyticsSince(ctx, db.SumRepoAnalyticsSinceParams{RepoID: repo.ID, Since: 0})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	week, err := h.q.SumRepoAnalyticsSince(ctx, db.SumRepoAnalyticsSinceParams{RepoID: repo.ID, Since: since7})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	month, err := h.q.SumRepoAnalyticsSince(ctx, db.SumRepoAnalyticsSinceParams{RepoID: repo.ID, Since: since30})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	days, err := h.q.ListRepoAnalyticsDaily(ctx, db.ListRepoAnalyticsDailyParams{
		RepoID: repo.ID,
		Since:  since30,
		Until:  analytics.DayUnix(now),
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	tagRows, err := h.q.ListTagPullTotals(ctx, repo.ID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	tags := make([]tagPullJSON, 0, len(tagRows))
	for _, row := range tagRows {
		tags = append(tags, tagPullJSON{Name: row.Tag, Pulls: row.Pulls})
	}
	writeJSON(w, http.StatusOK, analyticsJSON{
		Name:        name,
		Pulls:       total.Pulls,
		TagPulls:    total.TagPulls,
		DigestPulls: total.DigestPulls,
		Pulls7d:     week.Pulls,
		Pulls30d:    month.Pulls,
		EgressBytes: total.EgressBytes,
		Days:        fillDays(now, days),
		Tags:        tags,
	})
}

func (h *HTTPAPI) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func windowStart(now time.Time, days int) int64 {
	if days < 1 {
		days = 1
	}
	return analytics.DayStart(now).AddDate(0, 0, -(days - 1)).Unix()
}

// fillDays returns one point per UTC day in the window, including zeros,
// oldest first. The chart then has a stable width.
func fillDays(now time.Time, rows []db.ListRepoAnalyticsDailyRow) []dayJSON {
	start := analytics.DayStart(now).AddDate(0, 0, -(analyticsDays - 1))
	byDay := make(map[int64]int64, len(rows))
	for _, row := range rows {
		byDay[row.Day] = row.Pulls
	}
	out := make([]dayJSON, 0, analyticsDays)
	for i := 0; i < analyticsDays; i++ {
		day := start.AddDate(0, 0, i)
		out = append(out, dayJSON{
			Day:   day.Format("2006-01-02"),
			Pulls: byDay[day.Unix()],
		})
	}
	return out
}

type pullStat struct {
	Pulls    int64
	Pulls30d int64
}

func (h *HTTPAPI) pullStats(ctx context.Context, now time.Time) (map[int64]pullStat, error) {
	rows, err := h.q.ListRepositoryPullStats(ctx, windowStart(now, analyticsDays))
	if err != nil {
		return nil, err
	}
	out := make(map[int64]pullStat, len(rows))
	for _, row := range rows {
		out[row.RepoID] = pullStat{Pulls: row.Pulls, Pulls30d: row.Pulls30d}
	}
	return out, nil
}
