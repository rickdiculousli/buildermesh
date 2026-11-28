package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/brief"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func (a *app) cmdSpec(args []string) error {
	return a.sub("spec", args, map[string]func([]string) error{
		"list": a.specList, "next-id": a.specNextID, "set": a.specSet, "template": a.specTemplate,
		"steps": a.specSteps, "verified": a.specVerified, "rulings": a.specRulings,
	})
}

type fields []spec.Field

func (f *fields) String() string { return fmt.Sprint(*f) }

func (f *fields) Set(v string) error {
	x, err := spec.ParseField(v)
	if err != nil {
		return err
	}
	*f = append(*f, x)
	return nil
}

// ledgerDir is --repo's checkout, else this directory's top.
func (a *app) ledgerDir(ctx context.Context, repo string) (string, error) {
	if err := a.loadConfig(); err != nil {
		return "", err
	}
	if repo != "" {
		r, err := a.repo(ctx, repo)
		if err != nil {
			return "", err
		}
		return repoDir(r), nil
	}
	top, err := gitOut(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fail(exitUsage, "not in a checkout; pass --repo")
	}
	return top, nil
}

func ledgerFail(err error) error {
	var le *spec.LedgerError
	if errors.As(err, &le) {
		return fail(exitError, "%s", le.Msg)
	}
	return err
}

func (a *app) specList(args []string) error {
	fs := a.flags("spec list")
	repo := fs.String("repo", "", "registry repo (default this directory's)")
	status := fs.String("status", "", "only specs in this status")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *status != "" && !spec.ValidStatus(*status) {
		return fail(exitUsage, "--status %q is not one of %s", *status, strings.Join(spec.Statuses, ", "))
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	dir, err := a.ledgerDir(ctx, *repo)
	if err != nil {
		return err
	}
	all, err := spec.Scan(dir, a.cfg.Spec.Glob)
	if err != nil {
		return ledgerFail(err)
	}
	var specs []*spec.Spec
	for _, s := range all {
		if *status == "" || s.Status() == *status {
			specs = append(specs, s)
		}
	}
	if a.json {
		b, err := spec.MarshalJSON(specs)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "%s\n", b)
		return nil
	}
	for _, s := range specs {
		fmt.Fprintln(a.stdout, s.Row())
	}
	return nil
}

// specNextID claims the repo's next spec ids on the hub, none below the
// highest on main; with no hub it prints the next unclaimed.
func (a *app) specNextID(args []string) error {
	fs := a.flags("spec next-id")
	repo := fs.String("repo", "", "registry repo (default this directory's)")
	count := fs.Int("count", 1, "how many ids to claim, a contiguous block")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *count < 1 || *count > 20 {
		return fail(exitUsage, "--count %d: want 1 to 20", *count)
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	dir, err := a.ledgerDir(ctx, *repo)
	if err != nil {
		return err
	}
	ref := "main"
	if gitwork.HasOrigin(ctx, dir) {
		if _, err := gitOut(ctx, dir, "fetch", "--quiet", "origin", "main"); err == nil {
			ref = "origin/main"
		}
	}
	specs, err := spec.ScanRef(dir, a.cfg.Spec.Glob, ref)
	if err != nil {
		return ledgerFail(err)
	}
	floor := spec.NextID(specs)
	ids := func(first int) string {
		if *count == 1 {
			return fmt.Sprintf("%03d", first)
		}
		return fmt.Sprintf("%03d-%03d", first, first+*count-1)
	}
	r, err := a.repoFlag(ctx, *repo)
	if err != nil {
		return err
	}
	c, err := a.actorHub()
	if err != nil {
		fmt.Fprintf(a.stderr, "next-id: no hub, so %s is not claimed: another writer may take it\n", ids(floor))
		fmt.Fprintln(a.stdout, ids(floor))
		return nil
	}
	first, err := c.ClaimSpecID(ctx, r.Name, *count, floor)
	if err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, ids(first))
	return nil
}

func (a *app) specSet(args []string) error {
	fs := a.flags("spec set")
	repo := fs.String("repo", "", "registry repo (default this directory's)")
	id := fs.String("id", "", "spec id, or a comma list")
	status := fs.String("status", "", "the new status")
	from := fs.String("from", "", "comma-separated statuses it may move from")
	land := fs.Bool("land", false, "land the edit on main in one commit, from a bmesh worktree")
	var extra fields
	fs.Var(&extra, "field", "KEY=VALUE to set (repeatable)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *id == "" || *status == "" {
		return fail(exitUsage, "usage: bmesh spec set --id NNN[,NNN] --status S [--repo R] [--from A,B] [--field K=V]... [--land]")
	}
	var ids []int
	for _, x := range strings.Split(*id, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return fail(exitUsage, "--id %q is not a number", x)
		}
		if !slices.Contains(ids, n) {
			ids = append(ids, n)
		}
	}
	slices.Sort(ids)
	if !spec.ValidStatus(*status) {
		return fail(exitUsage, "--status %q is not one of %s", *status, strings.Join(spec.Statuses, ", "))
	}
	var allowed []string
	if *from != "" {
		allowed = strings.Split(*from, ",")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dir, err := a.ledgerDir(ctx, *repo)
	if err != nil {
		return err
	}
	set := func(d, where string) (bool, error) {
		updated, changed, err := a.setSpecs(d, where, ids, *status, allowed, extra)
		for _, u := range updated {
			fmt.Fprintln(a.stdout, u.Row())
		}
		return changed, err
	}
	if !*land {
		_, err := set(dir, "in "+filepath.Join(dir, spec.Dir(a.cfg.Spec.Glob)))
		return err
	}
	if common, err := gitOut(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil && filepath.Base(common) == ".git" {
		dir = filepath.Dir(common)
	}
	r, err := a.repoAt(ctx, dir)
	if err != nil {
		return err
	}
	nums := make([]string, len(ids))
	for i, n := range ids {
		nums[i] = fmt.Sprintf("%03d", n)
	}
	msg := fmt.Sprintf("Spec %s: %s", nums[0], *status)
	if len(ids) > 1 {
		msg = fmt.Sprintf("Specs %s: %s", strings.Join(nums, ", "), *status)
	}
	sha, err := gitwork.EditOnMain(ctx, gitwork.Edit{Repo: r.Name, RepoPath: dir, What: "spec", Worktrees: a.cfg.Expand(a.cfg.Runner.Worktrees),
		Lock:  gitwork.RepoLock(stateDir(), r.Name),
		Check: func(d string) error { _, err := spec.Scan(d, a.cfg.Spec.Glob); return ledgerFail(err) },
		Warn:  func(err error) { fmt.Fprintf(a.stderr, "bmesh: %v\n", err) },
	}, func(wt string) (string, []string, error) {
		changed, err := set(wt, "on main in "+dir)
		if err != nil || !changed {
			return "", nil, err
		}
		return msg, []string{spec.Dir(a.cfg.Spec.Glob)}, nil
	})
	if err != nil {
		return err
	}
	if sha == "" {
		fmt.Fprintln(a.stdout, "nothing to land")
		return nil
	}
	fmt.Fprintf(a.stdout, "landed %s on main: %s\n", sha[:8], msg)
	return nil
}

func (a *app) setSpecs(dir, where string, ids []int, status string, allowed []string, extra []spec.Field) ([]*spec.Spec, bool, error) {
	specs, err := spec.Scan(dir, a.cfg.Spec.Glob)
	if err != nil {
		return nil, false, ledgerFail(err)
	}
	var todo []*spec.Spec
	for _, n := range ids {
		s, ok := spec.Find(specs, n)
		if !ok {
			return nil, false, fail(exitError, "no spec %03d %s; bmesh spec list shows the ids", n, where)
		}
		if err := spec.CheckFrom(s, allowed); err != nil {
			return nil, false, ledgerFail(err)
		}
		todo = append(todo, s)
	}
	var out []*spec.Spec
	changed := false
	for _, s := range todo {
		u, err := spec.SetStatus(s, status, allowed, extra...)
		if err != nil {
			return nil, false, ledgerFail(err)
		}
		changed = changed || u.Text != s.Text
		out = append(out, u)
	}
	return out, changed, nil
}

func (a *app) specRulings(args []string) error {
	if len(args) != 0 {
		return fail(exitUsage, "usage: bmesh spec rulings")
	}
	fmt.Fprintln(a.stdout, brief.Rulings)
	return nil
}

func (a *app) specTemplate(args []string) error {
	fs := a.flags("spec template")
	repo := fs.String("repo", "", "registry repo whose override to prefer (default this directory's)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	dir, _ := a.ledgerDir(ctx, *repo)
	text, _, err := brief.Template(dir, "half-pager")
	if err != nil {
		return err
	}
	if dir != "" && ownModuleRepo(dir) {
		text = brief.WithUpgrading(text)
	}
	fmt.Fprint(a.stdout, text)
	return nil
}

// specSteps prints a landed spec's operator steps with the hub's ticks,
// or with no id every open one; --tick records steps done.
func (a *app) specSteps(args []string) error {
	fs := a.flags("spec steps")
	repo := fs.String("repo", "", "registry repo (default this directory's)")
	tick := fs.String("tick", "", "record these steps done: N,N")
	note := fs.String("note", "", "with --tick: a word on how")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	dir, err := a.ledgerDir(ctx, *repo)
	if err != nil {
		return err
	}
	r, err := a.repoFlag(ctx, *repo)
	if err != nil {
		return err
	}
	c, err := a.actorHub()
	if err != nil {
		return err
	}
	specs, err := spec.Scan(dir, a.cfg.Spec.Glob)
	if err != nil {
		return ledgerFail(err)
	}
	isBox := func(string) bool { return true }
	if boxes, err := c.ListBoxes(ctx); err == nil {
		names := map[string]bool{}
		for _, b := range boxes {
			names[b.Name] = true
		}
		isBox = func(n string) bool { return names[n] }
	}
	var pick []*spec.Spec
	if len(pos) > 0 {
		n, err := strconv.Atoi(pos[0])
		if err != nil {
			return fail(exitUsage, "spec id %q is not a number", pos[0])
		}
		s, ok := spec.Find(specs, n)
		if !ok {
			return fail(exitError, "no spec %03d in %s", n, dir)
		}
		pick = []*spec.Spec{s}
	} else {
		if *tick != "" {
			return fail(exitUsage, "--tick names one spec: bmesh spec steps NNN --tick N")
		}
		pick = specs
	}
	if *tick != "" {
		for _, x := range strings.Split(*tick, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(x))
			if err != nil || n < 1 {
				return fail(exitUsage, "--tick %q: want step numbers", x)
			}
			if err := c.MarkStep(ctx, store.Step{Repo: r.Name, SpecID: pick[0].ID, StepNum: n, Note: *note}); err != nil {
				return err
			}
		}
	}
	shown := 0
	for _, s := range pick {
		steps, err := s.OperatorSteps(isBox)
		if err != nil || len(steps) == 0 {
			continue
		}
		ticks, err := c.ListSteps(ctx, r.Name, s.ID)
		if err != nil {
			return err
		}
		steps = spec.Ticked(steps, ticks)
		if len(pos) == 0 && spec.Open(steps) == 0 {
			continue
		}
		fmt.Fprintf(a.stdout, "%s %s:\n", s.IDString(), s.Title())
		for _, st := range steps {
			fmt.Fprintf(a.stdout, "  %s\n", st)
		}
		shown++
	}
	if shown == 0 {
		fmt.Fprintln(a.stdout, "steps: none open")
	}
	return nil
}

// specVerified prints the verified line composed from the results for
// HEAD's tree, or --commit's, for the kinds the repo runs.
func (a *app) specVerified(args []string) error {
	fs := a.flags("spec verified")
	commit := fs.String("commit", "HEAD", "compose from the results for this commit's tree")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	top, err := a.ledgerDir(ctx, "")
	if err != nil {
		return err
	}
	r, err := a.repoAt(ctx, top)
	if err != nil {
		return err
	}
	c, err := a.actorHub()
	if err != nil {
		return err
	}
	kinds, err := kind.LoadDir(top)
	if err != nil {
		return err
	}
	var wants []spec.Want
	for _, k := range kinds {
		if slices.Contains(jsonList(r.RoutinesJSON), k.Name) {
			m := ""
			if k.IsModel() {
				m = k.ModelsList()[0]
			}
			wants = append(wants, spec.Want{Kind: k.Name, Model: m})
		}
	}
	entries, err := spec.ComposeVerified(ctx, c, top, r.Name, *commit, wants)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fail(exitRefused, "%v", spec.ErrNoResults)
	}
	fmt.Fprintf(a.stdout, "verified: %s\n", spec.FormatVerified(entries))
	return nil
}
