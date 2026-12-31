-- Pull and egress rollups. day is UTC midnight as unix seconds.
-- The seen-request insert is the idempotency watermark: ON CONFLICT DO
-- NOTHING returns no row, and the caller skips the counters.

-- name: InsertAnalyticsSeen :one
INSERT INTO analytics_seen (request_id)
VALUES (sqlc.arg('request_id'))
ON CONFLICT (request_id) DO NOTHING
RETURNING request_id;

-- name: AddRepoAnalyticsDaily :exec
INSERT INTO repo_analytics_daily (
    repo_id, day, pulls, tag_pulls, digest_pulls, egress_bytes
) VALUES (
    sqlc.arg('repo_id'),
    sqlc.arg('day'),
    sqlc.arg('pulls'),
    sqlc.arg('tag_pulls'),
    sqlc.arg('digest_pulls'),
    sqlc.arg('egress_bytes')
)
ON CONFLICT (repo_id, day) DO UPDATE SET
    pulls = pulls + excluded.pulls,
    tag_pulls = tag_pulls + excluded.tag_pulls,
    digest_pulls = digest_pulls + excluded.digest_pulls,
    egress_bytes = egress_bytes + excluded.egress_bytes;

-- name: AddTagAnalyticsDaily :exec
INSERT INTO tag_analytics_daily (repo_id, tag, day, pulls)
VALUES (
    sqlc.arg('repo_id'),
    sqlc.arg('tag'),
    sqlc.arg('day'),
    sqlc.arg('pulls')
)
ON CONFLICT (repo_id, tag, day) DO UPDATE SET
    pulls = pulls + excluded.pulls;

-- name: SumRepoAnalyticsSince :one
SELECT CAST(COALESCE(SUM(pulls), 0) AS INTEGER)         AS pulls,
       CAST(COALESCE(SUM(tag_pulls), 0) AS INTEGER)     AS tag_pulls,
       CAST(COALESCE(SUM(digest_pulls), 0) AS INTEGER)  AS digest_pulls,
       CAST(COALESCE(SUM(egress_bytes), 0) AS INTEGER)  AS egress_bytes
FROM repo_analytics_daily
WHERE repo_id = sqlc.arg('repo_id')
  AND day >= sqlc.arg('since');

-- name: ListRepoAnalyticsDaily :many
SELECT day, pulls
FROM repo_analytics_daily
WHERE repo_id = sqlc.arg('repo_id')
  AND day >= sqlc.arg('since')
  AND day <= sqlc.arg('until')
ORDER BY day ASC;

-- name: ListTagPullTotals :many
SELECT tag,
       CAST(COALESCE(SUM(pulls), 0) AS INTEGER) AS pulls
FROM tag_analytics_daily
WHERE repo_id = sqlc.arg('repo_id')
GROUP BY tag
ORDER BY tag ASC;

-- Catalog totals. Repositories with no rollup rows are absent; callers
-- treat a missing id as zero. pulls_30d is the sum of days on or after
-- since, which the dashboard sets to the start of the 30-day window.

-- name: ListRepositoryPullStats :many
SELECT repo_id,
       CAST(COALESCE(SUM(pulls), 0) AS INTEGER) AS pulls,
       CAST(COALESCE(SUM(CASE WHEN day >= sqlc.arg('since') THEN pulls ELSE 0 END), 0) AS INTEGER) AS pulls_30d
FROM repo_analytics_daily
GROUP BY repo_id;
