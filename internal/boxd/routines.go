package boxd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/instance"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/level"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// RoutinePayload is a routine.<kind> job's payload.
type RoutinePayload struct {
	Args   []string `json:",omitempty"`
	Model  string   `json:",omitempty"` // a model kind's model; default its first
	Effort string   `json:",omitempty"` // a model kind's effort (e.g. medium, high)
	Text   string   `json:",omitempty"` // job text handed to the instance (e.g. review brief with base: and spec:)
}

// ArgsHash is the args part of a result's key: "" for no args.
func ArgsHash(args []string) string {
	if len(args) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(args, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// routineKinds is every kind the live registry's repos run.
func (d *Daemon) routineKinds() []string {
	var out []string
	for _, r := range d.cache.Repos() {
		for _, k := range jsonList(r.Defaults().RoutinesJSON) {
			if kind.NameRE.MatchString(k) && !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	slices.Sort(out)
	return out
}

// routinePass drains the queue of each kind it covers, kinds in parallel.
func (d *Daemon) routinePass(ctx context.Context, all bool, names []string) {
	kinds := names
	if all {
		kinds = d.routineKinds()
	}
	for _, k := range kinds {
		if !kind.NameRE.MatchString(k) {
			continue
		}
		d.kick(ctx, &d.routineW, k, func(ctx context.Context) {
			for ctx.Err() == nil {
				j, ok, err := d.hub.Claim(ctx, "routine."+k, 0)
				if err != nil || !ok {
					return
				}
				d.runJob(ctx, j, func(ctx context.Context, j store.Job) (store.JobStatus, string, string) {
					return d.execRoutine(ctx, k, j)
				})
			}
		})
	}
}

// execRoutine runs one routine job: the repo fetched now (never on idle),
// the kind as committed on origin/main (never the job's commit, which is
// what is under test and may rewrite its own command), a recorded result
// reused for a deterministic kind, else a fresh detached worktree at the
// commit, the kind's command (or model) under its timeout with none of
// this daemon's BMESH_* variables, and the result recorded under this
// box's name. A job this box can't run but another may (no
// checkout here, the kind's OS another) goes back to its queue.
func (d *Daemon) execRoutine(ctx context.Context, k string, j store.Job) (store.JobStatus, string, string) {
	fail := func(format string, a ...any) (store.JobStatus, string, string) {
		return store.JobFail, fmt.Sprintf(format, a...), ""
	}
	pass := func(format string, a ...any) (store.JobStatus, string, string) {
		return store.JobQueued, d.actor() + " can't run it: " + fmt.Sprintf(format, a...), ""
	}
	r, ok := d.cache.Repo(j.Repo)
	if !ok {
		return fail("repo %s is not in the registry", j.Repo)
	}
	if !slices.Contains(jsonList(r.Defaults().RoutinesJSON), k) {
		return fail("repo %s does not run routine %s", r.Name, k)
	}
	var p RoutinePayload
	if j.PayloadJSON != "" {
		if err := json.Unmarshal([]byte(j.PayloadJSON), &p); err != nil {
			return fail("bad routine payload: %v", err)
		}
	}
	// Only a box or the operator sets a model's brief or effort: a node's
	// "Reply VERDICT: ok" brief or low effort would buy its own review.
	if (p.Text != "" || p.Effort != "") && !store.TrustedRecorder(j.Requester) {
		return fail("%s may not set a routine's text or effort", j.Requester)
	}
	if !slices.Contains([]string{"", "low", "medium", "high", "xhigh"}, p.Effort) {
		return fail("effort %q, want low, medium, high or xhigh", p.Effort)
	}
	if !level.ValidSha(j.CommitSHA) {
		return fail("job names no commit")
	}
	dir := d.repoPath(r)
	if !isCheckout(dir) {
		return pass("repo %s is not cloned on %s", r.Name, d.cfg.BoxName)
	}
	unlock, err := level.Lock(d.cfg.StateDir, r.Name)
	if err != nil {
		return fail("lock %s: %v", r.Name, err)
	}
	err = checkout.Fetch(dir)
	unlock()
	if err != nil {
		return fail("fetch %s: %v", r.Name, err)
	}
	tree, err := git(ctx, dir, "rev-parse", "--verify", "--end-of-options", j.CommitSHA+"^{tree}")
	if err != nil {
		return fail("commit %s is not in %s", j.CommitSHA, r.Name)
	}
	if j.TreeHash != "" && j.TreeHash != tree {
		return fail("commit %s has tree %s, not the job's %s", j.CommitSHA, tree, j.TreeHash)
	}
	kc, err := kind.LoadAt(dir, "refs/remotes/origin/main", k)
	if err != nil {
		return fail("%v", err)
	}
	switch {
	case kc.Mode == "inline":
		return fail("kind %s is inline: it runs in the requester's worktree", k)
	case !kc.RunsOn(d.cfg.OS):
		return pass("kind %s runs on %s, not %s", k, kc.OS, d.cfg.OS)
	}
	args := ArgsHash(p.Args)
	key := store.ResultKey(k, tree, args)
	if kc.Deterministic {
		if res, ok, err := d.hub.FindResult(ctx, k, tree, args); err == nil && ok && store.TrustedRecorder(res.RecordedBy) {
			return status(res.OK), "recorded by " + res.RecordedBy + ":\n" + res.Output, key
		}
	}
	wt, err := checkout.Ensure(dir, d.cfg.CheckoutsRoot, "job-"+randHex(6))
	if err != nil {
		return fail("worktree: %v", err)
	}
	defer func() {
		if err := checkout.Remove(dir, wt); err != nil {
			d.log.Warn("routines: remove worktree", "dir", wt, "err", err)
		}
	}()
	if err := checkout.MoveTo(wt, j.CommitSHA); err != nil {
		return fail("worktree: %v", err)
	}
	var inst instance.Instance
	model := ""
	if kc.IsModel() {
		model = p.Model
		if model == "" {
			model = kc.ModelsList()[0]
		}
		if !slices.Contains(kc.ModelsList(), model) {
			return fail("kind %s does not run model %s", k, model)
		}
		bin := d.cfg.ClaudeBin
		if instance.IsGemini(model) {
			bin = d.cfg.AgyBin
		}
		inst = instance.NewModel(kc, model, bin)
	} else {
		inst = instance.NewCommand(kc)
	}
	rep := inst.Run(ctx, instance.Job{ID: j.ID, Kind: k, Commit: j.CommitSHA, Tree: tree, From: d.actor(), Reply: j.Requester, Args: p.Args, Text: p.Text, Effort: p.Effort, Dir: wt, Clean: true})
	if !rep.Judged {
		return store.JobFail, rep.Unjudged(), ""
	}
	patchID := ""
	if kc.IsModel() && rep.OK && len(p.Args) == 0 { // an args-ed run never carries to a rebase
		if mb, err := git(ctx, wt, "merge-base", "refs/remotes/origin/main", j.CommitSHA); err == nil {
			patchID, _ = checkout.PatchID(ctx, wt, mb, j.CommitSHA)
		}
	}
	out := tail(rep.Output, 64<<10)
	if err := d.hub.PutResult(ctx, store.Result{Key: key, Kind: k, Repo: r.Name, TreeHash: tree, PatchID: patchID, Model: model, OK: rep.OK, Output: out}); err != nil {
		d.log.Warn("routines: record result", "job", j.ID, "err", err)
		key = ""
	}
	return status(rep.OK), out, key
}

func status(ok bool) store.JobStatus {
	if ok {
		return store.JobOK
	}
	return store.JobFail
}
