package boxd

import (
	"context"
	"errors"
	"fmt"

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

// ensureEmbedded writes the plugin this binary carries to <state
// dir>/plugin (an atomic swap) and points every harness on the box at it:
// Claude Code, Codex and Antigravity, whichever are present. Each install
// is a no-op once the harness reads the dir at its version.
func (d *Daemon) ensureEmbedded(ctx context.Context) ([]string, error) {
	dir := plugin.Dir(d.cfg.StateDir)
	wrote, err := plugin.Ensure(dir, d.cfg.VersionLabel)
	if err != nil {
		return nil, err
	}
	var lines []string
	if wrote {
		lines = append(lines, fmt.Sprintf("wrote %s (%s)", dir, d.cfg.VersionLabel))
	}
	var errs []error
	add := func(what string, l []string, err error) {
		lines = append(lines, l...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	if plugin.ClaudeCommand() != nil {
		l, err := plugin.Install(ctx, dir)
		add("claude", l, err)
	}
	if plugin.CodexCommand() != nil {
		l, err := plugin.InstallCodex(ctx, dir)
		add("codex", l, err)
	}
	if plugin.AntigravityAvailable() {
		l, err := plugin.InstallAntigravity(dir)
		add("antigravity", l, err)
	}
	return lines, errors.Join(errs...)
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
