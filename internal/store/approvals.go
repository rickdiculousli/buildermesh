package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// ApprovalStatus is where a human approval stands.
type ApprovalStatus string

const (
	ApprovalPending  ApprovalStatus = "pending"
	ApprovalApproved ApprovalStatus = "approved"
	ApprovalDenied   ApprovalStatus = "denied"
	ApprovalExpired  ApprovalStatus = "expired"
)

// Approval is one request waiting on a human at box.
type Approval struct {
	ID          string
	Box         string
	Kind        string // level | repo_edit
	Target      string // repo name
	Summary     string
	PayloadJSON string
	Status      ApprovalStatus
	// Sig is the approval key's signature the resolver attached (hex):
	// for an approved level approval, auth.SignLevelApproval of it.
	Sig        string
	CreatedAt  time.Time
	ResolvedAt time.Time
}

const approvalCols = `id, box, kind, target, summary, payload_json, status, sig, created_at, resolved_at`

func scanApproval(r scanner) (Approval, error) {
	var a Approval
	var created int64
	var resolved sql.NullInt64
	err := r.Scan(&a.ID, &a.Box, &a.Kind, &a.Target, &a.Summary, &a.PayloadJSON, &a.Status, &a.Sig, &created, &resolved)
	a.CreatedAt, a.ResolvedAt = fromUnix(created), fromNull(resolved)
	return a, err
}

// CreateApproval stores a pending approval (a random ID when unset),
// appending evs in the same transaction. A level approval supersedes its
// box's pending level approvals of the same repo, which it expires: only
// the newest move is worth approving.
func (s *Store) CreateApproval(ctx context.Context, a Approval, evs ...Event) (Approval, error) {
	if a.Box == "" || a.Kind == "" || a.Target == "" {
		return Approval{}, fmt.Errorf("create approval: box, kind and target are required: %w", ErrInvalid)
	}
	if a.ID == "" {
		a.ID = NewID()
	}
	a.Status, a.Sig, a.CreatedAt, a.ResolvedAt, a.PayloadJSON = ApprovalPending, "", s.now(), time.Time{}, or(a.PayloadJSON, "{}")
	err := s.write(ctx, func(tx *sql.Tx) error {
		n, err := affected(tx.ExecContext(ctx, `INSERT INTO approvals(id, box, kind, target, summary, payload_json, status, created_at)
			VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
			a.ID, a.Box, a.Kind, a.Target, a.Summary, a.PayloadJSON, a.Status, a.CreatedAt.Unix()))
		if err == nil && n == 0 {
			err = fmt.Errorf("approval %s: %w", a.ID, ErrExists)
		}
		if err != nil {
			return err
		}
		if a.Kind == "level" {
			if _, err := tx.ExecContext(ctx, `UPDATE approvals SET status = ?, resolved_at = ?
				WHERE box = ? AND kind = 'level' AND target = ? AND status = ? AND id != ?`,
				ApprovalExpired, a.CreatedAt.Unix(), a.Box, a.Target, ApprovalPending, a.ID); err != nil {
				return err
			}
		}
		return insertEvents(ctx, tx, a.CreatedAt, evs)
	})
	return a, err
}

func (s *Store) GetApproval(ctx context.Context, id string) (Approval, error) {
	return one(ctx, s.r, scanApproval, "approval "+id, `SELECT `+approvalCols+` FROM approvals WHERE id = ?`, id)
}

// ListApprovals is box's approvals in status, oldest first; empty box or
// status matches all.
func (s *Store) ListApprovals(ctx context.Context, box string, status ApprovalStatus) ([]Approval, error) {
	var where []string
	var args []any
	if box != "" {
		where, args = append(where, "box = ?"), append(args, box)
	}
	if status != "" {
		where, args = append(where, "status = ?"), append(args, status)
	}
	q := `SELECT ` + approvalCols + ` FROM approvals`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	return list(ctx, s.r, scanApproval, q+` ORDER BY created_at, rowid`, args...)
}

// RepoWrite is the registry change an approved repo_edit applies: Put a
// row, or Delete one by name.
type RepoWrite struct {
	Put    *Repo
	Delete string
}

// ResolveApproval settles a pending approval, keeping sig (the resolver's
// signature, "" for none), and, in the same transaction, applies apply
// when it is approved and appends evs. Resolving it again to
// the same status is a no-op that applies and appends nothing; to a
// different one is ErrConflict.
func (s *Store) ResolveApproval(ctx context.Context, id string, status ApprovalStatus, sig string, apply *RepoWrite, evs ...Event) error {
	if status != ApprovalApproved && status != ApprovalDenied && status != ApprovalExpired {
		return fmt.Errorf("resolve approval %s: status %q: %w", id, status, ErrInvalid)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		a, err := one(ctx, tx, scanApproval, "approval "+id, `SELECT `+approvalCols+` FROM approvals WHERE id = ?`, id)
		switch {
		case err != nil, a.Status == status:
			return err
		case a.Status != ApprovalPending:
			return fmt.Errorf("approval %s is %s: %w", id, a.Status, ErrConflict)
		}
		if apply != nil && status == ApprovalApproved {
			switch {
			case apply.Put != nil:
				err = s.upsertRepo(ctx, tx, *apply.Put)
			case apply.Delete != "":
				err = deleteRepo(ctx, tx, apply.Delete)
			}
			if err != nil {
				return err
			}
		}
		now := s.now()
		if _, err = tx.ExecContext(ctx, `UPDATE approvals SET status = ?, sig = ?, resolved_at = ? WHERE id = ?`, status, sig, now.Unix(), id); err != nil {
			return err
		}
		return insertEvents(ctx, tx, now, evs)
	})
}
