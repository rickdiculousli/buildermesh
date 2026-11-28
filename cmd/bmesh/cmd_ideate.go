package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/brief"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

const ideateUsage = "usage: bmesh ideate <repo> [--idea] [--model M] [--effort E] [--context <text|->] [--force]"

// proposedCap is how many proposed specs, none being built, a repo may
// hold before a round is refused without --force.
const proposedCap = 5

var roundRE = regexp.MustCompile(`^(.*)-round-(\d+)$`)

// roundThread is one thread a round starts: its child name, the part of
// the method it runs and the box it runs on.
type roundThread struct {
	child string
	part  brief.RoundPart
	host  string
}

// roundThreads are a round's threads: eng on the row's host running every
// part; with ux_host another box and surfaces listed, ux runs the UI/UX
// part there and eng the rest. An idea round is eng alone.
func roundThreads(row store.Repo, me string, idea bool) []roundThread {
	host := cmpOr(row.Host, me)
	switch {
	case idea:
		return []roundThread{{"eng", brief.RoundIdea, host}}
	case row.UXHost != "" && row.UXHost != host && len(jsonList(row.SurfacesJSON)) > 0:
		return []roundThread{{"eng", brief.RoundEng, host}, {"ux", brief.RoundUX, row.UXHost}}
	}
	return []roundThread{{"eng", brief.RoundAll, host}}
}

// childStarted is one round thread started.
type childStarted struct {
	Path     string `json:"path"`
	Thread   string `json:"thread"`
	Branch   string `json:"branch"`
	Worktree string `json:"worktree"`
	Host     string `json:"host"`
}

func (a *app) cmdIdeate(args []string) error {
	fs := a.flags("ideate")
	model := fs.String("model", "", "model the threads run on (default [models] proposer)")
	effort := fs.String("effort", "", "the threads' effort (default [models] proposer_effort)")
	focus := fs.String("context", "", "the operator's words for the round's briefs (- reads stdin)")
	force := fs.Bool("force", false, "start a round while another of the repo's is open, or five specs wait")
	idea := fs.Bool("idea", false, "one idea, the operator's, in --context: only the engineer starts, and writes its spec")
	here := fs.Bool("here", false, "start one thread on this box (a box command's form, with --child)")
	child := fs.String("child", "", "with --here: the thread, eng or ux")
	part := fs.String("part", "", "with --here: the part of the method it runs")
	round := fs.Int("round", 0, "with --here: the round number")
	nextID := fs.Int("next-id", 0, "with --here: its first spec id")
	wait := fs.Duration("wait", 2*time.Minute, "how long to wait for another box to start its thread")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fail(exitUsage, ideateUsage)
	}
	if err := checkEffort(*effort); err != nil {
		return err
	}
	if *focus, err = a.readWords(*focus); err != nil {
		return err
	}
	if *idea && *focus == "" {
		return fail(exitUsage, "--idea needs the idea itself in --context")
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	*model, *effort = cmpOr(*model, a.cfg.Models.Proposer), cmpOr(*effort, a.cfg.Models.ProposerEffort)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	c, err := a.boxHub()
	if err != nil {
		return err
	}
	a.hc = c
	row, err := a.repo(ctx, pos[0])
	if err != nil {
		return err
	}
	if row.Mode != "ship" {
		return fail(exitRefused, "refused: %s is %s; proposal rounds are for ship repos only", row.Name, row.Mode)
	}
	me := a.cfg.BoxName()
	if *here && *child != "" {
		if *round <= 0 || *nextID <= 0 || *child != "eng" && *child != "ux" {
			return fail(exitUsage, "--child needs eng or ux, --round N and --next-id N")
		}
		t := roundThread{*child, brief.RoundPart(*part), me}
		started, err := a.startChild(ctx, c, row, *round, t, *nextID, *model, *effort, *focus)
		if err != nil {
			return err
		}
		return a.printJSON(started)
	}
	threads := roundThreads(row, me, *idea)
	if !*here && threads[0].host != me && len(threads) == 1 {
		// One thread, on another box: that box runs the whole round.
		b, _ := json.Marshal(rpcArgsT{Model: *model, Effort: *effort, Context: *focus, Force: *force, Idea: *idea})
		return a.dispatchTo(ctx, c, threads[0].host, boxd.RPCRequest{Op: "ideate", Repo: row.Name, Args: b}, *wait)
	}
	repoPath := repoDir(row)
	if err := gitwork.LevelMain(ctx, repoPath); err != nil {
		return fail(exitRefused, "refused: %v", err)
	}
	specs, err := spec.ScanRef(repoPath, a.cfg.Spec.Glob, "main")
	if err != nil {
		return err
	}
	nodes, err := c.ListNodes(ctx, store.NodeFilter{Repo: row.Name})
	if err != nil {
		return err
	}
	if !*force {
		if err := roundRefusal(row, specs, nodes); err != nil {
			return err
		}
	}
	n := nextRound(nodes, row.Name)
	roundPath := fmt.Sprintf("%s-round-%d", gitwork.RepoToken(row.Name), n)
	var on []string
	for _, t := range threads {
		on = append(on, t.child+" on "+t.host)
	}
	text := fmt.Sprintf("round %d on %s: %s", n, row.Name, strings.Join(on, ", "))
	if _, err := c.CreateNode(ctx, store.Node{Path: roundPath, Role: auth.RoleRound, Repo: row.Name, Host: me, Model: *model, State: store.Idle}); err != nil {
		return err
	}
	if _, err := c.Emit(ctx, roundPath, hub.EventRequest{State: store.Working, Kind: "started", Text: text}); err != nil {
		return err
	}
	out := map[string]any{"path": roundPath, "round": n}
	var failed []string
	for _, t := range threads {
		first, err := c.ClaimSpecID(ctx, row.Name, idBlock(t.part), spec.NextID(specs))
		if err != nil {
			return fmt.Errorf("claim the %s thread's spec ids: %w", t.child, err)
		}
		var started any
		if t.host == me {
			started, err = a.startChild(ctx, c, row, n, t, first, *model, *effort, *focus)
		} else {
			b, _ := json.Marshal(rpcArgsT{Model: *model, Effort: *effort, Context: *focus, Idea: *idea, Round: n, NextID: first, Child: t.child, Part: string(t.part)})
			err = a.dispatchTo(ctx, c, t.host, boxd.RPCRequest{Op: "ideate", Repo: row.Name, Args: b}, *wait)
			started = "on " + t.host
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("the %s thread did not start: %v", t.child, err))
			continue
		}
		out[t.child] = started
	}
	if len(failed) > 0 {
		if len(failed) == len(threads) {
			c.Emit(ctx, roundPath, hub.EventRequest{State: store.Blocked, Kind: "blocked", Text: strings.Join(failed, "; ")})
		}
		return fmt.Errorf("round %s: %s", roundPath, strings.Join(failed, "; "))
	}
	return a.printJSON(out)
}

// roundRefusal refuses a round while proposedCap specs wait, or another
// round of the repo is still open.
func roundRefusal(row store.Repo, specs []*spec.Spec, nodes []store.Node) error {
	building := map[int]bool{}
	for _, n := range nodes {
		if n.Role == auth.RoleLead && live(n.State) {
			building[n.SpecID] = true
		}
	}
	var proposed []string
	for _, s := range specs {
		if s.Status() == "proposed" && !building[s.ID] {
			proposed = append(proposed, s.IDString())
		}
	}
	if len(proposed) >= proposedCap {
		return fail(exitRefused, "refused: %s has %d proposed specs waiting (%s); build or decline them first, or pass --force",
			row.Name, len(proposed), strings.Join(proposed, ", "))
	}
	for _, n := range nodes {
		if n.Role == auth.RoleRound && live(n.State) {
			return fail(exitRefused, "refused: %s is still open (%s); wait for it, or pass --force to start another", n.Path, n.State)
		}
	}
	return nil
}

// idBlock is how many spec ids a round claims for a thread running part.
func idBlock(part brief.RoundPart) int {
	switch part {
	case brief.RoundAll:
		return 6
	case brief.RoundIdea:
		return 3
	}
	return 5
}

// nextRound is one past the highest round number among the repo's nodes.
func nextRound(nodes []store.Node, repo string) int {
	n := 0
	for _, node := range nodes {
		if m := roundRE.FindStringSubmatch(node.Path); m != nil && m[1] == gitwork.RepoToken(repo) {
			if k, err := strconv.Atoi(m[2]); err == nil && k > n {
				n = k
			}
		}
	}
	return n + 1
}

// startChild makes thread t's worktree from main, renders its brief and
// starts it on this box.
func (a *app) startChild(ctx context.Context, c *hubclient.Client, row store.Repo, round int, t roundThread, nextID int, model, effort, focus string) (childStarted, error) {
	repoPath := repoDir(row)
	if err := gitwork.LevelMain(ctx, repoPath); err != nil {
		return childStarted{}, fail(exitRefused, "refused: %v", err)
	}
	roundPath := fmt.Sprintf("%s-round-%d", gitwork.RepoToken(row.Name), round)
	path := roundPath + "." + t.child
	branch := fmt.Sprintf("%s-round-%d-%s", gitwork.RepoToken(row.Name), round, t.child)
	wt, err := filepath.Abs(filepath.Join(a.cfg.Expand(a.cfg.Runner.Worktrees), row.Name, branch))
	if err != nil {
		return childStarted{}, err
	}
	if err := gitwork.AddWorktree(ctx, repoPath, wt, branch, "main"); err != nil {
		return childStarted{}, err
	}
	undo := func() { gitwork.RemoveWorktree(context.WithoutCancel(ctx), repoPath, wt, branch, false) }
	title := "engineer"
	if t.child == "ux" {
		title = "UI/UX"
	}
	idea := t.part == brief.RoundIdea
	values := brief.RowValues(configRepo(row), repoPath)
	thread, _ := uuid4()
	for k, v := range map[string]string{
		"node": path, "round": roundPath, "round_n": strconv.Itoa(round), "worktree": wt, "branch": branch,
		"thread_id": thread, "next_id": fmt.Sprintf("%03d", nextID), "date": time.Now().UTC().Format("2006-01-02"),
		"operator_context": operatorSection(focus, idea),
	} {
		values[k] = v
	}
	maps.Copy(values, brief.RoundValues(t.part, configRepo(row)))
	text, err := brief.Render(repoPath, "engineer", values)
	if err != nil {
		undo()
		return childStarted{}, err
	}
	rc, err := kind.LoadRepoConfig(wt)
	if err != nil {
		undo()
		return childStarted{}, err
	}
	text = brief.WithSetup(text, brief.SetupStep(rc.Setup.Command, wt))
	if section := values["operator_context"]; section != "" && !strings.Contains(text, section) {
		text = strings.TrimRight(text, "\n") + "\n\n" + strings.TrimRight(section, "\n") + "\n"
	}
	ss, err := a.startSession(ctx, c, sessionSpec{Path: path, Role: auth.RoleEngineer, Parent: roundPath, Repo: row, RepoPath: repoPath,
		Model: model, Effort: effort, Title: fmt.Sprintf("[ideate] %s round %d: %s", row.Name, round, title), Brief: text,
		Branch: branch, Worktree: wt})
	if err != nil {
		undo()
		return childStarted{}, err
	}
	return childStarted{Path: path, Thread: ss.Thread, Branch: branch, Worktree: wt, Host: a.cfg.BoxName()}, nil
}

// operatorSection is the brief's section for the operator's words: their
// focus for a round, or, for an idea round, the one idea to write up.
func operatorSection(focus string, idea bool) string {
	if idea {
		return brief.OperatorIdea(focus)
	}
	return brief.OperatorContext(focus)
}
