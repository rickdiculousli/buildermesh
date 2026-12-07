package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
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
		d.rpcT.fire("")
	}
	if d.secureGate(ctx, r, dir) {
		d.levelSecure(ctx, r, dir)
		return
	}
	o := d.cfg.Level(ctx, d.levelReq(r, dir))
	d.logLevel(r, o)
	d.syncIfMoved(ctx, r, dir)
	if o.Moved() {
		d.rpcT.fire("")
	}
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

// secureGate: on a secure or admin box, a repo whose checkout sessions load
// plugins from, or that declares plugins to sync, moves only with the
// human's approval.
func (d *Daemon) secureGate(ctx context.Context, r store.Repo, dir string) bool {
	return auth.IsSecure(d.cfg.BoxRole) && (len(jsonList(r.PluginsJSON)) > 0 || d.cfg.LoadsPlugins(ctx, dir))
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

// levelSecure: an approved, unacted approval whose approval-key signature
// this box checks itself (ApprovalPubKey) moves the checkout to the commit
// the human saw (then syncs plugins); else a move that is due, or a HEAD
// whose plugins were never approved, raises an approval and waits. A move
// made only of commits this box pushed onto its own approved HEAD needs
// none.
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
		var p hub.LevelApproval
		if json.Unmarshal([]byte(a.PayloadJSON), &p) != nil || p.SHA == "" || p.Repo != r.Name {
			d.markLevel(a.ID, "", "")
			continue
		}
		if !auth.VerifyLevelApproval(d.cfg.ApprovalPubKey, d.cfg.BoxName, a.ID, p.Repo, p.SHA, a.Sig) {
			// fail closed: no key pinned here, or the hub's row was never signed by it
			d.log.Warn("level: refused an approval this box's approval key never signed", "repo", r.Name, "approval", a.ID, "sha", selfupdate.Short(p.SHA))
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
		if d.localCommit(r.Name, o.Head, st.Heads[r.Name], o.Target) {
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
		case d.localCommit(r.Name, head, st.Heads[r.Name], head):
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
		var p hub.LevelApproval
		_ = json.Unmarshal([]byte(a.PayloadJSON), &p)
		if a.Kind == "level" && a.Target == r.Name && p.SHA == sha {
			return
		}
	}
	a, err := d.hub.CreateApproval(ctx, store.Approval{Box: d.cfg.BoxName, Kind: "level", Target: r.Name, Summary: summary,
		PayloadJSON: mustJSON(hub.LevelApproval{Repo: r.Name, SHA: sha, FromSHA: from})})
	if err != nil {
		d.log.Warn("level: raise approval", "repo", r.Name, "err", err)
		return
	}
	d.log.Info("level: held for approval", "repo", r.Name, "sha", selfupdate.Short(sha), "approval", a.ID)
}

// localPushesFile is local-pushes.json: per repo, the pushes this box made
// to main (landings and scaffolds), newest last.
const localPushesFile = "local-pushes.json"

// localPush is one push this box made: main moved from Base to SHA.
type localPush struct {
	Base, SHA string
}

// recordLocalPush notes that this box moved repo's main from base to sha.
func (d *Daemon) recordLocalPush(repo, base, sha string) {
	if err := RecordLocalPush(d.cfg.StateDir, repo, base, sha); err != nil {
		d.log.Warn("level: record local push", "err", err)
	}
}

// RecordLocalPush notes in stateDir's local-pushes.json that this box
// moved repo's main from base to sha, under local-pushes.lock, which the
// daemon and a `bmesh land --sync` share. A push with no known base is
// never recorded, so it needs an approval.
func RecordLocalPush(stateDir, repo, base, sha string) error {
	if base == "" || sha == "" {
		return nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	unlock, err := selfupdate.Lock(filepath.Join(stateDir, "local-pushes"))
	if err != nil {
		return err
	}
	defer unlock()
	p := filepath.Join(stateDir, localPushesFile)
	m := map[string][]localPush{}
	if b, err := os.ReadFile(p); err == nil {
		json.Unmarshal(b, &m) // an unreadable file starts afresh
		if m == nil {
			m = map[string][]localPush{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l := append(m[repo], localPush{Base: base, SHA: sha})
	if len(l) > 100 {
		l = l[len(l)-100:]
	}
	m[repo] = l
	return writeFileAtomic(p, []byte(mustJSON(m)+"\n"))
}

// localCommit reports whether this box's own pushes alone took repo's main
// to target from head (the checkout's HEAD) or approved (the HEAD last
// approved here): each step back from target is a push this box made, down
// to one of the two. A commit pushed from elsewhere anywhere in between
// (say a plugin change a local landing was then rebased onto) breaks the
// chain, so the move needs the human's approval.
func (d *Daemon) localCommit(repo, head, approved, target string) bool {
	var m map[string][]localPush
	d.fileMu.Lock()
	_ = d.readJSON(localPushesFile, &m)
	d.fileMu.Unlock()
	pushes := m[repo]
	for sha, steps := target, 0; steps <= len(pushes); steps++ {
		i := slices.IndexFunc(pushes, func(p localPush) bool { return selfupdate.Same(p.SHA, sha) })
		if i < 0 {
			return false
		}
		sha = pushes[i].Base
		if selfupdate.Same(sha, head) || selfupdate.Same(sha, approved) {
			return true
		}
	}
	return false
}
