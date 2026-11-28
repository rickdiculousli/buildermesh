package store

import (
	"context"
	"database/sql"
	"fmt"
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
	e.At = fromUnix(at)
	return e, err
}

// AppendEvent appends e at now. A repeated IdempotencyKey appends nothing and
// returns the original seq with dup true.
func (s *Store) AppendEvent(ctx context.Context, e Event) (seq int64, dup bool, err error) {
	if e.From == "" || e.Kind == "" {
		return 0, false, fmt.Errorf("append event: from and kind are required: %w", ErrInvalid)
	}
	e.At = s.now()
	err = s.write(ctx, func(tx *sql.Tx) error {
		if seq, dup, err = existingEvent(ctx, tx, e.IdempotencyKey); err != nil || dup {
			return err
		}
		seq, err = insertEvent(ctx, tx, e)
		return err
	})
	return seq, dup, err
}

// existingEvent is the seq already holding key, if any. Run under the write
// lock, so no other writer can insert the key between this and insertEvent.
func existingEvent(ctx context.Context, tx *sql.Tx, key string) (int64, bool, error) {
	if key == "" {
		return 0, false, nil
	}
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT seq FROM events WHERE idempotency_key = ?`, key).Scan(&seq)
	if isNoRows(err) {
		return 0, false, nil
	}
	return seq, err == nil, err
}

func insertEvent(ctx context.Context, tx *sql.Tx, e Event) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO events(at, from_actor, to_actor, kind, text, payload_json, idempotency_key)
		VALUES(?,?,?,?,?,?,?)`, e.At.Unix(), e.From, e.To, e.Kind, e.Text, or(e.PayloadJSON, "{}"), nullStr(e.IdempotencyKey))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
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
	m.CreatedAt, m.ReadAt = fromUnix(created), fromNull(read)
	return m, err
}

// SendInbox queues m for m.To. A repeated IdempotencyKey sends nothing and
// returns the original id with dup true.
func (s *Store) SendInbox(ctx context.Context, m InboxMsg) (id int64, dup bool, err error) {
	if m.To == "" || m.From == "" || m.Kind == "" {
		return 0, false, fmt.Errorf("send inbox: to, from and kind are required: %w", ErrInvalid)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		if m.IdempotencyKey != "" {
			err := tx.QueryRowContext(ctx, `SELECT id FROM inbox WHERE idempotency_key = ?`, m.IdempotencyKey).Scan(&id)
			if err == nil {
				dup = true
				return nil
			}
			if !isNoRows(err) {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO inbox(to_path, from_actor, kind, body, meta_json, created_at, idempotency_key)
			VALUES(?,?,?,?,?,?,?)`, m.To, m.From, m.Kind, m.Body, or(m.MetaJSON, "{}"), s.now().Unix(), nullStr(m.IdempotencyKey))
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
