package store

import (
	"context"
	"fmt"
	"time"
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

// UpsertRepo writes p, creating it if absent. The spec id counter only moves
// forward: an update keeps the larger of the stored and given NextSpecID.
func (s *Store) UpsertRepo(ctx context.Context, p Repo) error {
	if p.Name == "" || p.Path == "" || p.Mode == "" {
		return fmt.Errorf("upsert repo %q: name, path and mode are required: %w", p.Name, ErrInvalid)
	}
	_, err := s.w.ExecContext(ctx, `INSERT INTO repos(`+repoCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET path=excluded.path, mode=excluded.mode, remote=excluded.remote, host=excluded.host,
			ux_host=excluded.ux_host, pin=excluded.pin, auto_clone=excluded.auto_clone, verify_json=excluded.verify_json,
			surfaces_json=excluded.surfaces_json, routines_json=excluded.routines_json, code_json=excluded.code_json,
			plugins_json=excluded.plugins_json, setup_cmd=excluded.setup_cmd, setup_inputs_json=excluded.setup_inputs_json,
			setup_timeout=excluded.setup_timeout, next_spec_id=max(repos.next_spec_id, excluded.next_spec_id),
			updated_at=excluded.updated_at`,
		p.Name, p.Path, p.Mode, p.Remote, p.Host, p.UXHost, p.Pin, boolInt(p.AutoClone),
		or(p.VerifyJSON, "[]"), or(p.SurfacesJSON, "[]"), or(p.RoutinesJSON, `["verify","review"]`), or(p.CodeJSON, "[]"),
		or(p.PluginsJSON, "[]"), p.SetupCmd, or(p.SetupInputsJSON, "[]"), or(p.SetupTimeout, "10m"),
		max(1, p.NextSpecID), s.now().Unix())
	return err
}

func (s *Store) GetRepo(ctx context.Context, name string) (Repo, error) {
	return one(ctx, s.r, scanRepo, "repo "+name, `SELECT `+repoCols+` FROM repos WHERE name = ?`, name)
}

func (s *Store) ListRepos(ctx context.Context) ([]Repo, error) {
	return list(ctx, s.r, scanRepo, `SELECT `+repoCols+` FROM repos ORDER BY name`)
}

func (s *Store) DeleteRepo(ctx context.Context, name string) error {
	n, err := affected(s.w.ExecContext(ctx, `DELETE FROM repos WHERE name = ?`, name))
	if err == nil && n == 0 {
		err = fmt.Errorf("repo %s: %w", name, ErrNotFound)
	}
	return err
}

// ClaimSpecID reserves count consecutive spec ids for repo, none below floor
// (the highest id already in git plus one), and returns the first.
func (s *Store) ClaimSpecID(ctx context.Context, repo string, count, floor int) (int, error) {
	if count < 1 {
		return 0, fmt.Errorf("claim spec id: count %d: %w", count, ErrInvalid)
	}
	var next int
	err := s.w.QueryRowContext(ctx, `UPDATE repos SET next_spec_id = max(next_spec_id, ?) + ?, updated_at = ?
		WHERE name = ? RETURNING next_spec_id`, floor, count, s.now().Unix(), repo).Scan(&next)
	if err != nil {
		if isNoRows(err) {
			return 0, fmt.Errorf("repo %s: %w", repo, ErrNotFound)
		}
		return 0, err
	}
	return next - count, nil
}
