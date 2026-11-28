package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Node is one lead, executor, round, engineer, fixer or routine session.
// SpecID 0 and a zero SettledAt mean none.
type Node struct {
	Path         string
	Role         string
	Parent       string
	Family       string
	Repo         string
	SpecID       int
	Host         string
	Branch       string
	RunnerKind   string
	RunnerThread string
	Model        string
	State        State
	StateText    string
	StateAt      time.Time
	HoldGate     string // "" | land | now
	HoldText     string
	ReadyPhase   string // "" | queued | refused | landed | cancelled
	ReadyText    string
	SettledAt    time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

var (
	holdGates   = map[string]bool{"land": true, "now": true}
	readyPhases = map[string]bool{"": true, "queued": true, "refused": true, "landed": true, "cancelled": true}
)

const nodeCols = `path, role, parent, family, repo, spec_id, host, branch, runner_kind, runner_thread, model,
	state, state_text, state_at, hold_gate, hold_text, ready_phase, ready_text, settled_at, created_at, updated_at`

func scanNode(r scanner) (Node, error) {
	var n Node
	var spec, settled sql.NullInt64
	var stateAt, created, updated int64
	err := r.Scan(&n.Path, &n.Role, &n.Parent, &n.Family, &n.Repo, &spec, &n.Host, &n.Branch, &n.RunnerKind, &n.RunnerThread, &n.Model,
		&n.State, &n.StateText, &stateAt, &n.HoldGate, &n.HoldText, &n.ReadyPhase, &n.ReadyText, &settled, &created, &updated)
	n.SpecID = int(spec.Int64)
	n.StateAt, n.SettledAt, n.CreatedAt, n.UpdatedAt = fromUnix(stateAt), fromNull(settled), fromUnix(created), fromUnix(updated)
	return n, err
}

// CreateNode inserts n (state idle when unset) and returns it as stored.
// A node already at n.Path is ErrExists.
func (s *Store) CreateNode(ctx context.Context, n Node) (Node, error) {
	if n.Path == "" || n.Role == "" || n.Host == "" {
		return Node{}, fmt.Errorf("create node %q: path, role and host are required: %w", n.Path, ErrInvalid)
	}
	if n.State == "" {
		n.State = Idle
	}
	if !n.State.Valid() {
		return Node{}, fmt.Errorf("create node %s: state %q: %w", n.Path, n.State, ErrInvalid)
	}
	if n.HoldGate != "" && !holdGates[n.HoldGate] || !readyPhases[n.ReadyPhase] {
		return Node{}, fmt.Errorf("create node %s: hold %q or ready %q: %w", n.Path, n.HoldGate, n.ReadyPhase, ErrInvalid)
	}
	now := s.now()
	n.StateAt, n.CreatedAt, n.UpdatedAt = now, now, now
	c, err := affected(s.w.ExecContext(ctx, `INSERT INTO nodes(`+nodeCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(path) DO NOTHING`,
		n.Path, n.Role, n.Parent, n.Family, n.Repo, nullInt(n.SpecID), n.Host, n.Branch, n.RunnerKind, n.RunnerThread, n.Model,
		n.State, n.StateText, now.Unix(), n.HoldGate, n.HoldText, n.ReadyPhase, n.ReadyText, nullTime(n.SettledAt), now.Unix(), now.Unix()))
	if err != nil {
		return Node{}, err
	}
	if c == 0 {
		return Node{}, fmt.Errorf("node %s: %w", n.Path, ErrExists)
	}
	return n, nil
}

func (s *Store) GetNode(ctx context.Context, path string) (Node, error) {
	return one(ctx, s.r, scanNode, "node "+path, `SELECT `+nodeCols+` FROM nodes WHERE path = ?`, path)
}

// NodeFilter narrows ListNodes; zero fields match everything.
type NodeFilter struct {
	Repo, Parent, Family, Host, Role string
	States                           []State
}

func (s *Store) ListNodes(ctx context.Context, f NodeFilter) ([]Node, error) {
	var where []string
	var args []any
	for col, v := range map[string]string{"repo": f.Repo, "parent": f.Parent, "family": f.Family, "host": f.Host, "role": f.Role} {
		if v != "" {
			where, args = append(where, col+" = ?"), append(args, v)
		}
	}
	if len(f.States) > 0 {
		c, a := in("state", f.States)
		where, args = append(where, c), append(args, a...)
	}
	q := `SELECT ` + nodeCols + ` FROM nodes`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	return list(ctx, s.r, scanNode, q+` ORDER BY path`, args...)
}

// NodeUpdate names the fields UpdateNodeFields changes; nil leaves a field as
// it is. A zero *SettledAt clears it.
type NodeUpdate struct {
	Branch, RunnerKind, RunnerThread, Model *string
	SpecID                                  *int
	SettledAt                               *time.Time
}

func (s *Store) UpdateNodeFields(ctx context.Context, path string, u NodeUpdate) error {
	set := []string{"updated_at = ?"}
	args := []any{s.now().Unix()}
	add := func(col string, v any) { set, args = append(set, col+" = ?"), append(args, v) }
	for col, v := range map[string]*string{"branch": u.Branch, "runner_kind": u.RunnerKind, "runner_thread": u.RunnerThread, "model": u.Model} {
		if v != nil {
			add(col, *v)
		}
	}
	if u.SpecID != nil {
		add("spec_id", nullInt(*u.SpecID))
	}
	if u.SettledAt != nil {
		add("settled_at", nullTime(*u.SettledAt))
	}
	return s.updateNode(ctx, path, strings.Join(set, ", "), args...)
}

func (s *Store) updateNode(ctx context.Context, path, set string, args ...any) error {
	n, err := affected(s.w.ExecContext(ctx, `UPDATE nodes SET `+set+` WHERE path = ?`, append(args, path)...))
	if err == nil && n == 0 {
		err = fmt.Errorf("node %s: %w", path, ErrNotFound)
	}
	return err
}

func (s *Store) DeleteNode(ctx context.Context, path string) error {
	n, err := affected(s.w.ExecContext(ctx, `DELETE FROM nodes WHERE path = ?`, path))
	if err == nil && n == 0 {
		err = fmt.Errorf("node %s: %w", path, ErrNotFound)
	}
	return err
}

// SetHold puts a lead hold on the node: gate "land" stops it before landing,
// "now" at its next turn.
func (s *Store) SetHold(ctx context.Context, path, gate, text string) error {
	if !holdGates[gate] {
		return fmt.Errorf("hold %s: gate %q: %w", path, gate, ErrInvalid)
	}
	return s.updateNode(ctx, path, `hold_gate = ?, hold_text = ?, updated_at = ?`, gate, text, s.now().Unix())
}

func (s *Store) ClearHold(ctx context.Context, path string) error {
	return s.updateNode(ctx, path, `hold_gate = '', hold_text = '', updated_at = ?`, s.now().Unix())
}

// SetReady records where the node's landing request stands.
func (s *Store) SetReady(ctx context.Context, path, phase, text string) error {
	if !readyPhases[phase] {
		return fmt.Errorf("ready %s: phase %q: %w", path, phase, ErrInvalid)
	}
	return s.updateNode(ctx, path, `ready_phase = ?, ready_text = ?, updated_at = ?`, phase, text, s.now().Unix())
}

// Transition moves a node to a new state and records why as one event.
type Transition struct {
	Path           string
	To             State
	Actor          string // the event's from_actor
	Kind           string // the event's kind: started, progress, ask, blocked, stopped, done, ...
	Text           string // becomes the node's state_text and the event's text
	PayloadJSON    string
	IdempotencyKey string // optional; a repeat returns the first event's seq and dup
}

// TransitionNode checks the move is legal, updates the node and appends its
// event in one transaction. A repeated IdempotencyKey changes nothing and
// returns the original event's seq with dup true.
func (s *Store) TransitionNode(ctx context.Context, t Transition) (seq int64, dup bool, err error) {
	if t.Kind == "" || t.Actor == "" {
		return 0, false, fmt.Errorf("transition %s: kind and actor are required: %w", t.Path, ErrInvalid)
	}
	now := s.now()
	err = s.write(ctx, func(tx *sql.Tx) error {
		if seq, dup, err = existingEvent(ctx, tx, t.IdempotencyKey); err != nil || dup {
			return err
		}
		var from State
		if err := tx.QueryRowContext(ctx, `SELECT state FROM nodes WHERE path = ?`, t.Path).Scan(&from); err != nil {
			if isNoRows(err) {
				return fmt.Errorf("node %s: %w", t.Path, ErrNotFound)
			}
			return err
		}
		if !Legal(from, t.To) {
			return fmt.Errorf("node %s: %s -> %s: %w", t.Path, from, t.To, ErrIllegalTransition)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE nodes SET state = ?, state_text = ?, state_at = ?, updated_at = ? WHERE path = ?`,
			t.To, t.Text, now.Unix(), now.Unix(), t.Path); err != nil {
			return err
		}
		seq, err = insertEvent(ctx, tx, Event{At: now, From: t.Actor, Kind: t.Kind, Text: t.Text, PayloadJSON: t.PayloadJSON, IdempotencyKey: t.IdempotencyKey})
		return err
	})
	return seq, dup, err
}
