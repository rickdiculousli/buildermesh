// Package store is the hub's state: one SQLite database in WAL mode holding
// boxes, the repo registry, nodes, events, inboxes, jobs, results, leases,
// approvals, feedback, steps, usage and box metrics, with every multi-row
// change in one transaction. All times are hub server unix seconds read from
// Store.Now, never a client's clock.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound          = errors.New("store: not found")
	ErrExists            = errors.New("store: already exists")
	ErrIllegalTransition = errors.New("store: illegal state transition")
	ErrLeaseHeld         = errors.New("store: lease held by another holder")
	ErrNotHolder         = errors.New("store: not the holder")
	ErrConflict          = errors.New("store: conflicting state")
	ErrInvalid           = errors.New("store: invalid argument")
)

// Store is the hub database. w is the single writer connection (every write
// transaction is BEGIN IMMEDIATE on it, so writers queue in Go rather than
// failing SQLITE_BUSY); r serves concurrent snapshot reads. In memory both are
// the same single connection.
type Store struct {
	w, r *sql.DB
	// Now is the hub clock; tests replace it to control expiry. nil means time.Now.
	Now func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

var pragmas = []string{"busy_timeout(5000)", "foreign_keys(1)", "synchronous(NORMAL)"}

// Open opens (creating if absent) the database at path in WAL mode and runs
// any pending migrations.
func Open(path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// The hub's state is the box's: its dir 0700, the database 0600 before
	// SQLite opens it (its -wal and -shm files take the database's mode).
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(abs, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	for _, p := range []string{abs, abs + "-wal", abs + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	w, err := sql.Open("sqlite", fileDSN(abs, append([]string{"journal_mode(WAL)"}, pragmas...), "_txlock=immediate"))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	if err := migrate(context.Background(), w); err != nil {
		w.Close()
		return nil, err
	}
	r, err := sql.Open("sqlite", fileDSN(abs, append([]string{"query_only(1)"}, pragmas...), ""))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(max(4, runtime.NumCPU()))
	return &Store{w: w, r: r}, nil
}

// OpenMemory opens a private in-memory database (each :memory: connection is
// its own database, so parallel tests never share state) with the schema applied.
func OpenMemory() (*Store, error) {
	q := url.Values{"_pragma": pragmas, "_txlock": {"immediate"}}
	db, err := sql.Open("sqlite", ":memory:?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// The database lives in its one connection: never let the pool drop it.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	if err := migrate(context.Background(), db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{w: db, r: db}, nil
}

// fileDSN is a file: URI for p (C:\x on Windows becomes file:///C:/x).
func fileDSN(p string, pragma []string, extra string) string {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	q := url.Values{"_pragma": pragma}.Encode()
	if extra != "" {
		q += "&" + extra
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: q}).String()
}

// Close closes the database.
func (s *Store) Close() error {
	err := s.w.Close()
	if s.r != s.w {
		err = errors.Join(err, s.r.Close())
	}
	return err
}

// querier is what both *sql.DB and *sql.Tx offer.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type scanner interface{ Scan(dest ...any) error }

// write runs fn in one write transaction.
func (s *Store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// list runs query and scans every row with scan, closing the rows before it
// returns (the in-memory store has one connection to share).
func list[T any](ctx context.Context, q querier, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// one runs query for a single row, mapping no row to ErrNotFound.
func one[T any](ctx context.Context, q querier, scan func(scanner) (T, error), what string, query string, args ...any) (T, error) {
	v, err := scan(q.QueryRowContext(ctx, query, args...))
	if isNoRows(err) {
		return v, fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return v, err
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func isNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

func affected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// NewID is a random 128-bit hex id, the form of job and approval ids.
func NewID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// nullTime is t as unix seconds, or NULL when t is zero.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}

func fromNull(n sql.NullInt64) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return fromUnix(n.Int64)
}

func fromUnix(n int64) time.Time { return time.Unix(n, 0).UTC() }

// nullStr is s, or NULL when s is empty (for UNIQUE keys that are optional).
func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nullInt is n, or NULL when n is zero (spec ids start at 1).
func nullInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// seconds is d rounded up to whole seconds, the hub clock's resolution.
func seconds(d time.Duration) int64 {
	return int64((d + time.Second - 1) / time.Second)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// in is a "col IN (?,?)" clause and its args.
func in[T ~string](col string, vals []T) (string, []any) {
	args := make([]any, len(vals))
	for i, v := range vals {
		args[i] = string(v)
	}
	return col + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(vals)), ",") + ")", args
}
