package analytics

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/BRAVO68WEB/wharf/internal/db"
)

// Summary is the result of applying a batch of events.
type Summary struct {
	LinesScanned      int
	PullsImported     int
	DuplicatesSkipped int
	UnknownRepos      int
	UnknownNames      []string
	EgressBytes       int64
	DryRun            bool
}

// Format is the operator-facing report.
func (s Summary) Format() string {
	var b strings.Builder
	if s.DryRun {
		b.WriteString("dry-run: no changes written\n")
	}
	fmt.Fprintf(&b, "lines scanned:        %d\n", s.LinesScanned)
	fmt.Fprintf(&b, "pulls imported:       %d\n", s.PullsImported)
	fmt.Fprintf(&b, "duplicates skipped:   %d\n", s.DuplicatesSkipped)
	fmt.Fprintf(&b, "unknown repositories: %d\n", s.UnknownRepos)
	if len(s.UnknownNames) > 0 {
		fmt.Fprintf(&b, "unknown names:        %s\n", strings.Join(s.UnknownNames, ", "))
	}
	fmt.Fprintf(&b, "egress bytes:         %d\n", s.EgressBytes)
	return b.String()
}

// Apply folds events into the daily rollups. dryRun reports the same
// counts and leaves the database unchanged. A request id that was applied
// before, including earlier in this batch, increments DuplicatesSkipped and
// does not move the counters. A repository name that is not in the catalog
// is skipped and listed; it is not watermarked, so a later run can import
// it once the repository exists.
func Apply(ctx context.Context, sqlDB *sql.DB, events []Event, dryRun bool) (Summary, error) {
	var summary Summary
	summary.DryRun = dryRun
	if len(events) == 0 {
		return summary, nil
	}
	if sqlDB == nil {
		return summary, fmt.Errorf("analytics: nil database")
	}

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return summary, fmt.Errorf("analytics: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	summary, err = applyTx(ctx, db.New(tx), events)
	if err != nil {
		return Summary{}, err
	}
	summary.DryRun = dryRun
	if dryRun {
		return summary, nil
	}
	if err := tx.Commit(); err != nil {
		return Summary{}, fmt.Errorf("analytics: commit: %w", err)
	}
	return summary, nil
}

func applyTx(ctx context.Context, q *db.Queries, events []Event) (Summary, error) {
	var summary Summary
	repos := make(map[string]int64, 8)
	missing := make(map[string]struct{})

	for _, ev := range events {
		if ev.RequestID == "" {
			return Summary{}, fmt.Errorf("analytics: event missing request_id")
		}
		if ev.Kind != KindBlob && ev.Kind != KindTag && ev.Kind != KindDigest {
			return Summary{}, fmt.Errorf("analytics: event %s has no kind", ev.RequestID)
		}
		if ev.Bytes < 0 {
			return Summary{}, fmt.Errorf("analytics: event %s has negative bytes", ev.RequestID)
		}

		repoID, found, err := lookupRepo(ctx, q, repos, missing, ev.Repo)
		if err != nil {
			return Summary{}, err
		}
		if !found {
			summary.UnknownRepos++
			continue
		}

		_, err = q.InsertAnalyticsSeen(ctx, ev.RequestID)
		if errors.Is(err, sql.ErrNoRows) {
			summary.DuplicatesSkipped++
			continue
		}
		if err != nil {
			return Summary{}, fmt.Errorf("analytics: watermark %s: %w", ev.RequestID, err)
		}

		pulls, tagPulls, digestPulls := splitCounts(ev)
		if err := q.AddRepoAnalyticsDaily(ctx, db.AddRepoAnalyticsDailyParams{
			RepoID:      repoID,
			Day:         DayUnix(ev.At),
			Pulls:       pulls,
			TagPulls:    tagPulls,
			DigestPulls: digestPulls,
			EgressBytes: ev.Bytes,
		}); err != nil {
			return Summary{}, fmt.Errorf("analytics: repo rollup %s: %w", ev.Repo, err)
		}
		if ev.Kind == KindTag {
			if err := q.AddTagAnalyticsDaily(ctx, db.AddTagAnalyticsDailyParams{
				RepoID: repoID,
				Tag:    ev.Ref,
				Day:    DayUnix(ev.At),
				Pulls:  1,
			}); err != nil {
				return Summary{}, fmt.Errorf("analytics: tag rollup %s:%s: %w", ev.Repo, ev.Ref, err)
			}
		}
		if pulls > 0 {
			summary.PullsImported += int(pulls)
		}
		summary.EgressBytes += ev.Bytes
	}

	if len(missing) > 0 {
		summary.UnknownNames = make([]string, 0, len(missing))
		for name := range missing {
			summary.UnknownNames = append(summary.UnknownNames, name)
		}
		sort.Strings(summary.UnknownNames)
	}
	return summary, nil
}

func splitCounts(ev Event) (pulls, tagPulls, digestPulls int64) {
	switch ev.Kind {
	case KindTag:
		return 1, 1, 0
	case KindDigest:
		return 1, 0, 1
	default:
		return 0, 0, 0
	}
}

func lookupRepo(ctx context.Context, q *db.Queries, repos map[string]int64, missing map[string]struct{}, name string) (int64, bool, error) {
	if id, ok := repos[name]; ok {
		return id, true, nil
	}
	if _, ok := missing[name]; ok {
		return 0, false, nil
	}
	repo, err := q.GetRepositoryByName(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		missing[name] = struct{}{}
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("analytics: lookup %s: %w", name, err)
	}
	repos[name] = repo.ID
	return repo.ID, true, nil
}

// Backfill reads Wharf access logs from r and applies every countable line.
// dryRun parses and reports without writing. Running it again on an
// overlapping export skips request ids already in analytics_seen.
func Backfill(ctx context.Context, sqlDB *sql.DB, r io.Reader, dryRun bool) (Summary, error) {
	events, lines, err := readEvents(r)
	if err != nil {
		return Summary{LinesScanned: lines, DryRun: dryRun}, err
	}
	summary, err := Apply(ctx, sqlDB, events, dryRun)
	summary.LinesScanned = lines
	summary.DryRun = dryRun
	return summary, err
}
