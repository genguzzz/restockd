package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
)

// migratePollSamples 建轮询记录表：每次整站轮询一行，时间为 unix 毫秒。
func migratePollSamples(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS poll_samples (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	site_id TEXT NOT NULL,
	at INTEGER NOT NULL,
	next_at INTEGER NOT NULL,
	state TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	products INTEGER NOT NULL DEFAULT 0,
	route TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	challenges INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_poll_samples_site_at ON poll_samples(site_id, at);
CREATE INDEX IF NOT EXISTS idx_poll_samples_at ON poll_samples(at)`)
	return err
}

// AddPollSample 记一次轮询。
func (s *Store) AddPollSample(ctx context.Context, sample domain.PollSample) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO poll_samples(site_id, at, next_at, state, duration_ms, products, route, reason, detail, challenges) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sample.SiteID, sample.At.UnixMilli(), sample.NextAt.UnixMilli(), string(sample.State), sample.DurationMs, sample.Products, sample.Route, sample.Reason, sample.Detail, sample.Challenges)
	return err
}

// PollSamples 各站点 [since, until) 内的轮询记录（按时间升序），另附 since 之前 lookback 内最近的一条
// （决定窗口起点的状态：低频轮询的站点上一条可能在窗口外）。siteID 为空表示全部站点。
func (s *Store) PollSamples(ctx context.Context, siteID string, since, until time.Time, lookback time.Duration) (map[string][]domain.PollSample, error) {
	const columns = `site_id, at, next_at, state, duration_ms, products, route, reason, detail, challenges`
	filter, args := "", []any{}
	if siteID != "" {
		filter, args = " AND site_id=?", []any{siteID}
	}
	query := `SELECT ` + columns + ` FROM poll_samples WHERE id IN (
	SELECT (SELECT id FROM poll_samples p WHERE p.site_id=s.site_id AND p.at < ? AND p.at >= ? ORDER BY p.at DESC LIMIT 1)
	FROM (SELECT DISTINCT site_id FROM poll_samples WHERE at < ? AND at >= ?` + filter + `) s)
UNION ALL
SELECT ` + columns + ` FROM poll_samples WHERE at >= ? AND at < ?` + filter + `
ORDER BY site_id, at`
	sinceMs, fromMs, untilMs := since.UnixMilli(), since.Add(-lookback).UnixMilli(), until.UnixMilli()
	all := append([]any{sinceMs, fromMs, sinceMs, fromMs}, args...)
	all = append(all, sinceMs, untilMs)
	all = append(all, args...)
	rows, err := s.db.QueryContext(ctx, query, all...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]domain.PollSample{}
	for rows.Next() {
		var sample domain.PollSample
		var at, next int64
		var state string
		if err := rows.Scan(&sample.SiteID, &at, &next, &state, &sample.DurationMs, &sample.Products, &sample.Route, &sample.Reason, &sample.Detail, &sample.Challenges); err != nil {
			return nil, err
		}
		sample.At, sample.NextAt, sample.State = time.UnixMilli(at).UTC(), time.UnixMilli(next).UTC(), domain.PollState(state)
		out[sample.SiteID] = append(out[sample.SiteID], sample)
	}
	return out, rows.Err()
}

// LastPollState 站点最近一条记录的状态；没有记录时为空。
func (s *Store) LastPollState(ctx context.Context, siteID string) (domain.PollState, error) {
	var state string
	err := s.db.QueryRowContext(ctx, `SELECT state FROM poll_samples WHERE site_id=? ORDER BY at DESC LIMIT 1`, siteID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return domain.PollState(state), err
}

// PrunePollSamples 删除早于 before 的轮询记录。
func (s *Store) PrunePollSamples(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM poll_samples WHERE at < ?`, before.UnixMilli())
	return err
}
