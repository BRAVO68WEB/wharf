-- 000004_analytics: daily pull and egress rollups, plus the request-id
-- watermark shared by live tracking and log backfill.

CREATE TABLE IF NOT EXISTS repo_analytics_daily (
    repo_id      INTEGER NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    day          INTEGER NOT NULL,
    pulls        INTEGER NOT NULL DEFAULT 0,
    tag_pulls    INTEGER NOT NULL DEFAULT 0,
    digest_pulls INTEGER NOT NULL DEFAULT 0,
    egress_bytes INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (repo_id, day)
);

CREATE TABLE IF NOT EXISTS tag_analytics_daily (
    repo_id INTEGER NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    tag     TEXT    NOT NULL,
    day     INTEGER NOT NULL,
    pulls   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (repo_id, tag, day)
);

CREATE TABLE IF NOT EXISTS analytics_seen (
    request_id TEXT    PRIMARY KEY,
    seen_at    INTEGER NOT NULL DEFAULT (unixepoch())
);

CREATE INDEX IF NOT EXISTS idx_repo_analytics_day ON repo_analytics_daily (day);
CREATE INDEX IF NOT EXISTS idx_tag_analytics_repo_tag ON tag_analytics_daily (repo_id, tag);
