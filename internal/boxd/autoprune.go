package boxd

import (
	"context"
	"errors"
	"slices"

	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/prune"
	"github.com/rickdiculousli/buildermesh/internal/runner"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// prunePass sweeps done sessions older than PruneAfter.
func (d *Daemon) prunePass(ctx context.Context, _ bool, _ []string) {
	lines, err := d.prune(ctx, false, "")
	for _, l := range lines {
		d.log.Info("prune: " + l)
	}
	if err != nil {
		d.log.Warn("prune: local nodes", "err", err)
	}
}

// prune removes the worktree and branch of each local session that is
// done (past PruneAfter unless now) or gone from the hub, then forgets it
// here and on the hub. Only clean, merged worktrees inside WorktreesRoot of
// registry checkouts go; anything else is kept and named. only, when set,
// is the one session to look at; named so on now (bmesh node forget), a
// stopped or blocked one goes too, and a node of this box's it never
// started (no local record) is forgotten on the hub. A session gone from
// the hub (its database recreated, or the node forgotten) goes only once
// its runner says no turn is running, and never on now unless only names
// it.
func (d *Daemon) prune(ctx context.Context, now bool, only string) ([]string, error) {
	locals, err := d.local.List()
	allowed := d.repoPaths()
	named := func(path string) bool { return now && only == path }
	settled := func(s store.State) bool { return s == store.Done || s == store.Stopped || s == store.Blocked }
	var lines []string
	for _, ln := range locals {
		if ctx.Err() != nil || (!now && d.draining.Load()) || only != "" && ln.Path != only {
			continue
		}
		n, gerr := d.hub.GetNode(ctx, ln.Path)
		gone := errors.Is(gerr, hubclient.ErrNotFound)
		switch {
		case gerr != nil && !gone:
			continue
		case named(ln.Path) && (gone || n.Host == d.cfg.BoxName && n.State != store.Done && settled(n.State)) && d.sessionLive(ctx, ln):
			lines = append(lines, "kept "+ln.Path+": its session is live")
			continue
		case !gone && (n.Host != d.cfg.BoxName || n.State != store.Done && !(named(ln.Path) && settled(n.State)) || n.State != store.Done && d.sessionLive(ctx, ln)):
			continue
		case gone && (now && only != ln.Path || d.sessionLive(ctx, ln)):
			continue
		}
		since := n.StateAt
		if gone {
			since = ln.CreatedAt
		}
		if !now && d.cfg.Now().Sub(since) < d.cfg.PruneAfter {
			continue
		}
		out, err := d.cfg.RemoveWorktree(ctx, ln, locals, d.cfg.WorktreesRoot, allowed)
		if err != nil {
			lines = append(lines, "kept "+ln.Path+": "+err.Error())
			continue
		}
		lines = append(lines, out...)
		if !gone {
			if err := d.hub.DeleteNode(ctx, ln.Path); err != nil && !errors.Is(err, hubclient.ErrNotFound) {
				lines = append(lines, "forget "+ln.Path+" on the hub: "+err.Error())
				continue
			}
		}
		if err := d.local.Remove(ln.Path); err != nil {
			lines = append(lines, "forget "+ln.Path+": "+err.Error())
			continue
		}
		d.forgetSession(ln)
		lines = append(lines, "forgot "+ln.Path)
	}
	if err == nil && only != "" && now && !slices.ContainsFunc(locals, func(l LocalNode) bool { return l.Path == only }) {
		if n, gerr := d.hub.GetNode(ctx, only); gerr == nil && n.Host == d.cfg.BoxName && settled(n.State) {
			if err := d.hub.DeleteNode(ctx, only); err != nil {
				return lines, err
			}
			lines = append(lines, "forgot "+only+" (no session here)")
		}
	}
	return lines, err
}

// sessionLive: the runner may still be running ln's session (it says so,
// or it can't say).
func (d *Daemon) sessionLive(ctx context.Context, ln LocalNode) bool {
	if d.cfg.Runner == nil || ln.RunnerThread == "" {
		return false
	}
	st, err := d.cfg.Runner.Status(ctx, ln.RunnerThread)
	return err != nil || st.Known && st.Running
}

// forgetSession drops what this daemon and its runner keep about a session
// it no longer tracks: its wake mark, waiter lock and state, and the
// runner's per-thread state.
func (d *Daemon) forgetSession(ln LocalNode) {
	d.mu.Lock()
	delete(d.woken, ln.Path)
	delete(d.waiters, ln.Path)
	delete(d.ctxAt, ln.Path)
	delete(d.ctxSig, ln.Path)
	d.mu.Unlock()
	RemoveWaiterLock(d.cfg.StateDir, ln.Path)
	if f, ok := d.cfg.Runner.(runner.Forgetter); ok && ln.RunnerThread != "" {
		f.Forget(ln.RunnerThread)
	}
}

// removeWorktree is prune.RemoveNodeWorktreeIn on the session as this box
// recorded it: refused outside root or the registry's checkouts.
func (d *Daemon) removeWorktree(ctx context.Context, n LocalNode, all []LocalNode, root string, allowedRepos []string) ([]string, error) {
	if root == "" {
		return nil, &prune.Refusal{Text: "refused: no worktrees root to confine removal to"}
	}
	self := d.cfg.BoxName
	mn := func(l LocalNode) prune.Node {
		return prune.Node{Path: l.Path, Role: l.Role, Parent: l.Parent, Repo: l.Repo, RepoPath: l.RepoPath, Branch: l.Branch, Worktree: l.Worktree, Host: self}
	}
	nodes := make([]prune.Node, 0, len(all))
	for _, l := range all {
		nodes = append(nodes, mn(l))
	}
	return prune.RemoveNodeWorktreeIn(ctx, mn(n), nodes, self, root, allowedRepos)
}
