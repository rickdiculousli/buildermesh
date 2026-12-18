package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/prune"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func (a *app) cmdRepo(args []string) error {
	return a.sub("repo", args, map[string]func([]string) error{
		"list": a.repoList, "show": a.repoShow, "add": a.repoAdd, "edit": a.repoEdit, "remove": a.repoRemove,
		"import": a.repoImport, "export": a.repoExport, "sync": a.repoSync, "scaffold": a.repoScaffold,
		"prune": a.repoPrune, "release": a.repoRelease,
	})
}

func (a *app) repoList(args []string) error {
	if _, err := parse(a.flags("repo list"), args); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	rs, err := a.repos(ctx)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(rs)
	}
	for _, r := range rs {
		r = r.Defaults()
		fmt.Fprintf(a.stdout, "%s\t%s\thost %s\t%s\troutines %s\n", r.Name, r.Mode, dash(r.Host), dash(r.Remote), strings.Join(jsonList(r.RoutinesJSON), ","))
	}
	return nil
}

func (a *app) repoShow(args []string) error {
	pos, err := parse(a.flags("repo show"), args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh repo show <name> [--json]"))
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	r, err := a.repo(ctx, pos[0])
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(r)
	}
	fmt.Fprint(a.stdout, config.RenderRepos(map[string]config.Repo{r.Name: configRepo(r)}))
	fmt.Fprintf(a.stdout, "auto_clone = %v\nplugins = %s\nnext spec id %03d\n", r.AutoClone, r.PluginsJSON, r.NextSpecID)
	return nil
}

// putRepo writes r to the registry: directly from the operator or the
// admin box, with the approval key when it changes what a box runs on a
// box that has one; from another box it becomes the admin's approval
// (pending true).
func (a *app) putRepo(ctx context.Context, prev *store.Repo, r store.Repo) (pending bool, err error) {
	c, err := a.hub()
	if err != nil {
		return false, err
	}
	return a.approved(ctx, "Set repo "+r.Name+" in the registry", func(c *hubclient.Client) (string, error) { return c.PutRepo(ctx, r) }, c, repoDetails(prev, r)...)
}

// repoDetails is what a row has a box run, one structured line per field
// for the approval dialog (marking fields that differ from prev when editing).
func repoDetails(prev *store.Repo, r store.Repo) []string {
	field := func(name string, changed bool) string {
		if prev != nil && changed {
			return name + " (changed):"
		}
		return name + ":"
	}
	listText := func(xs []string) string {
		if len(xs) == 0 {
			return "none"
		}
		return strings.Join(xs, ", ")
	}
	verify := jsonList(r.VerifyJSON)
	verifyLabel := field("verify", prev != nil && prev.VerifyJSON != r.VerifyJSON)
	var lines []string
	switch len(verify) {
	case 0:
		lines = append(lines, verifyLabel+" none")
	case 1:
		lines = append(lines, verifyLabel+" "+verify[0])
	default:
		lines = append(lines, verifyLabel)
		for _, v := range verify {
			lines = append(lines, "  - "+v)
		}
	}
	setupVal := r.SetupCmd
	if setupVal == "" {
		setupVal = "none"
	}
	lines = append(lines,
		field("setup", prev != nil && prev.SetupCmd != r.SetupCmd)+" "+setupVal,
		field("routines", prev != nil && prev.RoutinesJSON != r.RoutinesJSON)+" "+listText(jsonList(r.RoutinesJSON)),
		field("plugins", prev != nil && prev.PluginsJSON != r.PluginsJSON)+" "+listText(jsonList(r.PluginsJSON)),
		fmt.Sprintf("%s %v", field("auto_clone", prev != nil && prev.AutoClone != r.AutoClone), r.AutoClone),
	)
	return lines
}

// approved runs write as this box, again signed with the approval key
// when the hub asks for the human's say-so; an edit proposed to the admin
// box prints its approval and is pending: not yet made.
func (a *app) approved(ctx context.Context, title string, write func(*hubclient.Client) (string, error), c *hubclient.Client, details ...string) (pending bool, err error) {
	id, err := write(c)
	if errors.Is(err, hubclient.ErrNeedsApproval) && id != "" {
		fmt.Fprintf(a.stdout, "proposed: approval %s waits on the admin box (bmesh box approve %s there)\n", id, id)
		return true, nil
	}
	if errors.Is(err, hubclient.ErrForbidden) && a.approvalPub() != nil {
		ac, _, kerr := a.approvalHub(title, details...)
		if kerr != nil {
			return false, kerr
		}
		_, err = write(ac)
	}
	return false, err
}

// repoFlags are the registry row's fields as flags.
type repoFlags struct {
	path, mode, remote, host, uxHost, pin, setup, setupTimeout *string
	verify, surfaces, routines, code, plugins, setupInputs     *string
	autoClone                                                  *bool
}

func (a *app) repoFlagSet(name string) (*repoFlags, func([]string) ([]string, error)) {
	fs := a.flags(name)
	f := &repoFlags{
		path: fs.String("path", "", "the checkout's path on every box (~ is the home)"), mode: fs.String("mode", "", "ship, companion, publish, fork or dormant"),
		remote: fs.String("remote", "", "the origin URL"), host: fs.String("host", "", "the box its builds and fixes run on"),
		uxHost: fs.String("ux-host", "", "the box its UI/UX round thread runs on"), pin: fs.String("pin", "", "the release it stays at"),
		setup: fs.String("setup", "", "the install command a fresh worktree runs"), setupTimeout: fs.String("setup-timeout", "", "its cap"),
		verify: fs.String("verify", "", "verify commands, comma-separated"), surfaces: fs.String("surfaces", "", "UI surfaces, comma-separated"),
		routines: fs.String("routines", "", "routine kinds, comma-separated"), code: fs.String("code", "", "code pathspecs, comma-separated"),
		plugins:     fs.String("plugins", "", "plugins it carries for every harness, comma-separated (* for all)"),
		setupInputs: fs.String("setup-inputs", "", "pathspecs whose change makes setup stale"),
		autoClone:   fs.Bool("auto-clone", false, "clone it on every box that lacks it"),
	}
	return f, func(args []string) ([]string, error) { return parse(fs, args) }
}

func splitList(s string) []string {
	out := []string{}
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// apply sets the flags given (set is the names given) on r.
func (f *repoFlags) apply(r *store.Repo, set map[string]bool) {
	for _, x := range []struct {
		name     string
		src, dst *string
	}{{"path", f.path, &r.Path}, {"mode", f.mode, &r.Mode}, {"remote", f.remote, &r.Remote}, {"host", f.host, &r.Host},
		{"ux-host", f.uxHost, &r.UXHost}, {"pin", f.pin, &r.Pin}, {"setup", f.setup, &r.SetupCmd}, {"setup-timeout", f.setupTimeout, &r.SetupTimeout}} {
		if set[x.name] {
			*x.dst = *x.src
		}
	}
	for _, x := range []struct {
		name     string
		src, dst *string
	}{{"verify", f.verify, &r.VerifyJSON}, {"surfaces", f.surfaces, &r.SurfacesJSON}, {"routines", f.routines, &r.RoutinesJSON},
		{"code", f.code, &r.CodeJSON}, {"plugins", f.plugins, &r.PluginsJSON}, {"setup-inputs", f.setupInputs, &r.SetupInputsJSON}} {
		if set[x.name] {
			*x.dst = mustJSON(splitList(*x.src))
		}
	}
	if set["auto-clone"] {
		r.AutoClone = *f.autoClone
	}
}

// check refuses a setup timeout on a row with no setup command, as
// repos.toml does.
func (f *repoFlags) check(r store.Repo, set map[string]bool) error {
	if set["setup-timeout"] && r.SetupCmd == "" {
		return fail(exitUsage, "--setup-timeout needs --setup: %s has no setup command", r.Name)
	}
	return nil
}

// given is the flags args names.
func given(args []string) map[string]bool {
	out := map[string]bool{}
	for _, a := range args {
		if name, ok := strings.CutPrefix(a, "--"); ok {
			name, _, _ = strings.Cut(name, "=")
			out[name] = true
		} else if name, ok := strings.CutPrefix(a, "-"); ok {
			name, _, _ = strings.Cut(name, "=")
			out[name] = true
		}
	}
	return out
}

func (a *app) repoAdd(args []string) error {
	f, parseIt := a.repoFlagSet("repo add")
	pos, err := parseIt(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *f.path == "" {
		return fail(exitUsage, "usage: bmesh repo add <name> --path P [--mode M] [--remote U] [--host B] [--verify a,b] ...")
	}
	if !auth.ValidRepoName(pos[0]) {
		return fail(exitUsage, "repo name %q", pos[0])
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	if _, err := a.repo(ctx, pos[0]); err == nil {
		return fail(exitRefused, "refused: %s is in the registry; bmesh repo edit %s", pos[0], pos[0])
	}
	r := store.Repo{Name: pos[0], Mode: "ship"}
	f.apply(&r, given(args))
	if err := f.check(r, given(args)); err != nil {
		return err
	}
	r = r.Defaults()
	if pending, err := a.putRepo(ctx, nil, r); err != nil || pending {
		return err
	}
	fmt.Fprintf(a.stdout, "added %s\n", r.Name)
	return nil
}

func (a *app) repoEdit(args []string) error {
	f, parseIt := a.repoFlagSet("repo edit")
	pos, err := parseIt(args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh repo edit <name> [--path P] [--mode M] [--verify a,b] ..."))
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	r, err := a.repo(ctx, pos[0])
	if err != nil {
		return err
	}
	was := r
	f.apply(&r, given(args))
	if err := f.check(r, given(args)); err != nil {
		return err
	}
	if pending, err := a.putRepo(ctx, &was, r); err != nil || pending {
		return err
	}
	fmt.Fprintf(a.stdout, "edited %s\n", r.Name)
	return nil
}

func (a *app) repoRemove(args []string) error {
	pos, err := parse(a.flags("repo remove"), args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh repo remove <name>"))
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	if pending, err := a.approved(ctx, "Remove repo "+pos[0]+" from the registry", func(c *hubclient.Client) (string, error) { return c.DeleteRepo(ctx, pos[0]) }, c); err != nil || pending {
		return err
	}
	fmt.Fprintf(a.stdout, "removed %s from the registry (its checkouts stay)\n", pos[0])
	return nil
}

// repoImport writes every row of a repos.toml to the registry.
func (a *app) repoImport(args []string) error {
	pos, err := parse(a.flags("repo import"), args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh repo import <repos.toml>"))
	}
	rows, err := config.LoadRepos(pos[0])
	if err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	for _, name := range sortedKeys(rows) {
		was, err := a.repo(ctx, name)
		var prev *store.Repo
		if err == nil {
			prev = &was
		}
		if pending, err := a.putRepo(ctx, prev, storeRepo(rows[name], was)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		} else if pending {
			continue
		}
		fmt.Fprintf(a.stdout, "imported %s\n", name)
	}
	return nil
}

// repoExport prints the registry as a repos.toml.
func (a *app) repoExport(args []string) error {
	if _, err := parse(a.flags("repo export"), args); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	rs, err := a.repos(ctx)
	if err != nil {
		return err
	}
	rows := map[string]config.Repo{}
	for _, r := range rs {
		rows[r.Name] = configRepo(r)
	}
	fmt.Fprint(a.stdout, config.RenderRepos(rows))
	return nil
}

// repoSync levels this box's checkouts with origin and announces each
// head, so every box's leveler fast-forwards its own at once.
func (a *app) repoSync(args []string) error {
	fs := a.flags("repo sync")
	dry := fs.Bool("dry-run", false, "say what it would do; touch nothing")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rs, err := a.repos(ctx)
	if err != nil {
		return err
	}
	c, err := a.boxHub()
	if err != nil {
		return err
	}
	n := 0
	for _, r := range rs {
		if len(pos) > 0 && r.Name != pos[0] || r.Mode == "dormant" {
			continue
		}
		n++
		dir := repoDir(r)
		if _, err := os.Stat(dir + "/.git"); err != nil {
			fmt.Fprintf(a.stdout, "%s: not cloned here (%s)\n", r.Name, dir)
			continue
		}
		if *dry {
			head, _ := gitOut(ctx, dir, "rev-parse", "--short", "HEAD")
			fmt.Fprintf(a.stdout, "%s: would level main (at %s) with origin and tell every box\n", r.Name, head)
			continue
		}
		if err := gitwork.LevelMain(ctx, dir); err != nil {
			fmt.Fprintf(a.stdout, "%s: %v\n", r.Name, err)
			continue
		}
		sha, err := gitOut(ctx, dir, "rev-parse", "main")
		if err != nil {
			fmt.Fprintf(a.stdout, "%s: %v\n", r.Name, err)
			continue
		}
		if _, err := c.AppendEvent(ctx, hub.AppendEventRequest{Kind: "repo.landed", Text: r.Name + " " + sha,
			PayloadJSON: mustJSON(map[string]string{"repo": r.Name, "sha": sha}), IdempotencyKey: "repo.landed:" + r.Name + ":" + sha}); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "%s: main %.8s; every box levels to it\n", r.Name, sha)
	}
	if len(pos) > 0 && n == 0 {
		return fail(exitUsage, "%s is not in the registry", pos[0])
	}
	return nil
}

// repoPrune judges this box's bmesh worktrees and branches of a repo (or
// every repo): keep or remove, with the reason; a dry run unless --apply.
func (a *app) repoPrune(args []string) error {
	fs := a.flags("repo prune")
	apply := fs.Bool("apply", false, "remove what it would; else a dry run")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rs, err := a.repos(ctx)
	if err != nil {
		return err
	}
	c, err := a.hub()
	if err != nil {
		return err
	}
	locals, _ := localNodes().List()
	for _, r := range rs {
		if len(pos) > 0 && r.Name != pos[0] {
			continue
		}
		dir := repoDir(r)
		if _, err := os.Stat(dir + "/.git"); err != nil {
			continue
		}
		hubNodes, err := c.ListNodes(ctx, store.NodeFilter{Repo: r.Name})
		if err != nil {
			return err
		}
		state := map[string]string{}
		for _, n := range hubNodes {
			state[n.Path] = string(n.State)
		}
		var nodes []prune.Node
		for _, l := range locals {
			if l.Repo == r.Name {
				nodes = append(nodes, prune.Node{Path: l.Path, Role: l.Role, Parent: l.Parent, Repo: l.Repo, RepoPath: l.RepoPath,
					Branch: l.Branch, Worktree: l.Worktree, Host: a.cfg.BoxName(), State: state[l.Path]})
			}
		}
		rows, err := prune.Repo(ctx, prune.Checkout{Repo: r.Name, Path: dir, Self: a.cfg.BoxName(), Nodes: nodes,
			Worktrees: a.cfg.Expand(a.cfg.Runner.Worktrees), Checkouts: a.cfg.Expand(a.cfg.Runner.Checkouts), StateDir: stateDir(), Apply: *apply})
		for _, row := range rows {
			fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\n", row.Repo, row.Action, row.What, row.Reason)
		}
		if err != nil {
			return err
		}
	}
	if !*apply {
		fmt.Fprintln(a.stdout, "dry run: --apply removes the remove rows")
	}
	return nil
}
