package boxd

import (
	"context"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// pluginsAtStart runs once on every box, routines or not: the embedded
// bmesh plugin written and wired into each harness (a restart onto a new
// binary runs it again), then, off secure boxes, every cloned repo's
// declared plugins synced at its HEAD.
func (d *Daemon) pluginsAtStart(ctx context.Context) {
	if !d.busy.TryRLock() {
		return
	}
	defer d.busy.RUnlock()
	lines, err := d.cfg.EnsurePlugin(ctx)
	for _, l := range lines {
		d.log.Info("plugins: " + l)
	}
	if err != nil {
		d.log.Warn("plugins: embedded plugin", "err", err)
	}
	if d.cfg.BoxRole == auth.BoxSecure {
		return // the leveler syncs each repo once its HEAD is approved
	}
	for _, r := range d.cache.Repos() {
		if dir := d.repoPath(r); isCheckout(dir) {
			d.syncIfMoved(ctx, r, dir)
		}
	}
}

// ensureEmbedded is plugin.EnsureEmbedded on this daemon's state dir.
func (d *Daemon) ensureEmbedded(ctx context.Context) ([]string, error) {
	return plugin.EnsureEmbedded(ctx, plugin.Dir(d.cfg.StateDir), d.cfg.VersionLabel)
}

// syncIfMoved syncs r's declared plugins when its HEAD is not the one
// they were last synced at by this daemon: after a clone, a fast-forward
// or a local commit.
func (d *Daemon) syncIfMoved(ctx context.Context, r store.Repo, dir string) {
	if len(jsonList(r.PluginsJSON)) == 0 {
		return
	}
	head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return
	}
	d.mu.Lock()
	same := d.synced[r.Name] == head
	d.mu.Unlock()
	if !same {
		d.syncPlugins(ctx, r, dir)
	}
}

// syncPlugins makes every harness here load r's declared plugins at the
// checkout's HEAD (plugin.SyncRepoPlugins, recorded per <repo>@<sha> in
// <state dir>/plugin-sync.json).
func (d *Daemon) syncPlugins(ctx context.Context, r store.Repo, dir string) {
	names := jsonList(r.PluginsJSON)
	if len(names) == 0 {
		return
	}
	head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		d.log.Warn("plugins: read HEAD", "repo", r.Name, "err", err)
		return
	}
	lines, err := d.cfg.SyncRepoPlugins(ctx, plugin.SyncOptions{Repo: r.Name, RepoDir: dir, CommitSHA: head, StateDir: d.cfg.StateDir, Plugins: names})
	for _, l := range lines {
		d.log.Info("plugins: "+l, "repo", r.Name)
	}
	if err != nil {
		d.log.Warn("plugins: sync", "repo", r.Name, "err", err)
		return
	}
	d.mu.Lock()
	d.synced[r.Name] = head
	d.mu.Unlock()
}
