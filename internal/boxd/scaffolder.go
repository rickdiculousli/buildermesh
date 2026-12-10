package boxd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	buildermesh "github.com/rickdiculousli/buildermesh"
	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/level"
	"github.com/rickdiculousli/buildermesh/internal/scaffold"
	wsetup "github.com/rickdiculousli/buildermesh/internal/setup"
	"github.com/rickdiculousli/buildermesh/internal/shell"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// scaffoldFile is boxd-scaffold.json: per repo, what this box last
// scaffolded it for.
const scaffoldFile = "boxd-scaffold.json"

// ScaffoldRecord is one repo's last scaffold: the key (its row's scaffold
// fields and this binary's version), the commit it pushed, and what status
// shows: a rules block kept as hand-customized, or why it failed.
type ScaffoldRecord struct {
	Key        string `json:"key"`
	Commit     string `json:"commit,omitempty"`
	Customized bool   `json:"customized,omitempty"`
	Failed     string `json:"failed,omitempty"`
}

// ScaffoldRecords is what this box last scaffolded each repo for.
func (d *Daemon) ScaffoldRecords() map[string]ScaffoldRecord {
	d.fileMu.Lock()
	defer d.fileMu.Unlock()
	return ReadScaffoldRecords(d.cfg.StateDir)
}

// ReadScaffoldRecords is what the daemon whose state dir is stateDir last
// scaffolded each repo for (written whole, so read without its lock).
func ReadScaffoldRecords(stateDir string) map[string]ScaffoldRecord {
	var m map[string]ScaffoldRecord
	if b, err := os.ReadFile(filepath.Join(stateDir, scaffoldFile)); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func (d *Daemon) recordScaffold(repo string, rec ScaffoldRecord) {
	err := updateJSON(d, scaffoldFile, func(m *map[string]ScaffoldRecord) {
		if *m == nil {
			*m = map[string]ScaffoldRecord{}
		}
		(*m)[repo] = rec
	})
	if err != nil {
		d.log.Warn("scaffold: record", "repo", repo, "err", err)
	}
}

// configRepo is r as scaffold reads a registry row.
func configRepo(r store.Repo) config.Repo {
	return config.Repo{Name: r.Name, Path: r.Path, Mode: r.Mode, Remote: r.Remote, Host: r.Host, UXHost: r.UXHost,
		Verify: jsonList(r.VerifyJSON), Surfaces: jsonList(r.SurfacesJSON), Pin: r.Pin, Routines: jsonList(r.RoutinesJSON),
		Code: jsonList(r.CodeJSON), Setup: r.SetupCmd, SetupInputs: jsonList(r.SetupInputsJSON), SetupTimeout: r.SetupTimeout}
}

// scaffoldKey changes when anything scaffold writes from could: the row's
// fields or this binary.
func (d *Daemon) scaffoldKey(r store.Repo) string {
	c := configRepo(r.Defaults())
	c.Path, c.Remote, c.UXHost, c.Pin = "", "", "", ""
	sum := sha256.Sum256([]byte(mustJSON(c) + "\x00" + d.cfg.VersionLabel))
	return hex.EncodeToString(sum[:12])
}

// scaffoldPass scaffolds each ship repo this box hosts whose row or bmesh
// version changed since it last did.
func (d *Daemon) scaffoldPass(ctx context.Context, all bool, names []string) {
	recs := d.ScaffoldRecords()
	for _, r := range d.pick(all, names) {
		if d.stopping(ctx) {
			return
		}
		if r.Host != d.cfg.BoxName || r.Mode != "ship" || !isCheckout(d.repoPath(r)) {
			continue
		}
		key := d.scaffoldKey(r)
		if recs[r.Name].Key == key {
			continue
		}
		rec, err := d.scaffoldRepo(ctx, r)
		if err != nil {
			d.log.Warn("scaffold: "+err.Error(), "repo", r.Name)
			if rec.Failed == "" {
				continue // transient (a lease, a push race): the next pass tries again
			}
		}
		rec.Key = key
		d.recordScaffold(r.Name, rec)
	}
}

// scaffoldRepo applies scaffold to a detached worktree off origin/main
// and, when that changes anything, commits it, runs verify when routines
// or config changed, and pushes it to main under the land.<repo> lease,
// then tells the mesh it landed. A returned error with rec.Failed set is
// final for this key; without, it is retried.
func (d *Daemon) scaffoldRepo(ctx context.Context, r store.Repo) (rec ScaffoldRecord, err error) {
	dir := d.repoPath(r)
	wt := filepath.Join(d.cfg.StateDir, "scaffold", r.Name+"-"+randHex(4))
	unlock, err := level.Lock(d.cfg.StateDir, r.Name)
	if err != nil {
		return rec, err
	}
	err = checkout.Fetch(dir)
	if err == nil {
		_, err = git(ctx, dir, "worktree", "add", "--detach", "--quiet", wt, "origin/main")
	}
	unlock()
	if err != nil {
		return rec, err
	}
	defer func() {
		if _, err := git(context.WithoutCancel(ctx), dir, "worktree", "remove", "--force", wt); err != nil {
			os.RemoveAll(wt)
			git(context.WithoutCancel(ctx), dir, "worktree", "prune")
		}
	}()
	targets, _, err := scaffold.Targets(wt, configRepo(r), buildermesh.AgentsSnippet)
	if err != nil {
		rec.Failed = err.Error()
		return rec, err
	}
	var changed []scaffold.Target
	for _, t := range targets {
		rec.Customized = rec.Customized || t.Note == scaffold.RulesNote
		if t.Changed() {
			changed = append(changed, t)
		}
	}
	if len(changed) == 0 {
		return rec, nil
	}
	written, err := scaffold.Write(wt, changed)
	if err != nil {
		rec.Failed = err.Error()
		return rec, err
	}
	msg := "bmesh: scaffold " + r.Name
	if _, err := git(ctx, wt, append([]string{"add", "--"}, written...)...); err != nil {
		return rec, err
	}
	if _, err := git(ctx, wt, "-c", "user.name=bmesh", "-c", "user.email=bmesh@"+d.cfg.BoxName, "commit", "--quiet", "-m", msg); err != nil {
		return rec, err
	}
	if slices.ContainsFunc(written, func(p string) bool { return strings.HasPrefix(p, ".bmesh/") }) {
		// The fresh worktree has no installs: run the repo's setup first, as a routine does.
		rc, err := kind.LoadRepoConfig(wt)
		if err == nil {
			var output string
			if _, output, err = wsetup.Ensure(ctx, wt, rc.Setup, wsetup.Options{}); err != nil {
				err = fmt.Errorf("%w: %s", err, tail(output, 500))
			}
		}
		if err != nil {
			rec.Failed = "setup: " + err.Error()
			return rec, errors.New(rec.Failed)
		}
		if err := d.runVerify(ctx, wt, jsonList(r.VerifyJSON)); err != nil {
			rec.Failed = "verify: " + err.Error()
			return rec, errors.New(rec.Failed)
		}
	}
	ctx, release, err := d.holdLease(ctx, "land."+r.Name)
	if err != nil {
		return rec, err
	}
	defer release()
	if _, err := git(ctx, wt, "push", "--quiet", "origin", "HEAD:refs/heads/main"); err != nil {
		return rec, err
	}
	ctx = context.WithoutCancel(ctx) // pushed: recorded whatever the lease does now
	rec.Commit, _ = git(ctx, wt, "rev-parse", "HEAD")
	base, _ := git(ctx, wt, "rev-parse", "HEAD^") // the worktree's one commit sits on origin/main as fetched
	d.recordLocalPush(r.Name, base, rec.Commit)
	d.log.Info("scaffold: pushed "+msg, "commit", rec.Commit, "files", strings.Join(written, " "))
	d.announceLanded(ctx, r.Name, rec.Commit)
	return rec, nil
}

// runVerify runs each verify command in dir in turn, stopping at the first
// that fails.
func (d *Daemon) runVerify(ctx context.Context, dir string, cmds []string) error {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.VerifyTimeout)
	defer cancel()
	for _, c := range cmds {
		cmd := shell.Command(ctx, c)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w: %s", c, err, tail(string(out), 500))
		}
	}
	return nil
}

// announceLanded tells the mesh repo's main moved to sha, from this box
// itself, so every box levels it within seconds.
// It is keyed by repo and sha, so a retry through a blip appends it once.
func (d *Daemon) announceLanded(ctx context.Context, repo, sha string) {
	d.retry(ctx, "announce landed "+repo+" "+sha, func(ctx context.Context) error {
		_, err := d.hub.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed", Text: repo + " " + sha,
			PayloadJSON: mustJSON(map[string]string{"repo": repo, "sha": sha}), IdempotencyKey: "repo.landed:" + repo + ":" + sha})
		return err
	})
}
