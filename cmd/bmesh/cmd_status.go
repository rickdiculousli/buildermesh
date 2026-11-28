package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// keepDone is how long a done lead stays in status without --all.
const keepDone = 24 * time.Hour

// statusOut is status as --json prints it.
type statusOut struct {
	NeedsYou  []string         `json:"needs_you"`
	Nodes     []store.Node     `json:"nodes"`
	Boxes     []store.Box      `json:"boxes"`
	Approvals []store.Approval `json:"approvals"`
	Uncloned  []string         `json:"uncloned"`
	Drift     []string         `json:"drift"`
}

func (a *app) cmdStatus(args []string) error {
	fs := a.flags("status")
	all := fs.Bool("all", false, "list done nodes of any age")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fail(exitUsage, "usage: bmesh status [path] [--all] [--json]")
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
	if len(pos) == 1 {
		return a.nodeStatus(pos[0])
	}
	now := time.Now()
	var out statusOut
	if out.Nodes, err = c.ListNodes(ctx, store.NodeFilter{}); err != nil {
		return err
	}
	if out.Boxes, err = c.ListBoxes(ctx); err != nil {
		return err
	}
	if out.Approvals, err = c.ListApprovals(ctx, "", store.ApprovalPending); err != nil {
		return err
	}
	repos, err := c.ListRepos(ctx)
	if err != nil {
		return err
	}
	for _, n := range out.Nodes {
		switch n.State {
		case store.Asking, store.Blocked, store.Silent, store.Held:
			if n.Role == auth.RoleLead || n.Role == auth.RoleEngineer || n.Role == auth.RoleFixer {
				out.NeedsYou = append(out.NeedsYou, fmt.Sprintf("%s %s: %s", n.Path, n.State, cut(n.StateText, 120)))
			}
		}
		if n.ReadyPhase == "refused" && live(n.State) {
			out.NeedsYou = append(out.NeedsYou, fmt.Sprintf("%s landing refused: %s", n.Path, cut(n.ReadyText, 120)))
		}
	}
	for _, ap := range out.Approvals {
		out.NeedsYou = append(out.NeedsYou, fmt.Sprintf("approval %s on %s: %s (bmesh box approve %s there)", ap.ID, ap.Box, ap.Summary, ap.ID))
	}
	for _, b := range out.Boxes {
		if t := t3Line(b, now); t != "" {
			out.NeedsYou = append(out.NeedsYou, t)
		}
		var st map[string]boxd.RepoStatus
		json.Unmarshal([]byte(b.ReposJSON), &st)
		for _, r := range repos {
			if r.Host == b.Name && r.Mode != "dormant" && st != nil {
				if s, ok := st[r.Name]; ok && !s.Cloned {
					out.Uncloned = append(out.Uncloned, fmt.Sprintf("%s on %s (its host)", r.Name, b.Name))
				}
			}
		}
	}
	if _, label, ok := plugin.Written(plugin.Dir(stateDir())); ok && label != buildVersion().String() {
		out.Drift = append(out.Drift, fmt.Sprintf("plugin on %s is %s, this binary %s: bmesh update --write-plugin", a.cfg.BoxName(), label, buildVersion()))
	}
	for _, b := range out.Boxes {
		if b.Version != "" && b.Name != a.cfg.BoxName() && b.Version != buildVersion().String() && b.Online {
			out.Drift = append(out.Drift, fmt.Sprintf("%s runs %s, this box %s", b.Name, b.Version, buildVersion()))
		}
	}
	if !*all {
		out.Nodes = recent(out.Nodes, now)
	}
	if a.json {
		return a.printJSON(out)
	}
	w := a.stdout
	if len(out.NeedsYou) > 0 {
		fmt.Fprintln(w, "needs you:")
		for _, l := range out.NeedsYou {
			fmt.Fprintf(w, "  %s\n", l)
		}
	}
	fmt.Fprintln(w, "leads:")
	printTrees(w, out.Nodes)
	fmt.Fprintln(w, "boxes:")
	ms := a.readMetrics(ctx)
	for _, b := range out.Boxes {
		state := "offline"
		if b.Online {
			state = "online"
		}
		fmt.Fprintf(w, "  %s (%s) %s, %s, %s\n", b.Name, b.Role, state, dash(b.Version), ms[b.Name])
	}
	for _, l := range out.Uncloned {
		fmt.Fprintf(w, "uncloned: %s\n", l)
	}
	for _, l := range out.Drift {
		fmt.Fprintf(w, "drift: %s\n", l)
	}
	return nil
}

// recent is nodes less the done ones settled longer than keepDone.
func recent(nodes []store.Node, now time.Time) []store.Node {
	var out []store.Node
	for _, n := range nodes {
		if n.State == store.Done && now.Sub(n.StateAt) > keepDone {
			continue
		}
		out = append(out, n)
	}
	return out
}

// printTrees prints the nodes grouped by repo, each child under its parent.
func printTrees(w interface{ Write([]byte) (int, error) }, nodes []store.Node) {
	kids := map[string][]store.Node{}
	byPath := map[string]bool{}
	for _, n := range nodes {
		byPath[n.Path] = true
	}
	var roots []store.Node
	for _, n := range nodes {
		if n.Parent != "" && byPath[n.Parent] {
			kids[n.Parent] = append(kids[n.Parent], n)
		} else {
			roots = append(roots, n)
		}
	}
	sort.Slice(roots, func(i, j int) bool {
		if roots[i].Repo != roots[j].Repo {
			return roots[i].Repo < roots[j].Repo
		}
		return roots[i].Path < roots[j].Path
	})
	if len(roots) == 0 {
		fmt.Fprintln(w, "  none")
	}
	var walk func(n store.Node, depth int)
	walk = func(n store.Node, depth int) {
		extra := ""
		if n.HoldGate != "" {
			extra += ", held at " + n.HoldGate
		}
		if n.ReadyPhase != "" {
			extra += ", landing " + n.ReadyPhase
		}
		fmt.Fprintf(w, "  %s%s %s on %s%s%s\n", strings.Repeat("  ", depth), n.Path, n.State, n.Host, extra, prefixed(": ", cut(n.StateText, 100)))
		for _, k := range kids[n.Path] {
			walk(k, depth+1)
		}
	}
	for _, r := range roots {
		walk(r, 0)
	}
}

// nodeStatus prints one node: its row, its unread inbox and its children.
func (a *app) nodeStatus(path string) error {
	ctx, cancel := cmdCtx()
	defer cancel()
	c, err := a.hub()
	if err != nil {
		return err
	}
	n, err := c.GetNode(ctx, path)
	if err != nil {
		return err
	}
	msgs, _ := c.Inbox(ctx, path, true, 20)
	kids, _ := c.ListNodes(ctx, store.NodeFilter{Parent: path})
	if a.json {
		return a.printJSON(map[string]any{"node": n, "unread": msgs, "children": kids})
	}
	fmt.Fprintf(a.stdout, "%s: %s (%s, %s ago)%s\n", n.Path, n.State, n.Role, time.Since(n.StateAt).Round(time.Second), prefixed(": ", n.StateText))
	fmt.Fprintf(a.stdout, "repo %s, spec %03d, host %s, branch %s, runner %s %s, model %s\n", dash(n.Repo), n.SpecID, n.Host, dash(n.Branch), dash(n.RunnerKind), dash(n.RunnerThread), dash(n.Model))
	if n.HoldGate != "" {
		fmt.Fprintf(a.stdout, "held at %s: %s\n", n.HoldGate, n.HoldText)
	}
	if n.ReadyPhase != "" {
		fmt.Fprintf(a.stdout, "landing %s%s\n", n.ReadyPhase, prefixed(": ", n.ReadyText))
	}
	fmt.Fprintf(a.stdout, "unread: %d\n", len(msgs))
	for _, m := range msgs {
		fmt.Fprintf(a.stdout, "  #%d %s from %s: %s\n", m.ID, m.Kind, m.From, cut(strings.ReplaceAll(m.Body, "\n", " "), 120))
	}
	for _, k := range kids {
		fmt.Fprintf(a.stdout, "child %s: %s%s\n", k.Path, k.State, prefixed(": ", k.StateText))
	}
	return nil
}
