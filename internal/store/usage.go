package store

import (
	"context"
	"database/sql"
	"time"
)

// Usage is one turn's or job's token and cost row.
type Usage struct {
	ID              int64
	At              time.Time
	Box             string
	Repo            string
	NodePath        string
	Role            string
	Model           string
	InputTokens     int64
	OutputTokens    int64
	CacheReadTokens int64
	CostUSD         float64
}

// AddUsage records u (at now when At is zero) and returns its id.
func (s *Store) AddUsage(ctx context.Context, u Usage) (int64, error) {
	if u.At.IsZero() {
		u.At = s.now()
	}
	res, err := s.w.ExecContext(ctx, `INSERT INTO usage(at, box, repo, node_path, role, model, input_tokens, output_tokens, cache_read_tokens, cost_usd)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, u.At.Unix(), u.Box, u.Repo, u.NodePath, u.Role, u.Model, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CostUSD)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListUsage is every usage row at or after since, oldest first.
func (s *Store) ListUsage(ctx context.Context, since time.Time) ([]Usage, error) {
	return list(ctx, s.r, func(r scanner) (Usage, error) {
		var u Usage
		var at int64
		err := r.Scan(&u.ID, &at, &u.Box, &u.Repo, &u.NodePath, &u.Role, &u.Model, &u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CostUSD)
		u.At = fromUnix(at)
		return u, err
	}, `SELECT id, at, box, repo, node_path, role, model, input_tokens, output_tokens, cache_read_tokens, cost_usd
		FROM usage WHERE at >= ? ORDER BY at, id`, since.Unix())
}

// RetentionPolicy is how long each table keeps rows; zero keeps them forever.
type RetentionPolicy struct {
	BoxMetrics, Events, Inbox, Jobs, Usage, Results time.Duration
}

// DefaultRetention keeps box metrics 7 days, the logs 90, results forever.
var DefaultRetention = RetentionPolicy{
	BoxMetrics: 7 * 24 * time.Hour,
	Events:     90 * 24 * time.Hour,
	Inbox:      90 * 24 * time.Hour,
	Jobs:       90 * 24 * time.Hour,
	Usage:      90 * 24 * time.Hour,
}

// PruneRetention deletes rows older than p allows, in one transaction, and
// returns how many it deleted per table. Queued and running jobs and
// unread inbox messages are never pruned.
func (s *Store) PruneRetention(ctx context.Context, p RetentionPolicy) (map[string]int64, error) {
	now := s.now()
	rules := []struct {
		table, where string
		keep         time.Duration
	}{
		{"box_metrics", "at < ?", p.BoxMetrics},
		{"events", "at < ?", p.Events},
		{"inbox", "read_at IS NOT NULL AND created_at < ?", p.Inbox},
		{"jobs", "finished_at < ? AND status IN ('ok', 'fail', 'cancelled')", p.Jobs},
		{"usage", "at < ?", p.Usage},
		{"results", "recorded_at < ?", p.Results},
	}
	out := map[string]int64{}
	err := s.write(ctx, func(tx *sql.Tx) error {
		for _, r := range rules {
			if r.keep <= 0 {
				continue
			}
			n, err := affected(tx.ExecContext(ctx, `DELETE FROM `+r.table+` WHERE `+r.where, now.Add(-r.keep).Unix()))
			if err != nil {
				return err
			}
			out[r.table] = n
		}
		return nil
	})
	return out, err
}
