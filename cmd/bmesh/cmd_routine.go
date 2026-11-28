package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/instance"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
	wsetup "github.com/rickdiculousli/buildermesh/internal/setup"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func (a *app) cmdRoutine(args []string) error {
	return a.sub("routine", args, map[string]func([]string) error{
		"list": a.routineList, "status": a.routineStatus, "run": a.routineRun, "queue": a.routineQueue,
		"wait": a.routineWait, "result": a.routineResult,
	})
}

// routineHub is the hub as this command's node when it runs in one, else
// as this box.
func (a *app) routineHub() (*hubclient.Client, string, error) {
	if c, ln, err := a.nodeHub(); err == nil {
		return c, ln.Path, nil
	} else if !errors.Is(err, errNoNode) {
		return nil, "", err
	}
	c, err := a.hub()
	if err != nil {
		return nil, "", err
	}
	return c, "box:" + a.cfg.BoxName(), nil
}

// here is this worktree's top, its registry repo and its kinds.
func (a *app) here(ctx context.Context) (top string, r store.Repo, kinds []kind.Kind, err error) {
	if top, err = gitOut(ctx, ".", "rev-parse", "--show-toplevel"); err != nil {
		return "", r, nil, fail(exitUsage, "routine runs in a checkout")
	}
	if r, err = a.repoAt(ctx, top); err != nil {
		return "", r, nil, err
	}
	kinds, err = kind.LoadDir(top)
	return top, r, kinds, err
}

func findKind(kinds []kind.Kind, name string) (kind.Kind, error) {
	i := slices.IndexFunc(kinds, func(k kind.Kind) bool { return k.Name == name })
	if i < 0 {
		return kind.Kind{}, fail(exitUsage, "no routine kind %q here (.bmesh/routines/%s.toml)", name, name)
	}
	return kinds[i], nil
}

func (a *app) routineList(args []string) error {
	fs := a.flags("routine list")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	_, r, kinds, err := a.here(ctx)
	if err != nil {
		return err
	}
	c, err := a.hub()
	if err != nil {
		return err
	}
	type row struct {
		Kind, Mode string
		Queued     int
		Models     []string `json:",omitempty"`
	}
	var out []row
	for _, k := range kinds {
		jobs, err := c.ListJobs(ctx, store.JobFilter{Queue: "routine." + k.Name, Repo: r.Name, Statuses: []store.JobStatus{store.JobQueued, store.JobRunning}})
		if err != nil {
			return err
		}
		out = append(out, row{k.Name, cmpOr(k.Mode, "fresh"), len(jobs), k.ModelsList()})
	}
	if a.json {
		return a.printJSON(out)
	}
	for _, x := range out {
		fmt.Fprintf(a.stdout, "%s\t%s\t%d queued\t%s\n", x.Kind, x.Mode, x.Queued, strings.Join(x.Models, ","))
	}
	return nil
}

func (a *app) routineStatus(args []string) error {
	fs := a.flags("routine status")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	f := store.JobFilter{Statuses: []store.JobStatus{store.JobQueued, store.JobRunning}, Limit: 200}
	if len(pos) > 0 {
		f.Queue = "routine." + pos[0]
	}
	jobs, err := c.ListJobs(ctx, f)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(jobs)
	}
	if len(jobs) == 0 {
		fmt.Fprintln(a.stdout, "routines: none queued or running")
	}
	for _, j := range jobs {
		fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\t%.8s\t%s\n", j.ID, j.Queue, j.Repo, j.Status, j.CommitSHA, dash(j.ClaimedBy))
	}
	return nil
}

// routineRun runs kind on this worktree's HEAD (its tree clean) and
// records the result; a deterministic kind answers from a recorded one.
// With no hub it runs and records nothing.
func (a *app) routineRun(args []string) error {
	fs := a.flags("routine run")
	commit := fs.String("commit", "HEAD", "the commit to run on (its tree must be the worktree's)")
	model := fs.String("model", "", "a model kind's model (default its first)")
	rerun := fs.Bool("rerun", false, "run a deterministic kind even when a result is recorded")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fail(exitUsage, "usage: bmesh routine run <kind> [--commit C] [--model M] [--rerun] [-- args...]")
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
	defer cancel()
	top, err := gitOut(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return fail(exitUsage, "routine run runs in a checkout")
	}
	kinds, err := kind.LoadDir(top)
	if err != nil {
		return err
	}
	k, err := findKind(kinds, pos[0])
	if err != nil {
		return err
	}
	if st, err := gitOut(ctx, top, "status", "--porcelain"); err != nil || st != "" {
		return fail(exitRefused, "refused: the worktree has changes not committed; a result is for a commit's tree")
	}
	sha, err := gitOut(ctx, top, "rev-parse", "--verify", *commit+"^{commit}")
	if err != nil {
		return fail(exitUsage, "--commit %s: %v", *commit, err)
	}
	tree, _ := gitOut(ctx, top, "rev-parse", sha+"^{tree}")
	if k.IsModel() && *model == "" {
		*model = k.ModelsList()[0]
	}
	c, _, cerr := a.routineHub()
	repo := ""
	if cerr == nil {
		if r, err := a.repoAt(ctx, top); err == nil {
			repo = r.Name
		}
		if k.Deterministic && !*rerun {
			if r, ok, err := c.FindResult(ctx, k.Name, tree, boxd.ArgsHash(pos[1:])); err == nil && ok && r.Model == *model {
				fmt.Fprintf(a.stdout, "%s\n%s %s t:%s (recorded by %s)\n", strings.TrimRight(r.Output, "\n"), k.Name, okWord(r.OK), tree[:8], r.RecordedBy)
				return exitFor(r.OK)
			}
		}
	} else {
		c = nil // offline: run, record nothing
		fmt.Fprintf(a.stderr, "bmesh: no hub (%v): running, recording nothing\n", cerr)
	}
	ok, _, err := a.runKind(ctx, c, repo, k, top, sha, tree, *model, pos[1:], a.stdout)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s %s t:%s\n", k.Name, okWord(ok), tree[:8])
	return exitFor(ok)
}

func exitFor(ok bool) error {
	if ok {
		return nil
	}
	return fail(exitError, "")
}

// runKind runs kind k in dir at commit (tree), after the setup the commit
// names, and records the result on c (nil records nothing); its output
// goes to out as it runs.
func (a *app) runKind(ctx context.Context, c *hubclient.Client, repo string, k kind.Kind, dir, commit, tree, model string, args []string, out io.Writer) (bool, string, error) {
	rc, err := kind.LoadRepoConfig(dir)
	if err != nil {
		return false, "", err
	}
	if _, output, err := wsetup.Ensure(ctx, dir, rc.Setup, wsetup.Options{Out: out}); err != nil {
		return false, "", fail(exitRefused, "setup %s failed:\n%s", rc.Setup.Command, wsetup.Tail(output, 4000))
	}
	var inst instance.Instance
	if k.IsModel() {
		inst = instance.NewModel(k, model, claudeCommand(a.cfg))
	} else {
		inst = instance.NewCommand(k)
	}
	id, _ := uuid4()
	rep := inst.Run(ctx, instance.Job{ID: id, Kind: k.Name, Commit: commit, Tree: tree, From: cmpOr(a.self, "box:"+a.cfg.BoxName()),
		Args: args, Dir: dir, Out: out})
	if !rep.Judged {
		return false, rep.Output, fail(exitError, "%s", rep.Unjudged())
	}
	if k.IsModel() {
		fmt.Fprintln(out, strings.TrimRight(rep.Output, "\n"))
	}
	if c != nil && repo != "" {
		r := store.Result{Key: store.ResultKey(k.Name, tree, boxd.ArgsHash(args)), Kind: k.Name, Repo: repo, TreeHash: tree, Model: model,
			OK: rep.OK, Output: tail(rep.Output, 64<<10)}
		if k.IsModel() {
			r.PatchID = patchFromMain(ctx, dir, commit)
		}
		if err := c.PutResult(ctx, r); err != nil {
			fmt.Fprintf(a.stderr, "bmesh: record %s: %v\n", k.Name, err)
		}
	}
	return rep.OK, rep.Output, nil
}

// patchFromMain is commit's patch-id from its merge-base with main.
func patchFromMain(ctx context.Context, dir, commit string) string {
	base := "main"
	if gitwork.HasOrigin(ctx, dir) {
		base = "origin/main"
	}
	mb, err := gitOut(ctx, dir, "merge-base", base, commit)
	if err != nil {
		return ""
	}
	p, _ := checkout.PatchID(ctx, dir, mb, commit)
	return p
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// routineQueue queues kind on a commit for a fresh run on any box that
// runs routines; a deterministic kind with a result answers at once.
func (a *app) routineQueue(args []string) error {
	fs := a.flags("routine queue")
	commit := fs.String("commit", "HEAD", "the commit to run on")
	model := fs.String("model", "", "a model kind's model (default its first)")
	rerun := fs.Bool("rerun", false, "queue a deterministic kind even when a result is recorded")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fail(exitUsage, "usage: bmesh routine queue <kind> [--commit C] [--model M] [-- args...]")
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	top, r, kinds, err := a.here(ctx)
	if err != nil {
		return err
	}
	k, err := findKind(kinds, pos[0])
	if err != nil {
		return err
	}
	if k.Mode == "inline" {
		return fail(exitUsage, "kind %s is inline: bmesh routine run %s", k.Name, k.Name)
	}
	sha, err := gitOut(ctx, top, "rev-parse", "--verify", *commit+"^{commit}")
	if err != nil {
		return fail(exitUsage, "--commit %s: %v", *commit, err)
	}
	tree, _ := gitOut(ctx, top, "rev-parse", sha+"^{tree}")
	c, _, err := a.routineHub()
	if err != nil {
		return err
	}
	if k.Deterministic && !*rerun {
		if res, ok, err := c.FindResult(ctx, k.Name, tree, boxd.ArgsHash(pos[1:])); err == nil && ok {
			fmt.Fprintf(a.stdout, "%s %s t:%s (recorded by %s)\n", k.Name, okWord(res.OK), tree[:8], res.RecordedBy)
			return nil
		}
	}
	if gitwork.HasOrigin(ctx, top) {
		if b, err := gitOut(ctx, top, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && b != "main" {
			gitOut(ctx, top, "push", "--quiet", "--force-with-lease", "origin", sha+":refs/heads/"+b)
		}
	}
	j, err := c.Enqueue(ctx, store.Job{Queue: "routine." + k.Name, Repo: r.Name, CommitSHA: sha, TreeHash: tree,
		PayloadJSON: mustJSON(boxd.RoutinePayload{Args: pos[1:], Model: *model})})
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(j)
	}
	fmt.Fprintf(a.stdout, "queued %s %s t:%s\n", j.ID, k.Name, tree[:8])
	return nil
}

func (a *app) routineWait(args []string) error {
	fs := a.flags("routine wait")
	timeout := fs.Duration("timeout", 30*time.Minute, "how long to wait")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fail(exitUsage, "usage: bmesh routine wait <job> [--timeout D]")
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout+time.Minute)
	defer cancel()
	c, _, err := a.routineHub()
	if err != nil {
		return err
	}
	j, err := waitJob(ctx, c, pos[0], *timeout)
	if err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, strings.TrimRight(j.Output, "\n"))
	return exitFor(j.Status == store.JobOK)
}

func (a *app) routineResult(args []string) error {
	if len(args) == 0 || args[0] != "find" && args[0] != "record" {
		return fail(exitUsage, "usage: bmesh routine result find|record <kind> ...")
	}
	fs := a.flags("routine result " + args[0])
	commit := fs.String("commit", "HEAD", "the commit whose tree it is for")
	model := fs.String("model", "", "the model it is of")
	okF := fs.Bool("ok", false, "record: the kind passed")
	failF := fs.Bool("fail", false, "record: the kind failed")
	output := fs.String("output", "", "record: a file of its output (- reads stdin)")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fail(exitUsage, "usage: bmesh routine result %s <kind> [--commit C] [--model M] [-- args...]", args[0])
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	top, err := gitOut(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return fail(exitUsage, "routine result runs in a checkout")
	}
	tree, err := gitOut(ctx, top, "rev-parse", "--verify", *commit+"^{tree}")
	if err != nil {
		return fail(exitUsage, "--commit %s: %v", *commit, err)
	}
	c, _, err := a.routineHub()
	if err != nil {
		return err
	}
	name, rest := pos[0], pos[1:]
	if args[0] == "find" {
		r, ok, err := c.FindResult(ctx, name, tree, boxd.ArgsHash(rest))
		if err != nil {
			return err
		}
		if !ok || *model != "" && r.Model != *model {
			return fail(exitRefused, "no %s result for t:%s", name, tree[:8])
		}
		if a.json {
			return a.printJSON(r)
		}
		fmt.Fprintf(a.stdout, "%s %s t:%s m:%s by %s at %s\n", r.Kind, okWord(r.OK), tree[:8], dash(r.Model), r.RecordedBy, r.RecordedAt.UTC().Format(time.RFC3339))
		return nil
	}
	if *okF == *failF {
		return fail(exitUsage, "result record needs --ok or --fail")
	}
	text := ""
	switch *output {
	case "":
	case "-":
		b, err := io.ReadAll(a.stdin)
		if err != nil {
			return err
		}
		text = string(b)
	default:
		b, err := os.ReadFile(*output)
		if err != nil {
			return err
		}
		text = string(b)
	}
	r, err := a.repoAt(ctx, top)
	if err != nil {
		return err
	}
	sha, _ := gitOut(ctx, top, "rev-parse", *commit)
	res := store.Result{Key: store.ResultKey(name, tree, boxd.ArgsHash(rest)), Kind: name, Repo: r.Name, TreeHash: tree, Model: *model, OK: *okF, Output: text}
	if *model != "" {
		res.PatchID = patchFromMain(ctx, top, sha)
	}
	if err := c.PutResult(ctx, res); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "recorded %s %s t:%s\n", name, okWord(*okF), tree[:8])
	return nil
}

// codePaths is r's code as git pathspecs: its code and setup_inputs, else
// everything but the spec files.
func codePaths(r store.Repo, glob string) []string {
	return selfupdate.CodePaths(jsonList(r.CodeJSON), jsonList(r.SetupInputsJSON), glob)
}

// verifyMain checks main's code head before leads branch from it: a
// verify result recorded for its tree answers; else the repo's verify
// kind runs in a worktree there and records. A repo with no verify kind
// passes; a failing verify refuses, unless force.
func (a *app) verifyMain(ctx context.Context, c *hubclient.Client, r store.Repo, repoPath string, note io.Writer, force bool) error {
	sha, err := selfupdate.CodeHead(repoPath, "main", codePaths(r, a.cfg.Spec.Glob))
	if err != nil {
		return err
	}
	tree, err := gitOut(ctx, repoPath, "rev-parse", sha+"^{tree}")
	if err != nil {
		return err
	}
	res, ok, err := c.FindResult(ctx, "verify", tree, "")
	if err != nil {
		return err
	}
	how := "recorded"
	if !ok {
		if force {
			fmt.Fprintf(note, "--force: past verify main %.8s: no result for t:%.8s\n", sha, tree)
			return nil
		}
		k, kerr := kind.LoadAt(repoPath, sha, "verify")
		if errors.Is(kerr, kind.ErrNotFound) {
			fmt.Fprintf(note, "verify: %s defines none\n", r.Name)
			return nil
		}
		if kerr != nil {
			return kerr
		}
		tag, _ := gitwork.ShortHex()
		branch := gitwork.RepoToken(r.Name) + "-verify-" + tag
		wt := filepath.Join(a.cfg.Expand(a.cfg.Runner.Worktrees), r.Name, branch)
		if err := gitwork.AddWorktree(ctx, repoPath, wt, branch, sha); err != nil {
			return err
		}
		defer gitwork.RemoveWorktree(context.WithoutCancel(ctx), repoPath, wt, branch, false)
		model := ""
		if k.IsModel() {
			model = k.ModelsList()[0]
		}
		fmt.Fprintf(note, "verify main %.8s: running at t:%.8s\n", sha, tree)
		okRun, output, err := a.runKind(ctx, c, r.Name, k, wt, sha, tree, model, nil, io.Discard)
		if err != nil {
			return err
		}
		res, how = store.Result{OK: okRun, Output: output}, "ran"
	}
	if res.OK {
		fmt.Fprintf(note, "verify main %.8s: ok t:%.8s (%s)\n", sha, tree, how)
		return nil
	}
	red := fmt.Sprintf("main is red at %.8s: verify fail t:%.8s (%s)", sha, tree, how)
	if force {
		fmt.Fprintf(note, "--force: past %s\n", red)
		return nil
	}
	return fail(exitRefused, "%s; build its fix with --force\n%s", red, lastLines(res.Output, 20))
}
