package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
)

// Repo is one registry row. Empty JSON fields take the schema's defaults.
type Repo struct {
	Name            string
	Path            string
	Mode            string // ship | companion | publish | fork | dormant
	Remote          string
	Host            string
	UXHost          string
	Pin             string
	AutoClone       bool
	VerifyJSON      string
	SurfacesJSON    string
	RoutinesJSON    string
	CodeJSON        string
	PluginsJSON     string
	SetupCmd        string
	SetupInputsJSON string
	SetupTimeout    string
	NextSpecID      int
	UpdatedAt       time.Time
}

const repoCols = `name, path, mode, remote, host, ux_host, pin, auto_clone, verify_json, surfaces_json,
	routines_json, code_json, plugins_json, setup_cmd, setup_inputs_json, setup_timeout, next_spec_id, updated_at`

func scanRepo(r scanner) (Repo, error) {
	var p Repo
	var auto int
	var upd int64
	err := r.Scan(&p.Name, &p.Path, &p.Mode, &p.Remote, &p.Host, &p.UXHost, &p.Pin, &auto, &p.VerifyJSON, &p.SurfacesJSON,
		&p.RoutinesJSON, &p.CodeJSON, &p.PluginsJSON, &p.SetupCmd, &p.SetupInputsJSON, &p.SetupTimeout, &p.NextSpecID, &upd)
	p.AutoClone, p.UpdatedAt = auto != 0, fromUnix(upd)
	return p, err
}

// UpsertRepo writes p, creating it if absent, and appends evs in the same
// transaction. The spec id counter only moves forward: an update keeps the
// larger of the stored and given NextSpecID. Name must be
// auth.ValidRepoName.
func (s *Store) UpsertRepo(ctx context.Context, p Repo, evs ...Event) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := s.upsertRepo(ctx, tx, p); err != nil {
			return err
		}
		return insertEvents(ctx, tx, s.now(), evs)
	})
}

// Defaults is p with its empty JSON and setup fields as the store fills them.
func (p Repo) Defaults() Repo {
	p.VerifyJSON, p.SurfacesJSON, p.RoutinesJSON = or(p.VerifyJSON, "[]"), or(p.SurfacesJSON, "[]"), or(p.RoutinesJSON, `["verify","review"]`)
	p.CodeJSON, p.PluginsJSON, p.SetupInputsJSON = or(p.CodeJSON, "[]"), or(p.PluginsJSON, "[]"), or(p.SetupInputsJSON, "[]")
	p.SetupTimeout = or(p.SetupTimeout, "10m")
	return p
}

// Dir is p's checkout on a box whose home is home: ~ and a relative path
// resolve against home, with / or \ after the ~; "" for no path.
func (p Repo) Dir(home string) string {
	d := p.Path
	switch {
	case d == "":
		return ""
	case d == "~":
		d = home
	case strings.HasPrefix(d, "~/"), strings.HasPrefix(d, `~\`):
		d = filepath.Join(home, d[2:])
	case !filepath.IsAbs(d):
		d = filepath.Join(home, d)
	}
	return filepath.Clean(d)
}

func (s *Store) upsertRepo(ctx context.Context, q querier, p Repo) error {
	if p.Name == "" || p.Path == "" || p.Mode == "" {
		return fmt.Errorf("upsert repo %q: name, path and mode are required: %w", p.Name, ErrInvalid)
	}
	if !auth.ValidRepoName(p.Name) {
		return fmt.Errorf("upsert repo %q: not a valid repo name: %w", p.Name, ErrInvalid)
	}
	p = p.Defaults()
	_, err := q.ExecContext(ctx, `INSERT INTO repos(`+repoCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET path=excluded.path, mode=excluded.mode, remote=excluded.remote, host=excluded.host,
			ux_host=excluded.ux_host, pin=excluded.pin, auto_clone=excluded.auto_clone, verify_json=excluded.verify_json,
			surfaces_json=excluded.surfaces_json, routines_json=excluded.routines_json, code_json=excluded.code_json,
			plugins_json=excluded.plugins_json, setup_cmd=excluded.setup_cmd, setup_inputs_json=excluded.setup_inputs_json,
			setup_timeout=excluded.setup_timeout, next_spec_id=max(repos.next_spec_id, excluded.next_spec_id),
			updated_at=excluded.updated_at`,
		p.Name, p.Path, p.Mode, p.Remote, p.Host, p.UXHost, p.Pin, boolInt(p.AutoClone),
		p.VerifyJSON, p.SurfacesJSON, p.RoutinesJSON, p.CodeJSON, p.PluginsJSON, p.SetupCmd, p.SetupInputsJSON, p.SetupTimeout,
		max(1, p.NextSpecID), s.now().Unix())
	return err
}

func (s *Store) GetRepo(ctx context.Context, name string) (Repo, error) {
	return one(ctx, s.r, scanRepo, "repo "+name, `SELECT `+repoCols+` FROM repos WHERE name = ?`, name)
}

func (s *Store) ListRepos(ctx context.Context) ([]Repo, error) {
	return list(ctx, s.r, scanRepo, `SELECT `+repoCols+` FROM repos ORDER BY name`)
}

// DeleteRepo removes repo name and appends evs in the same transaction.
func (s *Store) DeleteRepo(ctx context.Context, name string, evs ...Event) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := deleteRepo(ctx, tx, name); err != nil {
			return err
		}
		return insertEvents(ctx, tx, s.now(), evs)
	})
}

func deleteRepo(ctx context.Context, q querier, name string) error {
	n, err := affected(q.ExecContext(ctx, `DELETE FROM repos WHERE name = ?`, name))
	if err == nil && n == 0 {
		err = fmt.Errorf("repo %s: %w", name, ErrNotFound)
	}
	return err
}

// ClaimSpecID reserves count consecutive spec ids for repo, none below floor
// (the highest id already in git plus one), and returns the first. A
// positive maxJump refuses a floor more than maxJump past the repo's next
// id, so a caller can't burn the id space.
func (s *Store) ClaimSpecID(ctx context.Context, repo string, count, floor, maxJump int) (int, error) {
	if count < 1 {
		return 0, fmt.Errorf("claim spec id: count %d: %w", count, ErrInvalid)
	}
	var next int
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT next_spec_id FROM repos WHERE name = ?`, repo).Scan(&next); err != nil {
			if isNoRows(err) {
				return fmt.Errorf("repo %s: %w", repo, ErrNotFound)
			}
			return err
		}
		if maxJump > 0 && floor > next+maxJump {
			return fmt.Errorf("claim spec id: floor %d is more than %d past repo %s's next id %d: %w", floor, maxJump, repo, next, ErrInvalid)
		}
		next = max(next, floor) + count
		_, err := tx.ExecContext(ctx, `UPDATE repos SET next_spec_id = ?, updated_at = ? WHERE name = ?`, next, s.now().Unix(), repo)
		return err
	})
	if err != nil {
		return 0, err
	}
	return next - count, nil
}
