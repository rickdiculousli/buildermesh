package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/level"
	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// levelPass brings each repo it covers level with its origin: clones an
// absent one that should be here, fast-forwards a clean one, and on a
// secure box holds a plugin-bearing one for the human's approval.
func (d *Daemon) levelPass(ctx context.Context, all bool, names []string) {
	for _, r := range d.pick(all, names) {
		if ctx.Err() != nil {
			return
		}
		d.levelRepo(ctx, r)
	}
}

func (d *Daemon) levelRepo(ctx context.Context, r store.Repo) {
	dir := d.repoPath(r)
	if dir == "" {
		return
	}
	if !isCheckout(dir) {
		if !d.wantsClone(r) {
			return
		}
		if err := clone(ctx, r.Remote, dir); err != nil {
			d.log.Warn("level: clone", "repo", r.Name, "err", err)
			return
		}
		d.log.Info("level: cloned", "repo", r.Name, "dir", dir)
	}
	if d.secureGate(ctx, r, dir) {
		d.levelSecure(ctx, r, dir)
		return
	}
	o := d.cfg.Level(ctx, d.levelReq(r, dir))
	d.logLevel(r, o)
	d.syncIfMoved(ctx, r, dir)
}

func (d *Daemon) levelReq(r store.Repo, dir string) level.Request {
	return level.Request{Repo: r.Name, Path: dir, Mode: r.Mode, Pin: r.Pin, StateDir: d.cfg.StateDir, Now: d.cfg.Now}
}

func (d *Daemon) logLevel(r store.Repo, o level.Outcome) {
	if o.Moved() || o.Result == level.Held || o.Result == level.Failed || o.Err != nil {
		d.log.Info("level: "+o.Text(), "repo", r.Name)
	} else {
		d.log.Debug("level: "+o.Text(), "repo", r.Name)
	}
}

// wantsClone: the checkout is absent, there is a remote, and the row or
// this box asks for it.
func (d *Daemon) wantsClone(r store.Repo) bool {
	return r.Remote != "" && (r.AutoClone || d.cfg.AutoCloneBox && r.Mode == "ship")
}

// clone clones remote to dir through a sibling temporary dir, so dir is
// never half a clone.
func clone(ctx context.Context, remote, dir string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, "."+filepath.Base(dir)+".clone-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if _, err := git(ctx, parent, "clone", "--quiet", "--end-of-options", remote, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, dir)
}

// secureGate: on a secure box, a repo whose checkout sessions load
// plugins from, or that declares plugins to sync, moves only with the
// human's approval.
func (d *Daemon) secureGate(ctx context.Context, r store.Repo, dir string) bool {
	return d.cfg.BoxRole == auth.BoxSecure && (len(jsonList(r.PluginsJSON)) > 0 || d.cfg.LoadsPlugins(ctx, dir))
}

// levelState is level-approvals.json: the level approvals this box has
// acted on, and per repo the HEAD last approved (or authored here).
type levelState struct {
	Consumed []string
	Heads    map[string]string
}

const levelStateFile = "level-approvals.json"

func (d *Daemon) readLevelState() levelState {
	var s levelState
	d.fileMu.Lock()
	err := d.readJSON(levelStateFile, &s)
	d.fileMu.Unlock()
	if err != nil {
		d.log.Warn("level: state unreadable", "err", err)
	}
	return s
}

func (d *Daemon) markLevel(consumed, repo, head string) {
	err := updateJSON(d, levelStateFile, func(s *levelState) {
		if consumed != "" && !slices.Contains(s.Consumed, consumed) {
			s.Consumed = append(s.Consumed, consumed)
			if n := len(s.Consumed); n > 500 {
				s.Consumed = s.Consumed[n-500:]
			}
		}
		if head != "" {
			if s.Heads == nil {
				s.Heads = map[string]string{}
			}
			s.Heads[repo] = head
		}
	})
	if err != nil {
		d.log.Warn("level: save state", "err", err)
	}
}

// levelPayload is a level approval's payload.
type levelPayload struct {
	Repo    string `json:"repo"`
	SHA     string `json:"sha"`
	FromSHA string `json:"from_sha"`
}

// levelSecure: an approved, unacted approval moves the checkout to the
// commit the human saw (then syncs plugins); else a move that is due, or a
// HEAD whose plugins were never approved, raises an approval and waits.
// A commit this box authored needs none.
func (d *Daemon) levelSecure(ctx context.Context, r store.Repo, dir string) {
	st := d.readLevelState()
	// From the hub, pending before approved: an approval resolved between
	// the reads is in both, never in neither, so it is never raised twice.
	pending, err := d.hub.ListApprovals(ctx, d.cfg.BoxName, store.ApprovalPending)
	if err != nil {
		d.log.Warn("level: list approvals", "repo", r.Name, "err", err)
		return
	}
	approved, err := d.hub.ListApprovals(ctx, d.cfg.BoxName, store.ApprovalApproved)
	if err != nil {
		d.log.Warn("level: list approvals", "repo", r.Name, "err", err)
		return
	}
	for _, a := range approved {
		if a.Kind != "level" || a.Target != r.Name || slices.Contains(st.Consumed, a.ID) {
			continue
		}
		var p levelPayload
		if json.Unmarshal([]byte(a.PayloadJSON), &p) != nil || p.SHA == "" {
			d.markLevel(a.ID, "", "")
			continue
		}
		req := d.levelReq(r, dir)
		req.Expect = p.SHA
		o := d.cfg.Level(ctx, req)
		d.logLevel(r, o)
		switch {
		case o.Moved() || o.Result == level.UpToDate && selfupdate.Same(o.Head, p.SHA):
			d.markLevel(a.ID, r.Name, p.SHA)
			d.syncPlugins(ctx, r, dir)
			return
		case o.Result == level.TargetMoved || o.Result == level.UpToDate:
			d.markLevel(a.ID, "", "") // stale: origin moved on; a fresh approval follows
		default:
			return // refused or failed: kept for the next pass
		}
	}
	req := d.levelReq(r, dir)
	req.Hold = true
	o := d.cfg.Level(ctx, req)
	d.logLevel(r, o)
	switch o.Result {
	case level.Held:
		if d.localCommit(r.Name, o.Target) {
			o = d.cfg.Level(ctx, d.levelReq(r, dir))
			d.logLevel(r, o)
			if o.Moved() {
				d.markLevel("", r.Name, o.Target)
				d.syncPlugins(ctx, r, dir)
			}
			return
		}
		d.raiseLevel(ctx, r, pending, o.Target, o.Head, fmt.Sprintf("fast-forward %s on %s to %s (+%d)", r.Name, d.cfg.BoxName, selfupdate.Short(o.Target), o.N))
	case level.UpToDate:
		if len(jsonList(r.PluginsJSON)) == 0 {
			return
		}
		switch head := o.Head; {
		case selfupdate.Same(st.Heads[r.Name], head):
			d.syncIfMoved(ctx, r, dir) // approved before
		case d.localCommit(r.Name, head):
			d.markLevel("", r.Name, head)
			d.syncPlugins(ctx, r, dir)
		default:
			d.raiseLevel(ctx, r, pending, head, "", fmt.Sprintf("install %s's plugins on %s at %s", r.Name, d.cfg.BoxName, selfupdate.Short(head)))
		}
	}
}

// raiseLevel files a pending level approval for r at sha, unless one is
// already pending for it.
func (d *Daemon) raiseLevel(ctx context.Context, r store.Repo, pending []store.Approval, sha, from, summary string) {
	for _, a := range pending {
		var p levelPayload
		_ = json.Unmarshal([]byte(a.PayloadJSON), &p)
		if a.Kind == "level" && a.Target == r.Name && p.SHA == sha {
			return
		}
	}
	a, err := d.hub.CreateApproval(ctx, store.Approval{Box: d.cfg.BoxName, Kind: "level", Target: r.Name, Summary: summary,
		PayloadJSON: mustJSON(levelPayload{Repo: r.Name, SHA: sha, FromSHA: from})})
	if err != nil {
		d.log.Warn("level: raise approval", "repo", r.Name, "err", err)
		return
	}
	d.log.Info("level: held for approval", "repo", r.Name, "sha", selfupdate.Short(sha), "approval", a.ID)
}

// localCommits is local-commits.json: per repo, the commits this box
// pushed (landings and scaffolds), newest last.
const localCommitsFile = "local-commits.json"

func (d *Daemon) recordLocalCommit(repo, sha string) {
	if sha == "" {
		return
	}
	err := updateJSON(d, localCommitsFile, func(m *map[string][]string) {
		if *m == nil {
			*m = map[string][]string{}
		}
		l := append((*m)[repo], sha)
		if len(l) > 100 {
			l = l[len(l)-100:]
		}
		(*m)[repo] = l
	})
	if err != nil {
		d.log.Warn("level: record local commit", "err", err)
	}
}

// localCommit reports whether this box pushed sha to repo.
func (d *Daemon) localCommit(repo, sha string) bool {
	var m map[string][]string
	d.fileMu.Lock()
	_ = d.readJSON(localCommitsFile, &m)
	d.fileMu.Unlock()
	return slices.ContainsFunc(m[repo], func(s string) bool { return selfupdate.Same(s, sha) })
}
