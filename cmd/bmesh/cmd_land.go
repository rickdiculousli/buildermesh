package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/brief"
	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

const landUsage = "usage: bmesh land [--sync] [--cancel] [--spec NNN] [--size XS|S|M|L|XL] [--text \"<done line>\"] [--wait D]"

// landTries is how many times a landing starts again from the fetch when
// main moved under its push.
const landTries = 3

// reviewKind is the kind a landing queues for a change its size reviews.
const reviewKind = "review"

// verifyFullKind is the full-suite verify kind required on L or larger
// landings when the repo defines .bmesh/routines/verify-full.toml on main.
const verifyFullKind = "verify-full"

// cmdLand hands this worktree's landing to its box's daemon (the default:
// the lead's ready_phase queued), withdraws it (--cancel), or lands it
// here and now (--sync).
func (a *app) cmdLand(args []string) error {
	fs := a.flags("land")
	sync := fs.Bool("sync", false, "land here and now: rebase, verify, review, trailers, push")
	cancel := fs.Bool("cancel", false, "withdraw a queued landing")
	specFlag := fs.String("spec", "", "the spec this lands (default the node's)")
	size := fs.String("size", "", "raise the size as built (never below the spec's on main or the branch): XS or S lands on verify alone")
	text := fs.String("text", "", "the done line the operator reads")
	wait := fs.Duration("wait", 30*time.Minute, "with --sync: how long to wait for the lease and the review")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *sync && *cancel {
		return fail(exitUsage, landUsage)
	}
	if *size != "" && sizeRank[*size] == 0 {
		return fail(exitUsage, "--size %q, want XS, S, M, L or XL", *size)
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(context.Background(), *wait+5*time.Minute)
	defer stop()
	if !*sync {
		c, ln, err := a.nodeHub()
		if err != nil {
			return err
		}
		if *cancel {
			if err := c.SetReady(ctx, ln.Path, "cancelled", ""); err != nil {
				return err
			}
			fmt.Fprintf(a.stdout, "land cancelled %s\n", ln.Path)
			return nil
		}
		if st, err := gitOut(ctx, ln.Worktree, "status", "--porcelain"); err != nil || st != "" {
			return fail(exitRefused, "refused: %s has changes not committed; commit them, then run bmesh land again", ln.Worktree)
		}
		if err := c.SetReady(ctx, ln.Path, "queued", *text); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "land queued %s: this box's daemon lands it and tells you how it went\n", ln.Path)
		return nil
	}
	top, err := gitOut(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return fail(exitUsage, "land --sync runs in the worktree it lands")
	}
	c, err := a.boxHub()
	if err != nil {
		return err
	}
	ln, isNode, err := a.localNode()
	if err != nil {
		return err
	}
	row, err := a.repoAt(ctx, top)
	if err != nil {
		return err
	}
	id := 0
	if *specFlag != "" {
		if id, err = strconv.Atoi(*specFlag); err != nil {
			return fail(exitUsage, "--spec %q is not a number", *specFlag)
		}
	} else if isNode {
		if n, err := c.GetNode(ctx, ln.Path); err == nil {
			id = n.SpecID
		}
	}
	if id == 0 {
		return fail(exitUsage, "land needs --spec NNN")
	}
	var before func(context.Context) error
	if isNode {
		before = func(ctx context.Context) error {
			n, err := c.GetNode(ctx, ln.Path)
			if err == nil && n.HoldGate != "" {
				return fmt.Errorf("%w: %s", boxd.ErrHeld, n.HoldText)
			}
			return err
		}
	}
	lease := "land." + row.Name
	if _, err := acquireWaiting(ctx, c, lease, *wait); err != nil {
		return err
	}
	work, stopRenew := renewEvery(ctx, c, lease, landLease)
	defer func() { stopRenew(); c.ReleaseLease(context.WithoutCancel(ctx), lease) }()
	l := &lander{a: a, c: c, out: a.stdout, top: top, repoPath: repoDir(row), repo: row, id: id, size: *size, wait: *wait, beforePush: before}
	res, err := l.land(work)
	if cause := context.Cause(work); err != nil && errors.Is(cause, errLeaseLost) {
		return fail(exitRefused, "refused: %v; land stopped: run bmesh land again", cause)
	}
	if err != nil {
		if errors.Is(err, boxd.ErrHeld) {
			return fail(exitRefused, "refused: %v; nothing is pushed: end your turn, and land again once released", err)
		}
		return err
	}
	res.Text = *text
	// This box's own push: its leveler moves the main checkout on without
	// asking the human, as after the daemon's landing.
	if err := boxd.RecordLocalPush(stateDir(), row.Name, res.Base, res.SHA); err != nil {
		fmt.Fprintf(a.stderr, "bmesh: record the push: %v\n", err)
	}
	c.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed", Text: row.Name + " " + res.SHA,
		PayloadJSON: mustJSON(map[string]string{"repo": row.Name, "sha": res.SHA}), IdempotencyKey: "repo.landed:" + row.Name + ":" + res.SHA})
	if isNode {
		// The box records the landing, as its daemon would.
		c.SetReady(ctx, ln.Path, "landed", *text)
		c.Emit(ctx, ln.Path, hub.EventRequest{State: store.Done, Kind: "done", Text: cmpOr(*text, "landed "+res.SHA[:8]),
			PayloadJSON: mustJSON(map[string]string{"commit": res.SHA})})
	}
	fmt.Fprintf(a.stdout, "landed %s\n", res.SHA[:8])
	return nil
}

// landLease is land.<repo>'s time to live, renewed while held.
const landLease = 10 * time.Minute

// errLeaseLost is the cause of a renewEvery context ended by its lease.
var errLeaseLost = errors.New("lease lost")

// renewEvery renews slot every ttl/3 until the returned stop is called.
// The returned context ends with ctx, or once the lease is lost (the hub
// refuses a renewal, or renewals failed so long it may have lapsed), so
// the work under it stops, as the daemon's lander does.
func renewEvery(ctx context.Context, c *hubclient.Client, slot string, ttl time.Duration) (context.Context, func()) {
	work, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		every := ttl / 3
		t := time.NewTicker(every)
		defer t.Stop()
		renewed := time.Now()
		for {
			select {
			case <-done:
				return
			case <-work.Done():
				return
			case <-t.C:
				_, err := c.RenewLease(work, slot, ttl)
				if err == nil {
					renewed = time.Now()
					continue
				}
				var he *hubclient.Error
				if errors.As(err, &he) && he.Status < 500 || time.Since(renewed)+every >= ttl {
					cancel(fmt.Errorf("%w: %s: %v", errLeaseLost, slot, err))
					return
				}
			}
		}
	}()
	return work, func() { close(done); <-finished; cancel(nil) }
}

// acquireWaiting takes slot, trying again while another holds it, up to wait.
func acquireWaiting(ctx context.Context, c *hubclient.Client, slot string, wait time.Duration) (store.Lease, error) {
	deadline := time.Now().Add(wait)
	for {
		l, err := c.AcquireLease(ctx, slot, landLease)
		if !errors.Is(err, hubclient.ErrLeaseHeld) {
			return l, err
		}
		if time.Now().After(deadline) {
			return l, fail(exitTimeout, "lease %s is still held; nothing is pushed: run bmesh land again", slot)
		}
		select {
		case <-ctx.Done():
			return l, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// landFunc is the daemon's lander: land --sync for a lead of this box, in
// the worktree this box recorded for it, as the box.
func (a *app) landFunc(ctx context.Context, req boxd.LandRequest) (boxd.LandResult, error) {
	c, err := a.boxHub()
	if err != nil {
		return boxd.LandResult{}, err
	}
	n, err := c.GetNode(ctx, req.Node.Path)
	if err != nil {
		return boxd.LandResult{}, err
	}
	if n.SpecID == 0 {
		return boxd.LandResult{}, errors.New("the lead names no spec")
	}
	var log strings.Builder
	l := &lander{a: a, c: c, out: &log, top: req.Node.Worktree, repoPath: req.RepoPath, repo: req.Repo, id: n.SpecID,
		wait: 30 * time.Minute, beforePush: req.BeforePush, branch: req.Node.Branch, quietInline: true}
	res, err := l.land(ctx)
	if err != nil {
		if s := strings.TrimSpace(log.String()); s != "" {
			return res, fmt.Errorf("%w\n%s", err, s)
		}
		return res, err
	}
	res.Text = cmpOr(n.ReadyText, "landed "+res.SHA[:8])
	return res, nil
}

// lander is one landing of a worktree's branch on main.
type lander struct {
	a           *app
	c           *hubclient.Client
	out         io.Writer
	top         string // the worktree
	repoPath    string // the repo's main checkout
	repo        store.Repo
	id          int
	size        string
	branch      string // the branch to land; "" the worktree's
	wait        time.Duration
	beforePush  func(context.Context) error
	quietInline bool // omit passing inline routine output from out (daemon landings)
}

func (l *lander) git(ctx context.Context, args ...string) (string, error) {
	return gitOut(ctx, l.top, args...)
}

// land fetches, rebases onto main, checks the spec reads done, gets every
// result the landed tree needs (running the inline kinds, queueing a
// review the size calls for), rewords HEAD with the Spec and Verified
// trailers, rechecks the lead's hold and pushes; a push main refused
// because it moved starts again from the fetch.
func (l *lander) land(ctx context.Context) (boxd.LandResult, error) {
	if st, err := l.git(ctx, "status", "--porcelain"); err != nil {
		return boxd.LandResult{}, err
	} else if st != "" {
		return boxd.LandResult{}, fail(exitRefused, "refused: %s has changes not committed; nothing is pushed", l.top)
	}
	cur, err := l.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || cur == "main" {
		return boxd.LandResult{}, fail(exitRefused, "refused: land runs on a lead's branch, not %q", cmpOr(cur, "a detached HEAD"))
	}
	if l.branch != "" && cur != l.branch {
		return boxd.LandResult{}, fail(exitRefused, "refused: %s is on %s, not the lead's branch %s", l.top, cur, l.branch)
	}
	l.branch = cur
	for try := 1; ; try++ {
		res, moved, err := l.once(ctx)
		if err != nil || !moved {
			return res, err
		}
		if try == landTries {
			return res, fail(exitTimeout, "main kept moving; nothing is pushed: land again")
		}
		fmt.Fprintln(l.out, "main moved; again from the fetch")
	}
}

func (l *lander) once(ctx context.Context) (res boxd.LandResult, moved bool, err error) {
	origin := gitwork.HasOrigin(ctx, l.top)
	base := "main"
	if origin {
		if _, err := l.git(ctx, "fetch", "--quiet", "origin", "main"); err != nil {
			return res, false, err
		}
		base = "origin/main"
	}
	baseSHA, err := l.git(ctx, "rev-parse", base)
	if err != nil {
		return res, false, err
	}
	fmt.Fprintf(l.out, "fetch %s %s\n", base, baseSHA[:8])
	if _, err := l.git(ctx, "merge-base", "--is-ancestor", baseSHA, "HEAD"); err != nil {
		if _, err := l.git(ctx, "rebase", "--quiet", baseSHA); err != nil {
			l.git(context.WithoutCancel(ctx), "rebase", "--abort")
			return res, false, fail(exitRefused, "refused: the rebase onto %s conflicts; nothing is pushed: rebase onto %s yourself, resolve, commit and land again", baseSHA[:8], base)
		}
		fmt.Fprintf(l.out, "rebase onto %s\n", baseSHA[:8])
	}
	if n, err := l.git(ctx, "rev-list", "--count", baseSHA+"..HEAD"); err != nil {
		return res, false, err
	} else if n == "0" {
		return res, false, fail(exitRefused, "refused: nothing to land: HEAD is on %s", base)
	}
	head, err := l.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return res, false, err
	}
	tree, err := l.git(ctx, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return res, false, err
	}
	s, err := l.spec()
	if err != nil {
		return res, false, err
	}
	if s.Status() != "done" {
		return res, false, fail(exitRefused, "refused: spec %03d reads %s on %s; a spec lands with its code reading done: "+
			"bmesh spec set --id %03d --status done, commit it, then land again", l.id, s.Status(), l.branch, l.id)
	}
	wants, err := l.results(ctx, head, tree, s)
	if err != nil {
		return res, false, err
	}
	entries, err := spec.ComposeVerified(ctx, l.c, l.top, l.repo.Name, "HEAD", wants)
	if err != nil {
		return res, false, err
	}
	for _, w := range wants {
		if !slices.ContainsFunc(entries, func(e spec.Entry) bool { return e.Kind == w.Kind && e.Model == w.Model }) {
			return res, false, fail(exitRefused, "refused: %s has no result for t:%s; run it (bmesh routine run %s), then land again", w.Kind, tree[:8], w.Kind)
		}
	}
	for _, e := range entries {
		if !e.OK {
			return res, false, fail(exitRefused, "refused: %s fails at t:%s; fix it, commit and land again", e.Kind, e.Tree8)
		}
	}
	verified, err := spec.VerifiedLine(entries)
	if err != nil {
		return res, false, fail(exitRefused, "refused: %v", err)
	}
	fmt.Fprintf(l.out, "verified: %s\n", verified)
	rec, err := l.reword(ctx, head, tree, verified)
	if err != nil {
		return res, false, err
	}
	undo := func() { l.git(context.WithoutCancel(ctx), "reset", "--quiet", "--keep", head) }
	if l.beforePush != nil {
		if err := l.beforePush(ctx); err != nil {
			undo()
			return res, false, err
		}
	}
	// Past the point of no return: the push finishes whatever happens to ctx.
	ctx = context.WithoutCancel(ctx)
	if origin {
		if _, err := l.git(ctx, "push", "--quiet", "origin", "HEAD:refs/heads/main"); err != nil {
			undo()
			if now, ferr := l.git(ctx, "ls-remote", "origin", "refs/heads/main"); ferr == nil && !strings.HasPrefix(now, baseSHA) {
				return res, true, nil
			}
			return res, false, fmt.Errorf("push main: %v; nothing is pushed: land again", err)
		}
		fmt.Fprintf(l.out, "push origin main %s\n", rec[:8])
		if err := gitwork.LandOnMain(ctx, l.repoPath, l.branch, gitwork.RepoLock(stateDir(), l.repo.Name)); err != nil {
			fmt.Fprintf(l.out, "bmesh: %v; origin/main has %s\n", err, rec[:8])
		}
	} else if err := gitwork.LandOnMain(ctx, l.repoPath, l.branch, gitwork.RepoLock(stateDir(), l.repo.Name)); err != nil {
		undo()
		return res, false, err
	}
	return boxd.LandResult{SHA: rec, Base: baseSHA}, false, nil
}

func (l *lander) spec() (*spec.Spec, error) {
	specs, err := spec.Scan(l.top, l.a.cfg.Spec.Glob)
	if err != nil {
		return nil, err
	}
	s, ok := spec.Find(specs, l.id)
	if !ok {
		return nil, fail(exitRefused, "refused: no spec %03d in %s; a spec lands with its code: commit it on this branch, then land again", l.id, l.top)
	}
	return s, nil
}

var sizeRank = map[string]int{"XS": 1, "S": 2, "M": 3, "L": 4, "XL": 5}

// maxSize returns the larger of two spec sizes (XS < S < M < L < XL), so a
// branch may grow a spec's size to require review, never shrink it to skip one.
func maxSize(a, b string) string {
	if sizeRank[a] > sizeRank[b] {
		return a
	}
	return cmpOr(b, a)
}

// sizeAt is spec id's size at ref, "" when ref has no such spec, and M
// when ref's ledger doesn't read, so a broken main never lets a branch
// shrink past review.
func sizeAt(repo, glob, ref string, id int) string {
	specs, err := spec.ScanRef(repo, glob, ref)
	if err != nil {
		return "M"
	}
	if s, ok := spec.Find(specs, id); ok {
		return s.Fields["size"]
	}
	return ""
}

// reviewEffort is the model effort for a review of size: high for L or
// larger, else medium (M, or a spec with no size).
func reviewEffort(size string) string {
	if sizeRank[size] >= sizeRank["L"] {
		return "high"
	}
	return "medium"
}

// results gets every result the landed tree needs and returns the kinds
// the verified line carries: each of the repo's routines, loaded from
// main (never the branch, so a branch cannot weaken its own verify or
// review kind file), the inline ones run here now (a deterministic one
// answered from a box's or the operator's record), the review queued and
// waited for when the change's size calls for one.
func (l *lander) results(ctx context.Context, head, tree string, s *spec.Spec) ([]spec.Want, error) {
	base := "main"
	if gitwork.HasOrigin(ctx, l.top) {
		base = "origin/main"
	}
	mainSize := sizeAt(l.top, l.a.cfg.Spec.Glob, base, l.id)
	size := maxSize(maxSize(mainSize, s.Fields["size"]), l.size)
	routines := jsonList(l.repo.RoutinesJSON)
	if sizeRank[size] >= sizeRank["L"] && !slices.Contains(routines, verifyFullKind) {
		if _, err := kind.LoadAt(l.top, base, verifyFullKind); err == nil {
			routines = append(routines, verifyFullKind)
		} else if !errors.Is(err, kind.ErrNotFound) {
			return nil, err
		}
	}
	var wants []spec.Want
	for _, name := range routines {
		if name == reviewKind && (size == "XS" || size == "S") {
			fmt.Fprintf(l.out, "review: none (size %s)\n", size)
			continue
		}
		k, err := kind.LoadAt(l.top, base, name)
		if errors.Is(err, kind.ErrNotFound) {
			return nil, fail(exitRefused, "refused: %s runs routine %s, but %s has no .bmesh/routines/%s.toml; nothing is pushed", l.repo.Name, name, base, name)
		}
		if err != nil {
			return nil, err
		}
		model := ""
		if k.IsModel() {
			model = k.ModelsList()[0]
		}
		wants = append(wants, spec.Want{Kind: name, Model: model})
		if r, ok, err := l.c.FindResult(ctx, name, tree, ""); err != nil {
			return nil, err
		} else if ok && r.Model == model && (!k.IsModel() || r.OK) && store.TrustedRecorder(r.RecordedBy) {
			fmt.Fprintf(l.out, "%s %s t:%s (recorded)\n", name, okWord(r.OK), tree[:8])
			continue
		}
		if k.IsModel() {
			if patch := l.patch(ctx, head); patch != "" {
				if r, ok, err := l.c.FindResultByPatch(ctx, name, l.repo.Name, patch, model); err == nil && ok && r.OK && store.TrustedRecorder(r.RecordedBy) {
					fmt.Fprintf(l.out, "%s ok (carried from t:%.8s: the diff is unchanged)\n", name, r.TreeHash)
					continue
				}
			}
		}
		if k.Mode == "inline" {
			runOut := l.out
			if l.quietInline {
				runOut = io.Discard
			}
			ok, out, err := l.a.runKind(ctx, l.c, l.repo.Name, k, l.top, head, tree, model, nil, runOut)
			if err != nil {
				return nil, err
			}
			if l.quietInline && !ok {
				if tail := lastLines(strings.TrimSpace(out), 30); tail != "" {
					fmt.Fprintln(l.out, tail)
				}
			}
			fmt.Fprintf(l.out, "%s %s t:%s (ran here)\n", name, okWord(ok), tree[:8])
			continue
		}
		effort, text := "", ""
		if name == reviewKind {
			effort = reviewEffort(size)
			if text, err = l.reviewText(ctx, base, head, s); err != nil {
				return nil, err
			}
		}
		if err := l.queueAndWait(ctx, k, model, effort, text, head, tree); err != nil {
			return nil, err
		}
	}
	return wants, nil
}

// reviewText renders the embedded review brief with the branch's merge-base
// and the spec's repo-relative path so the reviewer sees `base: <sha>`,
// `spec: <path>` and checks the change against the spec's promises.
func (l *lander) reviewText(ctx context.Context, base, head string, s *spec.Spec) (string, error) {
	mb, err := l.git(ctx, "merge-base", base, head)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(l.top, s.Path)
	if err != nil {
		return "", err
	}
	return brief.Review(mb, rel)
}

// patch is head's patch-id from its merge-base with main.
func (l *lander) patch(ctx context.Context, head string) string {
	base := "main"
	if gitwork.HasOrigin(ctx, l.top) {
		base = "origin/main"
	}
	mb, err := l.git(ctx, "merge-base", base, head)
	if err != nil {
		return ""
	}
	p, _ := checkout.PatchID(ctx, l.top, mb, head)
	return p
}

// queueAndWait queues kind k on head (after pushing the branch, so a box
// that runs it can fetch it) and waits for its answer.
func (l *lander) queueAndWait(ctx context.Context, k kind.Kind, model, effort, text, head, tree string) error {
	if gitwork.HasOrigin(ctx, l.top) {
		if _, err := l.git(ctx, "push", "--quiet", "--force-with-lease", "origin", head+":refs/heads/"+l.branch); err != nil {
			fmt.Fprintf(l.out, "bmesh: push %s: %v; a box elsewhere can't fetch the commit\n", l.branch, err)
		}
	}
	j, err := l.c.Enqueue(ctx, store.Job{Queue: "routine." + k.Name, Repo: l.repo.Name, CommitSHA: head, TreeHash: tree,
		PayloadJSON: mustJSON(boxd.RoutinePayload{Model: model, Effort: effort, Text: text})})
	if err != nil {
		return err
	}
	fmt.Fprintf(l.out, "%s: queued %s on t:%s\n", k.Name, j.ID, tree[:8])
	j, err = waitJob(ctx, l.c, j.ID, l.wait)
	if err != nil {
		return err
	}
	if j.Status != store.JobOK {
		err := fail(exitRefused, "refused: %s %s at t:%s:\n%s", k.Name, j.Status, tree[:8], jobFailureOutput(k, j))
		if k.Name == reviewKind && j.Status == store.JobFail && j.ResultKey != "" {
			return boxd.ReviewFailure{Err: err}
		}
		return err
	}
	return nil
}

// waitJob waits up to wait for job id to finish.
func waitJob(ctx context.Context, c *hubclient.Client, id string, wait time.Duration) (store.Job, error) {
	deadline := time.Now().Add(wait)
	for {
		j, err := c.GetJob(ctx, id)
		if err != nil {
			return j, err
		}
		switch j.Status {
		case store.JobOK, store.JobFail, store.JobCancelled:
			return j, nil
		}
		if time.Now().After(deadline) {
			return j, fail(exitTimeout, "job %s is still %s", id, j.Status)
		}
		select {
		case <-ctx.Done():
			return j, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// reword amends HEAD (head, at tree) so its message ends with the Spec
// and Verified trailers, and returns the new HEAD; a tree that moved, or
// trailers that don't read back, are put back.
func (l *lander) reword(ctx context.Context, head, tree, verified string) (string, error) {
	msg, err := l.git(ctx, "log", "-1", "--format=%B", head)
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("%03d", l.id)
	trailed, err := gitStdin(ctx, l.top, msg+"\n", "interpret-trailers", "--no-divider", "--if-exists", "replace",
		"--trailer", spec.SpecTrailer+": "+id, "--trailer", spec.VerifiedTrailer+": "+verified)
	if err != nil {
		return "", err
	}
	if _, err := gitStdin(ctx, l.top, trailed, "commit", "--amend", "--quiet", "--no-verify", "--allow-empty", "-F", "-"); err != nil {
		return "", err
	}
	rec, err := l.git(ctx, "rev-parse", "HEAD")
	now, terr := l.git(ctx, "rev-parse", "HEAD^{tree}")
	got, lerr := spec.ReadLanded(ctx, l.top, rec)
	if err != nil || terr != nil || now != tree || lerr != nil || got.Spec != id || got.Verified != verified {
		l.git(context.WithoutCancel(ctx), "reset", "--quiet", "--keep", head)
		return "", fail(exitError, "rewording %s went wrong; it is put back and nothing is pushed: land again", head[:8])
	}
	fmt.Fprintf(l.out, "trailers %s: Spec %s, Verified\n", rec[:8], id)
	return rec, nil
}

// gitStdin is gitOut with stdin fed from in, its output kept whole.
func gitStdin(ctx context.Context, dir, in string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return string(out), nil
}

func okWord(ok bool) string {
	if ok {
		return "ok"
	}
	return "fail"
}

// jobFailureOutput formats a failed routine job's output for a refusal: model
// routines keep findings from the top so Must-fix items are never cut off;
// command routines keep the tail where failures appear.
func jobFailureOutput(k kind.Kind, j store.Job) string {
	out := strings.TrimSpace(j.Output)
	if !k.IsModel() {
		return lastLines(out, 30)
	}
	const maxModelOut = 24 << 10
	if len(out) <= maxModelOut {
		return out
	}
	cut := strings.LastIndexByte(out[:maxModelOut], '\n')
	if cut <= 0 {
		cut = maxModelOut
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
	}
	return out[:cut] + fmt.Sprintf("\n… (truncated; run bmesh routine wait %s for full output)", j.ID)
}

// lastLines is the last n lines of s.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(len(lines)-n, 0):], "\n")
}
