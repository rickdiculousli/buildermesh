package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Box is one machine on the mesh. Zero T3ExpiresAt means unknown.
type Box struct {
	Name           string
	Pubkey         []byte
	ApprovalPubkey []byte // the human's key (Keychain); nil when the box has none
	Role           string // admin | worker | secure
	OS             string // darwin | linux | windows
	Version        string
	Online         bool
	LastSeen       time.Time
	T3ExpiresAt    time.Time
	Notes          string
	ReposJSON      string // disk-verified per-repo status
}

// BoxMetrics is one heartbeat's CPU, memory and disk sample.
type BoxMetrics struct {
	At             time.Time
	Box            string
	CPUPct         float64
	MemUsedBytes   int64
	MemTotalBytes  int64
	DiskUsedBytes  int64
	DiskTotalBytes int64
}

// Heartbeat is what a box reports every 30 s. Empty strings and a zero
// T3ExpiresAt keep the stored value; nil Metrics records no sample.
type Heartbeat struct {
	Box         string
	Version     string
	OS          string
	T3ExpiresAt time.Time
	ReposJSON   string
	Metrics     *BoxMetrics
	Backfill    []BoxMetrics
	Notes       *string // nil keeps the box's notes
}

const boxCols = `name, pubkey, approval_pubkey, role, os, version, online, last_seen, t3_expires_at, notes, repos_json`

func scanBox(r scanner) (Box, error) {
	var b Box
	var online int
	var last int64
	var t3 sql.NullInt64
	err := r.Scan(&b.Name, &b.Pubkey, &b.ApprovalPubkey, &b.Role, &b.OS, &b.Version, &online, &last, &t3, &b.Notes, &b.ReposJSON)
	b.Online, b.LastSeen, b.T3ExpiresAt = online != 0, fromUnix(last), fromNull(t3)
	return b, err
}

// UpsertBox writes b, creating the box if absent. On an existing box the
// key, role, online and LastSeen (zero is now) are always written, while an
// empty approval key, OS, version, T3 expiry, notes or repos keep what is
// stored, so a box re-joining keeps what it last reported.
func (s *Store) UpsertBox(ctx context.Context, b Box) error {
	if b.Name == "" {
		return fmt.Errorf("upsert box: empty name: %w", ErrInvalid)
	}
	if b.LastSeen.IsZero() {
		b.LastSeen = s.now()
	}
	if b.Pubkey == nil {
		b.Pubkey = []byte{}
	}
	var approval any
	if len(b.ApprovalPubkey) > 0 {
		approval = b.ApprovalPubkey
	}
	_, err := s.w.ExecContext(ctx, `INSERT INTO boxes(`+boxCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET pubkey=excluded.pubkey, approval_pubkey=coalesce(excluded.approval_pubkey, boxes.approval_pubkey),
			role=excluded.role, os=coalesce(nullif(excluded.os, ''), boxes.os),
			version=coalesce(nullif(excluded.version, ''), boxes.version), online=excluded.online, last_seen=excluded.last_seen,
			t3_expires_at=coalesce(excluded.t3_expires_at, boxes.t3_expires_at), notes=coalesce(nullif(excluded.notes, ''), boxes.notes),
			repos_json=coalesce(nullif(excluded.repos_json, '{}'), boxes.repos_json)`,
		b.Name, b.Pubkey, approval, b.Role, b.OS, b.Version, boolInt(b.Online), b.LastSeen.Unix(), nullTime(b.T3ExpiresAt), b.Notes, or(b.ReposJSON, "{}"))
	return err
}

func (s *Store) GetBox(ctx context.Context, name string) (Box, error) {
	return one(ctx, s.r, scanBox, "box "+name, `SELECT `+boxCols+` FROM boxes WHERE name = ?`, name)
}

func (s *Store) ListBoxes(ctx context.Context) ([]Box, error) {
	return list(ctx, s.r, scanBox, `SELECT `+boxCols+` FROM boxes ORDER BY name`)
}

// DeleteBox removes the box and its metrics.
func (s *Store) DeleteBox(ctx context.Context, name string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		n, err := affected(tx.ExecContext(ctx, `DELETE FROM boxes WHERE name = ?`, name))
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("box %s: %w", name, ErrNotFound)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM box_metrics WHERE box = ?`, name)
		return err
	})
}

// HeartbeatBox marks the box online and seen now, records what it reports,
// and stores its metrics sample, all in one transaction.
func (s *Store) HeartbeatBox(ctx context.Context, hb Heartbeat) error {
	now := s.now().Unix()
	return s.write(ctx, func(tx *sql.Tx) error {
		n, err := affected(tx.ExecContext(ctx, `UPDATE boxes SET online = 1, last_seen = ?,
			version = coalesce(nullif(?, ''), version), os = coalesce(nullif(?, ''), os),
			t3_expires_at = coalesce(?, t3_expires_at), repos_json = coalesce(nullif(?, ''), repos_json), notes = coalesce(?, notes)
			WHERE name = ?`, now, hb.Version, hb.OS, nullTime(hb.T3ExpiresAt), hb.ReposJSON, hb.Notes, hb.Box))
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("box %s: %w", hb.Box, ErrNotFound)
		}
		if m := hb.Metrics; m != nil {
			if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO box_metrics(at, box, cpu_pct, mem_used_bytes, mem_total_bytes, disk_used_bytes, disk_total_bytes)
				VALUES(?,?,?,?,?,?,?)`, now, hb.Box, m.CPUPct, m.MemUsedBytes, m.MemTotalBytes, m.DiskUsedBytes, m.DiskTotalBytes); err != nil {
				return err
			}
		}
		for _, m := range hb.Backfill {
			if m.At.IsZero() {
				continue
			}
			if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO box_metrics(at, box, cpu_pct, mem_used_bytes, mem_total_bytes, disk_used_bytes, disk_total_bytes)
				VALUES(?,?,?,?,?,?,?)`, m.At.Unix(), hb.Box, m.CPUPct, m.MemUsedBytes, m.MemTotalBytes, m.DiskUsedBytes, m.DiskTotalBytes); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListBoxMetrics is box's samples at or after since, oldest first.
func (s *Store) ListBoxMetrics(ctx context.Context, box string, since time.Time) ([]BoxMetrics, error) {
	return list(ctx, s.r, func(r scanner) (BoxMetrics, error) {
		var m BoxMetrics
		var at int64
		err := r.Scan(&at, &m.Box, &m.CPUPct, &m.MemUsedBytes, &m.MemTotalBytes, &m.DiskUsedBytes, &m.DiskTotalBytes)
		m.At = fromUnix(at)
		return m, err
	}, `SELECT at, box, cpu_pct, mem_used_bytes, mem_total_bytes, disk_used_bytes, disk_total_bytes
		FROM box_metrics WHERE box = ? AND at >= ? ORDER BY at`, box, since.Unix())
}
