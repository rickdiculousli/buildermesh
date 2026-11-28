package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Event is one entry in the mesh's ordered log, the stream SSE replays.
type Event struct {
	Seq            int64
	At             time.Time
	From           string
	To             string
	Kind           string
	Text           string
	PayloadJSON    string
	IdempotencyKey string
}

const eventCols = `seq, at, from_actor, to_actor, kind, text, payload_json, coalesce(idempotency_key, '')`

func scanEvent(r scanner) (Event, error) {
	var e Event
	var at int64
	err := r.Scan(&e.Seq, &at, &e.From, &e.To, &e.Kind, &e.Text, &e.PayloadJSON, &e.IdempotencyKey)
	e.At, e.IdempotencyKey = fromUnix(at), unscoped(e.IdempotencyKey)
	return e, err
}

// scopedKey is an idempotency key as stored: the writer's actor, NUL, the
// key; so one actor's key never matches another's. Empty stays empty.
func scopedKey(actor, key string) string {
	if key == "" {
		return ""
	}
	return actor + "\x00" + key
}

// unscoped is a stored key without its actor.
func unscoped(k string) string {
	if _, key, ok := strings.Cut(k, "\x00"); ok {
		return key
	}
	return k
}

// AppendEvent appends e at now. A repeated IdempotencyKey from the same
// From appends nothing and returns the original seq with dup true.
func (s *Store) AppendEvent(ctx context.Context, e Event) (seq int64, dup bool, err error) {
	if e.From == "" || e.Kind == "" {
		return 0, false, fmt.Errorf("append event: from and kind are required: %w", ErrInvalid)
	}
	e.At = s.now()
	err = s.write(ctx, func(tx *sql.Tx) error {
		if seq, dup, err = existingEvent(ctx, tx, e.From, e.IdempotencyKey); err != nil || dup {
			return err
		}
		seq, err = insertEvent(ctx, tx, e)
		return err
	})
	return seq, dup, err
}

// existingEvent is the seq already holding actor's key, if any. Run under
// the write lock, so no other writer can insert the key between this and
// insertEvent.
func existingEvent(ctx context.Context, tx *sql.Tx, actor, key string) (int64, bool, error) {
	if key == "" {
		return 0, false, nil
	}
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT seq FROM events WHERE idempotency_key = ?`, scopedKey(actor, key)).Scan(&seq)
	if isNoRows(err) {
		return 0, false, nil
	}
	return seq, err == nil, err
}

func insertEvent(ctx context.Context, tx *sql.Tx, e Event) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO events(at, from_actor, to_actor, kind, text, payload_json, idempotency_key)
		VALUES(?,?,?,?,?,?,?)`, e.At.Unix(), e.From, e.To, e.Kind, e.Text, or(e.PayloadJSON, "{}"), nullStr(scopedKey(e.From, e.IdempotencyKey)))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// insertEvents appends evs at now inside tx, for a write whose events must
// commit with it or not at all. Their idempotency keys are ignored.
func insertEvents(ctx context.Context, tx *sql.Tx, now time.Time, evs []Event) error {
	for _, e := range evs {
		if e.From == "" || e.Kind == "" {
			return fmt.Errorf("event: from and kind are required: %w", ErrInvalid)
		}
		e.At, e.IdempotencyKey = now, ""
		if _, err := insertEvent(ctx, tx, e); err != nil {
			return err
		}
	}
	return nil
}

// EventFilter narrows ListEvents; zero fields match everything.
type EventFilter struct {
	From, To string
	Kinds    []string
}

// ListEvents is up to limit events after afterSeq, in order (limit <= 0 is
// 1000): the SSE catch-up read.
func (s *Store) ListEvents(ctx context.Context, afterSeq int64, limit int, f EventFilter) ([]Event, error) {
	if limit <= 0 {
		limit = 1000
	}
	where := []string{"seq > ?"}
	args := []any{afterSeq}
	if f.From != "" {
		where, args = append(where, "from_actor = ?"), append(args, f.From)
	}
	if f.To != "" {
		where, args = append(where, "to_actor = ?"), append(args, f.To)
	}
	if len(f.Kinds) > 0 {
		c, a := in("kind", f.Kinds)
		where, args = append(where, c), append(args, a...)
	}
	return list(ctx, s.r, scanEvent, `SELECT `+eventCols+` FROM events WHERE `+strings.Join(where, " AND ")+` ORDER BY seq LIMIT ?`, append(args, limit)...)
}

// RecentEvents is the newest limit events (limit <= 0 is 50), oldest of
// them first: with node, only those about it (its payload's node, as every
// node write and transition records) or from it; with kind, only that kind.
func (s *Store) RecentEvents(ctx context.Context, node, kind string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 50
	}
	evs, err := list(ctx, s.r, scanEvent, `SELECT `+eventCols+` FROM events
		WHERE (? = '' OR from_actor = ? OR to_actor = ? OR json_extract(payload_json, '$.node') = ?) AND (? = '' OR kind = ?)
		ORDER BY seq DESC LIMIT ?`, node, node, node, node, kind, kind, limit)
	slices.Reverse(evs)
	return evs, err
}

// LastEventSeq is the highest seq the log ever handed out (0 for a new
// log), kept even when retention has pruned that event: a stream client
// past it is following a log that was recreated.
func (s *Store) LastEventSeq(ctx context.Context) (int64, error) {
	var seq int64
	err := s.r.QueryRowContext(ctx, `SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name = 'events'), 0)`).Scan(&seq)
	return seq, err
}

// InboxMsg is one message to a node. A zero ReadAt means unread.
type InboxMsg struct {
	ID             int64
	To             string
	From           string
	Kind           string // message | report | reply | release
	Body           string
	MetaJSON       string
	CreatedAt      time.Time
	ReadAt         time.Time
	IdempotencyKey string
}

const inboxCols = `id, to_path, from_actor, kind, body, meta_json, created_at, read_at, coalesce(idempotency_key, '')`

func scanInbox(r scanner) (InboxMsg, error) {
	var m InboxMsg
	var created int64
	var read sql.NullInt64
	err := r.Scan(&m.ID, &m.To, &m.From, &m.Kind, &m.Body, &m.MetaJSON, &created, &read, &m.IdempotencyKey)
	m.CreatedAt, m.ReadAt, m.IdempotencyKey = fromUnix(created), fromNull(read), unscoped(m.IdempotencyKey)
	return m, err
}

// SendInbox queues m for m.To. A repeated IdempotencyKey from the same From
// sends nothing and returns the original id with dup true.
func (s *Store) SendInbox(ctx context.Context, m InboxMsg) (id int64, dup bool, err error) {
	if m.To == "" || m.From == "" || m.Kind == "" {
		return 0, false, fmt.Errorf("send inbox: to, from and kind are required: %w", ErrInvalid)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		if m.IdempotencyKey != "" {
			err := tx.QueryRowContext(ctx, `SELECT id FROM inbox WHERE idempotency_key = ?`, scopedKey(m.From, m.IdempotencyKey)).Scan(&id)
			if err == nil {
				dup = true
				return nil
			}
			if !isNoRows(err) {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO inbox(to_path, from_actor, kind, body, meta_json, created_at, idempotency_key)
			VALUES(?,?,?,?,?,?,?)`, m.To, m.From, m.Kind, m.Body, or(m.MetaJSON, "{}"), s.now().Unix(), nullStr(scopedKey(m.From, m.IdempotencyKey)))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, dup, err
}

// ListInbox is up to limit of toPath's messages, oldest first (limit <= 0 is 1000).
func (s *Store) ListInbox(ctx context.Context, toPath string, unreadOnly bool, limit int) ([]InboxMsg, error) {
	if limit <= 0 {
		limit = 1000
	}
	q := `SELECT ` + inboxCols + ` FROM inbox WHERE to_path = ?`
	if unreadOnly {
		q += ` AND read_at IS NULL`
	}
	return list(ctx, s.r, scanInbox, q+` ORDER BY id LIMIT ?`, toPath, limit)
}

// MarkInboxRead marks message id read; marking it again keeps the first time.
func (s *Store) MarkInboxRead(ctx context.Context, id int64) error {
	n, err := affected(s.w.ExecContext(ctx, `UPDATE inbox SET read_at = coalesce(read_at, ?) WHERE id = ?`, s.now().Unix(), id))
	if err == nil && n == 0 {
		err = fmt.Errorf("inbox %d: %w", id, ErrNotFound)
	}
	return err
}
