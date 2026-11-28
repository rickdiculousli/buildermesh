package boxd

import (
	"context"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/runner/t3mcp"
)

// RepoStatus is one registry repo as this box's disk holds it: the
// heartbeat's repos_json, keyed by repo name.
type RepoStatus struct {
	Cloned bool   `json:"cloned"`
	Head   string `json:"head,omitempty"`
	Branch string `json:"branch,omitempty"` // "" when detached
	Dirty  bool   `json:"dirty,omitempty"`
}

// diskStatus reads r's checkout from disk; an absent one is not cloned,
// whatever the registry says.
func (d *Daemon) diskStatus(ctx context.Context, dir string) RepoStatus {
	if !isCheckout(dir) {
		return RepoStatus{}
	}
	s := RepoStatus{Cloned: true}
	s.Head, _ = git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	s.Branch, _ = git(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if out, err := git(ctx, dir, "--no-optional-locks", "status", "--porcelain"); err == nil {
		s.Dirty = out != ""
	}
	return s
}

// presencePass sends the heartbeat: version, OS, the T3 sign-in's expiry,
// every registry repo's disk state, the box's CPU, memory and disk, and
// its notes.md (cut to hosts.NotesMax), so `bmesh box notes` on any box
// reads it.
func (d *Daemon) presencePass(ctx context.Context, _ bool, _ []string) {
	repos := map[string]RepoStatus{}
	for _, r := range d.cache.Repos() {
		repos[r.Name] = d.diskStatus(ctx, d.repoPath(r))
	}
	hb := hub.HeartbeatRequest{Version: d.cfg.VersionLabel, OS: d.cfg.OS, T3ExpiresAt: d.t3Expiry(), ReposJSON: mustJSON(repos)}
	if d.cfg.ConfigDir != "" {
		if notes, _, err := hosts.ReadNotes(d.cfg.ConfigDir); err == nil {
			hb.Notes = &notes
		} else {
			d.log.Warn("presence: notes", "err", err)
		}
	}
	if s, err := d.cfg.Sampler.Sample(ctx); err == nil {
		hb.Metrics = &s
	} else {
		d.log.Warn("presence: sample", "err", err)
	}
	if err := d.hub.Heartbeat(ctx, d.cfg.BoxName, hb); err != nil && ctx.Err() == nil {
		d.log.Warn("presence: heartbeat", "err", err)
	}
}

// t3Expiry is when this box's T3 sign-in expires; zero when unknown.
func (d *Daemon) t3Expiry() time.Time {
	if d.cfg.T3TokenPath == "" {
		return time.Time{}
	}
	t, err := t3mcp.ReadToken(d.cfg.T3TokenPath)
	if err != nil {
		return time.Time{}
	}
	return t.ExpiresAt
}
