package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/brief"
	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/prune"
	"github.com/rickdiculousli/buildermesh/internal/session"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/usage"
)

func decodeB64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func (a *app) cmdNode(args []string) error {
	return a.sub("node", args, map[string]func([]string) error{
		"whoami": a.nodeWhoami, "event": a.nodeEvent, "send": a.nodeSend, "inbox": a.nodeInbox, "wait": a.nodeWait, "stop": a.nodeStop,
		"forget": a.nodeForget, "executor": a.nodeExecutor, "feedback": a.nodeFeedback, "context": a.cmdContext,
		"usage": a.nodeUsage, "setup": a.cmdSetup,
	})
}

func (a *app) nodeWhoami(args []string) error {
	if len(args) != 0 {
		return fail(exitUsage, "usage: bmesh node whoami")
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ln, _, err := a.localNode()
	if err != nil {
		return err
	}
	if ln.Path == "" {
		return errNoNode
	}
	a.self = ln.Path
	fmt.Fprintln(a.stdout, ln.Path)
	return nil
}

// eventStates is the state each event a node reports moves it to; ""
// keeps its state (a progress update).
var eventStates = map[string]store.State{
	"started": store.Working, "progress": "", "ask": store.Asking, "blocked": store.Blocked, "stopped": store.Stopped, "done": store.Done,
}

// nodeEvent reports one event about this node. A lead's done names the
// commit it landed on main.
func (a *app) nodeEvent(args []string) error {
	fs := a.flags("node event")
	text := fs.String("text", "", "what happened, in a line")
	commit := fs.String("commit", "", "done: the commit on main")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fail(exitUsage, "usage: bmesh node event started|progress|ask|blocked|stopped|done [--text T] [--commit SHA]")
	}
	ev := pos[0]
	to, ok := eventStates[ev]
	if !ok {
		return fail(exitUsage, "event %q: want started, progress, ask, blocked, stopped or done", ev)
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, ln, err := a.nodeHub()
	if err != nil {
		return err
	}
	n, err := c.GetNode(ctx, ln.Path)
	if err != nil {
		return err
	}
	if ev == "done" && n.Role == auth.RoleLead {
		if *commit == "" {
			return fail(exitUsage, "a lead's done names its landing: --commit SHA (land does it for you)")
		}
		sha, err := gitOut(ctx, ln.Worktree, "rev-parse", "--verify", "--end-of-options", *commit+"^{commit}")
		if err != nil {
			return fail(exitUsage, "--commit %s: %v", *commit, err)
		}
		row, err := a.repo(ctx, n.Repo)
		if err != nil {
			return err
		}
		if err := checkSpecDone(ctx, c, n, row, a.cfg.Spec.Glob, ln.Worktree, sha); err != nil {
			return err
		}
		*commit = sha
	}
	if ev == "started" && n.State == store.Working {
		to = ""
	}
	req := hub.EventRequest{State: to, Kind: ev, Text: *text}
	if *commit != "" {
		req.PayloadJSON = mustJSON(map[string]string{"commit": *commit})
	}
	if _, err := c.Emit(ctx, ln.Path, req); err != nil {
		if errors.Is(err, hubclient.ErrIllegalTransition) {
			return fail(exitRefused, "refused: %s is %s: %v", ln.Path, n.State, err)
		}
		return err
	}
	if ev == "started" && !strings.Contains(ln.Path, ".") {
		var harness, sid string
		if r, ok := session.Measure(os.Getenv); ok {
			if r.Main {
				harness, sid = r.Harness, r.ID
			}
		} else if h, id, ok := session.DetectMainSession(os.Getenv); ok {
			// A new session (e.g. Codex) may run `started` before writing its first usage record.
			harness, sid = h, id
		}
		if sid != "" {
			if n.Role == auth.RoleLead {
				if err := session.MarkLead(config.StateDir(), sid); err != nil {
					return err
				}
			}
			saved, found, err := localNodes().Load(ln.Path)
			if err != nil {
				return err
			}
			if found && (saved.Session != sid || saved.Harness != harness) {
				saved.Session = sid
				saved.Harness = harness
				if err := localNodes().Save(saved); err != nil {
					return err
				}
			}
		}
	}
	if ev == "done" && *commit != "" {
		fmt.Fprintf(a.stdout, "done %s %.8s\n", ln.Path, *commit)
		return nil
	}
	fmt.Fprintf(a.stdout, "%s %s\n", ev, ln.Path)
	return nil
}

func (a *app) nodeSend(args []string) error {
	pos, err := parse(a.flags("node send"), args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fail(exitUsage, "usage: bmesh node send <path> <text|->")
	}
	body := pos[1]
	if body == "-" {
		b, err := io.ReadAll(a.stdin)
		if err != nil {
			return err
		}
		body = string(b)
	}
	if strings.TrimSpace(body) == "" {
		return fail(exitUsage, "nothing to send")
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
	rep, err := c.Send(ctx, pos[0], hub.InboxRequest{Kind: "message", Body: body})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "sent %s #%d\n", pos[0], rep.ID)
	return nil
}

// nodeInbox prints this node's unread messages and marks them read
// (--peek leaves them); inbox: empty when none.
func (a *app) nodeInbox(args []string) error {
	fs := a.flags("node inbox")
	peek := fs.Bool("peek", false, "leave the messages unread")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, ln, err := a.nodeHub()
	if err != nil {
		return err
	}
	msgs, err := c.Inbox(ctx, ln.Path, true, 0)
	if err != nil {
		return err
	}
	if a.json {
		if err := a.printJSON(msgs); err != nil {
			return err
		}
	} else if len(msgs) == 0 {
		fmt.Fprintln(a.stdout, "inbox: empty")
	}
	for _, m := range msgs {
		if !a.json {
			fmt.Fprintf(a.stdout, "#%d %s from %s at %s:\n%s\n", m.ID, m.Kind, m.From, m.CreatedAt.UTC().Format(time.RFC3339), strings.TrimRight(m.Body, "\n"))
		}
		if !*peek {
			if err := c.MarkRead(ctx, ln.Path, m.ID); err != nil {
				return err
			}
		}
	}
	if n, err := c.GetNode(ctx, ln.Path); err == nil && n.HoldGate == "now" {
		fmt.Fprintf(a.stdout, "held now: %s; end your turn: bmesh release wakes you\n", n.HoldText)
	}
	return nil
}

// passLanded is how a lead's done names its landing.
const passLanded = "pass --commit the commit bmesh land printed as landed"

// checkSpecDone refuses a lead's done unless commit is on main, carries
// the Spec trailer of n's spec and a Verified trailer covering every
// required routine of row, every entry of which a box or the operator
// recorded for commit's tree (or, carried, for the diff commit landed), so
// a lead can't name main's head or drop a required check.
func checkSpecDone(ctx context.Context, rs spec.Results, n store.Node, row store.Repo, specGlob, dir, commit string) error {
	on, ref, err := spec.OnMain(ctx, dir, commit, true)
	if err != nil {
		return err
	}
	if !on {
		return fail(exitRefused, "refused: %.8s is not on %s; land it first (bmesh land)", commit, ref)
	}
	l, err := spec.ReadLanded(ctx, dir, commit)
	if err != nil {
		return err
	}
	if want := fmt.Sprintf("%03d", n.SpecID); l.Spec != want {
		if l.Spec == "" {
			return fail(exitRefused, "not done: %.8s has no Spec trailer; %s", commit, passLanded)
		}
		return fail(exitRefused, "not done: %.8s landed spec %s, not %s; %s", commit, l.Spec, want, passLanded)
	}
	if l.Verified == "" {
		return fail(exitRefused, "not done: %.8s has no Verified trailer; %s, which carries it", commit, passLanded)
	}
	entries, err := spec.ParseVerified(l.Verified)
	if err != nil {
		return fail(exitRefused, "not done: %.8s's Verified trailer: %v; %s", commit, err, passLanded)
	}
	tree, err := spec.Tree(dir, commit)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fail(exitRefused, "not done: verified is empty")
	}
	specSize := landedSize(ctx, dir, specGlob, commit, n.SpecID)
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		switch {
		case e.Behind():
			return fail(exitRefused, "not done: verified entry %s is at:%s, which bmesh land never writes; %s", e.Kind, e.At, passLanded)
		case !e.OK:
			return fail(exitRefused, "not done: verified has a failing entry %s; %s, whose entries all pass", e.Kind, passLanded)
		case e.Tree8 != tree[:8]:
			return fail(exitRefused, "not done: verified entry %s is for tree %s, %.8s's tree is %s; %s", e.Kind, e.Tree8, commit, tree[:8], passLanded)
		}
		ok, err := recorded(ctx, rs, n.Repo, dir, commit, tree, e)
		if err != nil {
			return err
		}
		if !ok {
			return fail(exitRefused, "not done: verified names %s, but no result a box or the operator recorded backs it at t:%s; %s", e.Kind, cmpOr(e.Carried, tree[:8]), passLanded)
		}
		seen[e.Kind] = true
	}
	for _, req := range jsonList(row.RoutinesJSON) {
		if req == reviewKind && (specSize == "XS" || specSize == "S") {
			continue
		}
		if !seen[req] {
			return fail(exitRefused, "not done: %.8s's Verified trailer is missing required routine %s; %s", commit, req, passLanded)
		}
	}
	if sizeRank[specSize] >= sizeRank["L"] && !seen[verifyFullKind] {
		if _, err := kind.LoadAt(dir, commit+"~1", verifyFullKind); err == nil {
			return fail(exitRefused, "not done: %.8s's Verified trailer is missing required routine %s; %s", commit, verifyFullKind, passLanded)
		}
	}
	return nil
}

// landedSize is the largest size spec id has at commit and at each
// first-parent commit back to the landing before it (a Verified trailer),
// so no commit of a landed branch shrinks it past review; at least M when a
// ledger doesn't read.
func landedSize(ctx context.Context, dir, glob, commit string, id int) string {
	revs, err := gitOut(ctx, dir, "rev-list", "--first-parent", "--max-count=100", "--end-of-options", commit)
	if err != nil {
		return "M"
	}
	size := ""
	for i, rev := range strings.Fields(revs) {
		size = maxSize(size, sizeAt(dir, glob, rev, id))
		if l, err := spec.ReadLanded(ctx, dir, rev); i > 0 && err == nil && l.Verified != "" {
			break
		}
	}
	return size
}

// recorded is whether a trusted result backs entry e of commit (at tree):
// one recorded for tree itself, or, carried, a model result recorded at
// e.Carried whose diff is one commit landed.
func recorded(ctx context.Context, rs spec.Results, repo, dir, commit, tree string, e spec.Entry) (bool, error) {
	trusted := func(r store.Result) bool {
		return store.TrustedRecorder(r.RecordedBy) && r.OK == e.OK && r.Model == e.Model
	}
	if e.Carried == "" {
		r, ok, err := rs.FindResult(ctx, e.Kind, tree, "")
		return ok && trusted(r), err
	}
	if e.Model == "" {
		return false, nil
	}
	revs, err := gitOut(ctx, dir, "rev-list", "--first-parent", "--max-count=100", "--end-of-options", commit+"~1")
	if err != nil {
		return false, nil
	}
	for _, base := range strings.Fields(revs) {
		patch, err := checkout.PatchID(ctx, dir, base, commit)
		if err != nil || patch == "" {
			return false, err
		}
		r, ok, err := rs.FindResultByPatch(ctx, e.Kind, repo, patch, e.Model)
		if err != nil {
			return false, err
		}
		if ok && trusted(r) && strings.HasPrefix(r.TreeHash, e.Carried) {
			return true, nil
		}
	}
	return false, nil
}

// boxCommand runs a stop or prune for node path on the box it runs on,
// through the hub, and prints the answer.
func (a *app) boxCommand(op, path string) error {
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	n, err := c.GetNode(ctx, path)
	if err != nil {
		return err
	}
	return a.dispatchTo(ctx, c, n.Host, boxd.RPCRequest{Op: op, Node: path}, time.Minute)
}

func (a *app) nodeStop(args []string) error {
	pos, err := parse(a.flags("node stop"), args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh node stop <path>"))
	}
	return a.boxCommand("stop", pos[0])
}

// nodeForget removes a settled (done, stopped or blocked) node's worktree
// and branch on the box it runs on and forgets it there and on the hub, so
// no worktree is left behind; a node with no box is deleted from the hub.
// An idle node may be a session starting: it is refused like a live one.
func (a *app) nodeForget(args []string) error {
	pos, err := parse(a.flags("node forget"), args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh node forget <path>"))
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
	n, err := c.GetNode(ctx, pos[0])
	if err != nil {
		return err
	}
	if live(n.State) {
		return fail(exitRefused, "refused: %s is %s; stop it first (bmesh node stop %s)", n.Path, n.State, n.Path)
	}
	if n.Host == "" {
		if err := c.DeleteNode(ctx, n.Path); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "forgot %s\n", n.Path)
		return nil
	}
	if err := a.boxCommand("prune", n.Path); err != nil {
		return err
	}
	if _, err := c.GetNode(ctx, n.Path); err == nil {
		return fail(exitRefused, "refused: %s's box kept it (above); settle its worktree there, then forget it again", n.Path)
	}
	return nil
}

func cmpErr(err, other error) error {
	if err != nil {
		return err
	}
	return other
}

func (a *app) nodeExecutor(args []string) error {
	return a.sub("node executor", args, map[string]func([]string) error{
		"new": a.executorNew, "list": a.executorList, "remove": a.executorRemove,
	})
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// executorNew makes a worktree on a new branch for an executor under this
// lead, registers it and prints its brief's header.
func (a *app) executorNew(args []string) error {
	fs := a.flags("node executor new")
	name := fs.String("name", "", "executor name ([a-z0-9-], unique under this node)")
	base := fs.String("base", "", "commit to branch from (default this node's HEAD)")
	model := fs.String("model", "", "model the executor runs on")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || !nameRE.MatchString(*name) {
		return fail(exitUsage, "usage: bmesh node executor new --name N [--base REF] [--model M] [--json]")
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, lead, err := a.nodeHub()
	if err != nil {
		return err
	}
	if lead.Worktree == "" {
		return fail(exitRefused, "refused: %s has no worktree on this box", lead.Path)
	}
	path := lead.Path + "." + *name
	branch := gitwork.RepoToken(lead.Path) + "-" + *name
	wt, err := filepath.Abs(filepath.Join(a.cfg.Expand(a.cfg.Runner.Worktrees), lead.Repo, path))
	if err != nil {
		return err
	}
	from := cmpOr(*base, "HEAD")
	sha, err := gitOut(ctx, lead.Worktree, "rev-parse", "--verify", from+"^{commit}")
	if err != nil {
		return fail(exitUsage, "--base %s: %v", from, err)
	}
	if err := gitwork.AddWorktree(ctx, lead.RepoPath, wt, branch, sha); err != nil {
		return err
	}
	undo := func() { gitwork.RemoveWorktree(context.WithoutCancel(ctx), lead.RepoPath, wt, branch, false) }
	if _, err := c.CreateNode(ctx, store.Node{Path: path, Role: auth.RoleExecutor, Branch: branch, Model: *model}); err != nil {
		undo()
		return err
	}
	ln := boxd.LocalNode{Path: path, Role: auth.RoleExecutor, Parent: lead.Path, Family: lead.Family, Repo: lead.Repo, RepoPath: lead.RepoPath,
		Worktree: wt, Branch: branch, TokenPath: filepath.Join(tokenDir(), path+".token"), CreatedAt: time.Now().UTC()}
	if err := localNodes().Save(ln); err != nil {
		return err
	}
	if a.json {
		return a.printJSON(map[string]string{"path": path, "branch": branch, "worktree": wt})
	}
	rc, _ := kind.LoadRepoConfig(wt)
	setupStep := ""
	if rc.Setup.Command != "" {
		setupStep = "`cd " + wt + " && bmesh node setup` (the repo's setup command, `" + rc.Setup.Command + "`), then "
	}
	on := "on the model the piece calls for"
	if *model != "" {
		on = "on `" + *model + "`"
	}
	start, resume := brief.ExecutorLead(a.cfg.Runner.Kind == "t3", on, *model)
	header, err := brief.Render("", "executor", map[string]string{"path": path, "worktree": wt, "branch": branch, "start": start, "resume": resume, "setup_step": setupStep})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s\n", strings.TrimRight(header, "\n"))
	return nil
}

func (a *app) executorList(args []string) error {
	if _, err := parse(a.flags("node executor list"), args); err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, lead, err := a.nodeHub()
	if err != nil {
		return err
	}
	nodes, err := c.ListNodes(ctx, store.NodeFilter{Parent: lead.Path})
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(nodes)
	}
	for _, n := range nodes {
		head := "-"
		if ln, ok, _ := localNodes().Load(n.Path); ok {
			if h, err := gitOut(ctx, ln.Worktree, "rev-parse", "--short", "HEAD"); err == nil {
				head = h
			}
		}
		fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\n", n.Path, n.State, n.Branch, head)
	}
	return nil
}

// executorRemove removes an executor's worktree and branch once merged
// into its lead's branch, and forgets it.
func (a *app) executorRemove(args []string) error {
	fs := a.flags("node executor remove")
	force := fs.Bool("force", false, "remove it unmerged")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh node executor remove <name> [--force]"))
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, lead, err := a.nodeHub()
	if err != nil {
		return err
	}
	path := lead.Path + "." + pos[0]
	ln, ok, err := localNodes().Load(path)
	if err != nil || !ok {
		return cmpErr(err, fail(exitUsage, "no executor %s on this box", path))
	}
	if *force {
		if err := gitwork.RemoveWorktree(ctx, ln.RepoPath, ln.Worktree, ln.Branch, false); err != nil {
			return err
		}
	} else {
		pn := func(l boxd.LocalNode) prune.Node {
			return prune.Node{Path: l.Path, Role: l.Role, Parent: l.Parent, Repo: l.Repo, RepoPath: l.RepoPath, Branch: l.Branch, Worktree: l.Worktree, Host: a.cfg.BoxName()}
		}
		lines, err := prune.RemoveNodeWorktree(ctx, pn(ln), []prune.Node{pn(lead)}, a.cfg.BoxName())
		if err != nil {
			return fail(exitRefused, "%v", err)
		}
		for _, l := range lines {
			fmt.Fprintln(a.stdout, l)
		}
	}
	if err := c.DeleteNode(ctx, path); err != nil && !errors.Is(err, hubclient.ErrNotFound) {
		return err
	}
	localNodes().Remove(path)
	fmt.Fprintf(a.stdout, "removed %s\n", path)
	return nil
}

func (a *app) nodeFeedback(args []string) error {
	return a.sub("node feedback", args, map[string]func([]string) error{
		"add": a.feedbackAdd, "list": a.feedbackList, "drain": a.feedbackDrain,
	})
}

// feedbackAdd records a lead's lesson for its build family's fixer.
func (a *app) feedbackAdd(args []string) error {
	fs := a.flags("node feedback add")
	where := fs.String("where", "", "the file or command it is about")
	fixed := fs.String("fixed", "", "the commit that already fixed it")
	pos, err := parse(fs, args)
	if err != nil || len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return cmpErr(err, fail(exitUsage, `usage: bmesh node feedback add "<text>" [--where W] [--fixed SHA]`))
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	c, ln, err := a.nodeHub()
	if err != nil {
		return err
	}
	n, err := c.GetNode(ctx, ln.Path)
	if err != nil {
		return err
	}
	f, err := c.AddFeedback(ctx, store.Feedback{Family: cmpOr(n.Family, n.Path), Repo: n.Repo, FromNode: ln.Path, SpecID: n.SpecID,
		Location: *where, FixedSHA: *fixed, Text: pos[0]})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "feedback #%d for %s\n", f.Seq, f.Family)
	return nil
}

func (a *app) feedbackList(args []string) error {
	pos, err := parse(a.flags("node feedback list"), args)
	if err != nil {
		return err
	}
	ctx, cancel := cmdCtx()
	defer cancel()
	if err := a.loadConfig(); err != nil {
		return err
	}
	c, err := a.hub()
	if err != nil {
		return err
	}
	family := ""
	if len(pos) > 0 {
		family = pos[0]
	} else if _, ln, err := a.nodeHub(); err == nil {
		family = cmpOr(ln.Family, ln.Path)
	}
	if family == "" {
		return fail(exitUsage, "usage: bmesh node feedback list <family>")
	}
	fb, err := c.ListFeedback(ctx, family, true)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(fb)
	}
	if len(fb) == 0 {
		fmt.Fprintf(a.stdout, "feedback: none pending for %s\n", family)
	}
	for _, f := range fb {
		fmt.Fprintf(a.stdout, "#%d %s (%s%s): %s\n", f.Seq, f.FromNode, f.Repo, prefixed(", ", f.Location), f.Text)
	}
	return nil
}

func (a *app) feedbackDrain(args []string) error {
	pos, err := parse(a.flags("node feedback drain"), args)
	if err != nil || len(pos) != 1 {
		return cmpErr(err, fail(exitUsage, "usage: bmesh node feedback drain <family>"))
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
	fb, err := c.DrainFeedback(ctx, pos[0])
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "drained %d from %s\n", len(fb), pos[0])
	return nil
}

// nodeUsage prints the token use every box recorded, per agent, most read
// first.
func (a *app) nodeUsage(args []string) error {
	fs := a.flags("node usage")
	since := fs.String("since", "24h", "how far back")
	repo := fs.String("repo", "", "one repo's agents")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	d, err := config.ParseDuration(*since)
	if err != nil {
		return fail(exitUsage, "--since: %v", err)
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
	rows, err := c.ListUsage(ctx, time.Now().Add(-d))
	if err != nil {
		return err
	}
	f := usage.Filter{Repo: *repo}
	if len(pos) > 0 {
		f.Agent = pos[0]
	}
	agents := usage.Summarize(rows, f)
	if a.json {
		return a.printJSON(agents)
	}
	if len(agents) == 0 {
		fmt.Fprintf(a.stdout, "usage: none in the last %s\n", *since)
	}
	for _, ag := range agents {
		fmt.Fprintf(a.stdout, "%s\t%s\t%s\tread %s\tout %s\t%s\n", usage.Short(ag.Agent), ag.Role, ag.Box, usage.Tokens(ag.Read()), usage.Tokens(ag.Out), strings.Join(ag.Models, ","))
	}
	return nil
}
