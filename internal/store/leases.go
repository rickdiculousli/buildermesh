package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Lease is a mutex slot (land.<repo>, slot.<repo>.<name>, ready.<path>) held
// until ExpiresAt on the hub's clock.
type Lease struct {
	Slot      string
	Holder    string
	ExpiresAt time.Time
}

func scanLease(r scanner) (Lease, error) {
	var l Lease
	var exp int64
	err := r.Scan(&l.Slot, &l.Holder, &exp)
	l.ExpiresAt = fromUnix(exp)
	return l, err
}

// AcquireLease gives slot to holder for ttl if it is free, expired, or already
// holder's (which extends it). Otherwise it returns the current lease and
// ErrLeaseHeld.
func (s *Store) AcquireLease(ctx context.Context, slot, holder string, ttl time.Duration) (Lease, error) {
	if slot == "" || holder == "" || ttl <= 0 {
		return Lease{}, fmt.Errorf("acquire lease %q: slot, holder and a positive ttl are required: %w", slot, ErrInvalid)
	}
	now := s.now().Unix()
	l := Lease{Slot: slot, Holder: holder, ExpiresAt: fromUnix(now + seconds(ttl))}
	err := s.write(ctx, func(tx *sql.Tx) error {
		n, err := affected(tx.ExecContext(ctx, `INSERT INTO leases(slot, holder, expires_at) VALUES(?,?,?)
			ON CONFLICT(slot) DO UPDATE SET holder = excluded.holder, expires_at = excluded.expires_at
			WHERE leases.holder = excluded.holder OR leases.expires_at <= ?`, slot, holder, l.ExpiresAt.Unix(), now))
		if err != nil || n > 0 {
			return err
		}
		if l, err = scanLease(tx.QueryRowContext(ctx, `SELECT slot, holder, expires_at FROM leases WHERE slot = ?`, slot)); err != nil {
			return err
		}
		return fmt.Errorf("lease %s held by %s: %w", slot, l.Holder, ErrLeaseHeld)
	})
	return l, err
}

// RenewLease extends holder's lease on slot by ttl from now. It succeeds even
// after expiry as long as nobody else has taken the slot since.
func (s *Store) RenewLease(ctx context.Context, slot, holder string, ttl time.Duration) (Lease, error) {
	if ttl <= 0 {
		return Lease{}, fmt.Errorf("renew lease %s: ttl %s: %w", slot, ttl, ErrInvalid)
	}
	l := Lease{Slot: slot, Holder: holder, ExpiresAt: fromUnix(s.now().Unix() + seconds(ttl))}
	n, err := affected(s.w.ExecContext(ctx, `UPDATE leases SET expires_at = ? WHERE slot = ? AND holder = ?`, l.ExpiresAt.Unix(), slot, holder))
	if err == nil && n == 0 {
		err = fmt.Errorf("lease %s: %s: %w", slot, holder, ErrNotHolder)
	}
	return l, err
}

// ReleaseLease frees holder's lease on slot. Releasing a free slot is a
// no-op; releasing someone else's is ErrNotHolder.
func (s *Store) ReleaseLease(ctx context.Context, slot, holder string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		n, err := affected(tx.ExecContext(ctx, `DELETE FROM leases WHERE slot = ? AND holder = ?`, slot, holder))
		if err != nil || n > 0 {
			return err
		}
		var other string
		err = tx.QueryRowContext(ctx, `SELECT holder FROM leases WHERE slot = ?`, slot).Scan(&other)
		if isNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("lease %s held by %s: %w", slot, other, ErrNotHolder)
	})
}

// GetLease is slot's live lease; ok is false when it is free or expired.
func (s *Store) GetLease(ctx context.Context, slot string) (Lease, bool, error) {
	return found(one(ctx, s.r, scanLease, "lease "+slot,
		`SELECT slot, holder, expires_at FROM leases WHERE slot = ? AND expires_at > ?`, slot, s.now().Unix()))
}

// ForceReleaseLease frees slot whoever holds it (the operator's way out of
// a holder that died); freeing a free slot is a no-op. It returns the
// holder it freed, empty when none.
func (s *Store) ForceReleaseLease(ctx context.Context, slot string) (string, error) {
	var holder string
	err := s.w.QueryRowContext(ctx, `DELETE FROM leases WHERE slot = ? RETURNING holder`, slot).Scan(&holder)
	if isNoRows(err) {
		return "", nil
	}
	return holder, err
}
