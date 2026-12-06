package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/brief"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

const fixUsage = "usage: bmesh fix [--repo R] [--family F] [--model M] [--effort E]"

var fixerRE = regexp.MustCompile(`^(.*)-fix-(\d+)$`)

// cmdFix starts the fix lead on a repo's pending feedback: node and
// family <repo>-fix-<N>, role fixer, on the row's host (another box's
// through the hub), on [models] lead (or --model). Its brief is the embedded fix
// template, which carries the rulings. It refuses beside a live fixer of
// the repo, so the queue has one writer. The repo is --repo, else the one
// bmesh is built from, else this directory's.
func (a *app) cmdFix(args []string) error {
	fs := a.flags("fix")
	repoName := fs.String("repo", "", "the repo whose feedback the fixer rules on")
	family := fs.String("family", "", "the build family whose feedback it clears (default the repo's one family with feedback pending)")
	model := fs.String("model", "", "model the fixer runs on (default [models] lead)")
	effort := fs.String("effort", "", "the fixer's effort (default [models] lead_effort)")
	here := fs.Bool("here", false, "start it on this box, whatever the repo's host")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fail(exitUsage, fixUsage)
	}
	if err := checkEffort(*effort); err != nil {
		return err
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(a.baseCtx(), 10*time.Minute)
	defer cancel()
	c, err := a.boxHub()
	if err != nil {
		return err
	}
	a.hc = c
	if *repoName == "" {
		*repoName = a.ownRepo(ctx)
	}
	row, err := a.repoFlag(ctx, *repoName)
	if err != nil {
		return err
	}
	if row.Mode != "ship" {
		return fail(exitRefused, "refused: %s is %s; fixes are for ship repos only", row.Name, row.Mode)
	}
	if *family == "" {
		if *family, err = a.pendingFamily(ctx, row.Name); err != nil {
			return err
		}
	}
	if host := cmpOr(row.Host, a.cfg.BoxName()); host != a.cfg.BoxName() && !*here {
		b, _ := json.Marshal(rpcArgsT{Model: *model, Effort: *effort})
		return a.dispatchTo(ctx, c, host, boxd.RPCRequest{Op: "fix", Repo: row.Name, Family: *family, Args: b}, 2*time.Minute)
	}
	if a.cfg.Box.Role == auth.BoxSecure {
		return fail(exitRefused, "refused: %s is a secure box; a fixer never runs on one", a.cfg.BoxName())
	}
	if a.cfg.Box.Role == auth.BoxAdmin {
		if boxes, err := c.ListBoxes(ctx); err == nil && len(boxes) > 1 {
			return fail(exitRefused, "refused: %s is an admin box on a multi-box mesh; a fixer never runs on one", a.cfg.BoxName())
		}
	}
	nodes, err := c.ListNodes(ctx, store.NodeFilter{Repo: row.Name})
	if err != nil {
		return err
	}
	n := 0
	for _, x := range nodes {
		m := fixerRE.FindStringSubmatch(x.Path)
		if m == nil || m[1] != gitwork.RepoToken(row.Name) {
			continue
		}
		if x.Role == auth.RoleFixer && live(x.State) {
			return fail(exitRefused, "refused: fixer %s is %s; one fixer writes the queue", x.Path, x.State)
		}
		if k, _ := strconv.Atoi(m[2]); k > n {
			n = k
		}
	}
	repoPath := repoDir(row)
	if err := gitwork.LevelMain(ctx, repoPath); err != nil {
		return fail(exitRefused, "refused: %v", err)
	}
	if *model == "" {
		*model = cmpOr(a.cfg.Models.Lead, spec.Judges["neon"])
	}
	path := fmt.Sprintf("%s-fix-%d", gitwork.RepoToken(row.Name), n+1)
	values := brief.RowValues(configRepo(row), repoPath)
	values["node"], values["date"], values["plain_words"], values["rulings"] = path, time.Now().UTC().Format("2006-01-02"), brief.PlainWords, brief.Rulings
	text, err := brief.Render("", "fix", values) // the rulings are bmesh's: no repo overrides them
	if err != nil {
		return err
	}
	rc, err := kind.LoadRepoConfigAt(repoPath, "main")
	if err != nil {
		return err
	}
	text = brief.WithSetup(text, brief.SetupStep(rc.Setup.Command, ""))
	ss, err := a.startSession(ctx, c, sessionSpec{Path: path, Role: auth.RoleFixer, Family: *family, Repo: row, RepoPath: repoPath,
		Model: *model, Effort: cmpOr(*effort, a.cfg.Models.LeadEffort), Title: fmt.Sprintf("[fix] %s: feedback", row.Name), Brief: text})
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(map[string]string{"path": path, "thread": ss.Thread, "model": *model, "host": a.cfg.BoxName()})
	}
	fmt.Fprintf(a.stdout, "fix: %s started (thread %s, %s, on %s)\n", path, ss.Thread, *model, a.cfg.BoxName())
	return nil
}

// pendingFamily is the one build family of repo with feedback pending, the
// docket a fixer started with no --family clears.
func (a *app) pendingFamily(ctx context.Context, repo string) (string, error) {
	nodes, err := a.hc.ListNodes(ctx, store.NodeFilter{Repo: repo})
	if err != nil {
		return "", err
	}
	var fams []string
	for _, n := range nodes {
		if n.Role != auth.RoleLead || n.Family == "" || slices.Contains(fams, n.Family) {
			continue
		}
		fb, err := a.hc.ListFeedback(ctx, n.Family, true)
		if err != nil {
			return "", err
		}
		if len(fb) > 0 {
			fams = append(fams, n.Family)
		}
	}
	switch len(fams) {
	case 0:
		return "", fail(exitRefused, "refused: no build family of %s has feedback pending", repo)
	case 1:
		return fams[0], nil
	}
	slices.Sort(fams)
	return "", fail(exitRefused, "refused: families %s have feedback pending; pass --family", strings.Join(fams, ", "))
}

// ownRepo is the registry row whose checkout's go.mod declares the module
// this binary was built from, "" for none.
func (a *app) ownRepo(ctx context.Context) string {
	m := buildModule()
	if m == "" {
		return ""
	}
	rs, err := a.repos(ctx)
	if err != nil {
		return ""
	}
	for _, r := range rs {
		if modulePath(repoDir(r)+"/go.mod") == m {
			return r.Name
		}
	}
	return ""
}

func modulePath(goMod string) string { return config.ModulePath(goMod) }
