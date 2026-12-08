package boxd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
)

// Updater finds and installs a newer bmesh for this box.
type Updater interface {
	// Check is the commit this box should run when it is newer than the
	// binary ("" when current), and the line update.txt carries for a box
	// that doesn't update itself.
	Check(ctx context.Context) (target, notice string, err error)
	// Install builds target beside the binary, runs gate on the build and
	// swaps it in; a failure leaves the binary as it was.
	Install(ctx context.Context, target string, gate selfupdate.Gate) error
}

// RepoUpdater follows [update] repo: a bmesh-owned checkout of RepoPath's
// main (selfupdate.MainCheckout), the release or code head Track follows
// there, built over Exe.
type RepoUpdater struct {
	RepoPath, Checkouts, Clones string
	Exe, Own, Track             string // Own: this binary's revision or release
	Code                        []string
}

func (u RepoUpdater) Check(ctx context.Context) (string, string, error) {
	dir, unlock, err := selfupdate.MainCheckout(u.RepoPath, u.Checkouts, u.Clones, "bmesh-update")
	if err != nil {
		return "", "", err
	}
	defer unlock()
	t, err := selfupdate.Follow(dir, "HEAD", u.Track, u.Code)
	if err != nil {
		return "", "", err
	}
	own := u.Own
	if on := selfupdate.Installed(ctx, u.Exe); on != "" {
		own = on // a `bmesh update` already swapped this one in
	}
	own = selfupdate.OwnCommit(dir, own)
	if selfupdate.Stand(dir, own, t.Commit) != selfupdate.Behind {
		return "", "", nil
	}
	notice, err := selfupdate.Notice(dir, own, "HEAD", t, u.Code)
	return t.Commit, notice, err
}

func (u RepoUpdater) Install(ctx context.Context, target string, gate selfupdate.Gate) error {
	dir, unlock, err := selfupdate.MainCheckout(u.RepoPath, u.Checkouts, u.Clones, "bmesh-update")
	if err != nil {
		return err
	}
	defer unlock()
	return selfupdate.Install(ctx, dir, u.Exe, target, gate)
}

// installedRevision is selfupdate.Installed.
func installedRevision(ctx context.Context, exe string) string { return selfupdate.Installed(ctx, exe) }

// updateLoop runs on every box, routines or not. Each check first looks
// for a newer binary swapped in at ExePath (by `bmesh update`) and
// restarts onto it; then asks the Updater: a box that updates itself
// builds, gates and swaps the target under the update lock and restarts,
// any other writes update.txt for its sessions' SessionStart hook.
func (d *Daemon) updateLoop(ctx context.Context) {
	stamp := d.exeStamp
	var tried updateTry
	tk := time.NewTicker(d.cfg.UpdateEvery)
	defer tk.Stop()
	for {
		if d.swappedIn(ctx, &stamp) {
			if d.restart(ctx, "a newer binary was swapped in at "+d.cfg.ExePath) || ctx.Err() != nil {
				return
			}
		}
		if target, ok := d.checkUpdate(ctx, &tried); ok {
			if d.restart(ctx, "updated to "+selfupdate.Short(target)) || ctx.Err() != nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}

// updateTry is the target an install last failed for: how many times in a
// row, and when it may be tried again.
type updateTry struct {
	target string
	fails  int
	next   time.Time
}

// maxUpdateWait caps the wait between tries of one failing target.
const maxUpdateWait = 6 * time.Hour

// fileStamp is what a swap is noticed by: the binary's mtime and size.
type fileStamp struct {
	mod  time.Time
	size int64
}

func stampOf(p string) fileStamp {
	fi, err := os.Stat(p)
	if p == "" || err != nil {
		return fileStamp{}
	}
	return fileStamp{fi.ModTime(), fi.Size()}
}

// swappedIn reports whether the binary at ExePath changed since *stamp and
// now names another revision than this one. A swap in progress (the update
// lock held) is looked at next time.
func (d *Daemon) swappedIn(ctx context.Context, stamp *fileStamp) bool {
	if d.cfg.ExePath == "" || d.cfg.Revision == "" {
		return false
	}
	now := stampOf(d.cfg.ExePath)
	if now == *stamp || now == (fileStamp{}) {
		return false
	}
	unlock, ok, err := selfupdate.TryLockUpdate(d.cfg.StateDir)
	if err != nil || !ok {
		return false
	}
	defer unlock()
	*stamp = now
	rev := d.cfg.InstalledRevision(ctx, d.cfg.ExePath)
	return rev != "" && !selfupdate.Same(rev, d.cfg.Revision)
}

// checkUpdate asks the Updater once; ok is true when it swapped a new
// binary in. A target whose install failed is tried again after
// UpdateEvery, doubling with each failure in a row up to maxUpdateWait, so
// one blip (a network drop mid-build) never strands this box on its binary.
func (d *Daemon) checkUpdate(ctx context.Context, tried *updateTry) (string, bool) {
	u := d.cfg.Updater
	if u == nil {
		return "", false
	}
	target, notice, err := u.Check(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("update: check", "err", err)
		}
		return "", false
	}
	if target == "" || !d.cfg.AutoUpdate {
		if err := selfupdate.WriteNotice(d.cfg.StateDir, notice); err != nil {
			d.log.Warn("update: notice", "err", err)
		}
		return "", false
	}
	if target == tried.target && d.cfg.Now().Before(tried.next) {
		return "", false
	}
	unlock, err := selfupdate.LockUpdate(d.cfg.StateDir)
	if err != nil {
		d.log.Warn("update: lock", "err", err)
		return "", false
	}
	err = u.Install(ctx, target, d.gate(ctx))
	unlock()
	if err != nil {
		if target != tried.target {
			*tried = updateTry{target: target}
		}
		tried.fails++
		wait := min(d.cfg.UpdateEvery<<min(tried.fails-1, 16), maxUpdateWait)
		tried.next = d.cfg.Now().Add(wait)
		d.log.Warn("update: keeping this binary", "target", selfupdate.Short(target), "err", err, "retry_in", wait)
		_ = selfupdate.WriteNotice(d.cfg.StateDir, notice)
		return "", false
	}
	_ = selfupdate.WriteNotice(d.cfg.StateDir, "")
	return target, true
}

// gate runs `<built> serve --check` (CheckArgs): a build that can't read
// this box's config is never swapped in.
func (d *Daemon) gate(ctx context.Context) selfupdate.Gate {
	return func(built string) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, built, d.cfg.CheckArgs...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %v: %w: %s", built, d.cfg.CheckArgs, err, cut(string(out), 300))
		}
		return nil
	}
}
