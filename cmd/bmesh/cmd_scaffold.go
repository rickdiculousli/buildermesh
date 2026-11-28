package main

import (
	"fmt"
	"os"

	"github.com/rickdiculousli/buildermesh"
	"github.com/rickdiculousli/buildermesh/internal/scaffold"
)

const scaffoldUsage = "usage: bmesh repo scaffold <repo> [--check]"

// cmdScaffold gives a ship repo its AGENTS.md sections, its proposals
// directory and the routine kinds its row names: bmesh scaffold <repo>
// [--check], <repo> a row's name, its checkout or a worktree of it (which
// is written in place). --check prints the unified diff of what would change and
// exits 1 when there is any; a row that is not ship, or a repo without a
// row, exits 2.
func (a *app) repoScaffold(args []string) error {
	fs := a.flags("repo scaffold")
	check := fs.Bool("check", false, "print the diff and exit 1 when the repo would change; write nothing")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fail(exitUsage, scaffoldUsage)
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	// A row's name, else a checkout or worktree of one (written in place).
	r, err := a.repo(ctx, pos[0])
	repoPath := repoDir(r)
	if err != nil {
		if st, serr := os.Stat(pos[0]); serr != nil || !st.IsDir() {
			return err
		}
		if r, err = a.repoAt(ctx, pos[0]); err != nil {
			return err
		}
		repoPath = pos[0]
	}
	row, name := configRepo(r), r.Name
	if row.Mode != "ship" {
		return fail(exitUsage, "%s is %s; only ship repos are scaffolded", name, row.Mode)
	}
	targets, skipped, err := scaffold.Targets(repoPath, row, buildermesh.AgentsSnippet)
	if err != nil {
		return err
	}
	for _, t := range targets {
		if t.Note != "" {
			fmt.Fprintln(a.stdout, t.Note)
		}
	}
	if *check {
		diff := scaffold.Plan(targets)
		fmt.Fprint(a.stdout, diff)
		if diff != "" {
			return fail(exitError, "")
		}
		return nil
	}
	written, err := scaffold.Write(repoPath, targets)
	for _, rel := range written {
		fmt.Fprintf(a.stdout, "wrote %s\n", rel)
	}
	if err != nil {
		return err
	}
	for _, k := range skipped {
		fmt.Fprintf(a.stderr, "bmesh: the row lists no verify commands, so the %s kind was not written\n", k)
	}
	if len(written) == 0 {
		fmt.Fprintf(a.stdout, "%s is scaffolded\n", name)
	}
	return nil
}
