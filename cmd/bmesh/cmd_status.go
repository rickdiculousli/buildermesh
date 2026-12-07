package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// keepDone is how long a done lead stays in status without --all.
const keepDone = 24 * time.Hour

// maxShownSteps is how many open-step specs status prints inline before
// collapsing them to one summary line unless --all.
const maxShownSteps = 3

// statusBox is one box as status --json prints it: notes stay on box notes
// and repos is parsed rather than double-encoded JSON.
type statusBox struct {
	Name        string                     `json:"name"`
	Role        string                     `json:"role"`
	OS          string                     `json:"os"`
	Version     string                     `json:"version,omitempty"`
	Online      bool                       `json:"online"`
	LastSeen    time.Time                  `json:"last_seen"`
	T3ExpiresAt *time.Time                 `json:"t3_expires_at,omitempty"`
	Repos       map[string]boxd.RepoStatus `json:"repos,omitempty"`
}

// queuedBuildOut is one build.<box> job waiting to start.
type queuedBuildOut struct {
	ID     string `json:"id"`
	Repo   string `json:"repo"`
	SpecID int    `json:"spec_id"`
	Title  string `json:"title,omitempty"`
	Host   string `json:"host"`
	Family string `json:"family,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// statusOut is status as --json prints it.
type statusOut struct {
	NeedsYou  []string         `json:"needs_you"`
	Nodes     []store.Node     `json:"nodes"`
	Queued    []queuedBuildOut `json:"queued,omitempty"`
	Boxes     []statusBox      `json:"boxes"`
	Approvals []store.Approval `json:"approvals"`
	Uncloned  []string         `json:"uncloned"`
	Drift     []string         `json:"drift"`
	Steps     []string         `json:"steps"`
}

func (a *app) cmdStatus(args []string) error {
	fs := a.flags("status")
	all := fs.Bool("all", false, "list done nodes of any age and every open step")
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
	boxes, err := c.ListBoxes(ctx)
	if err != nil {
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
	out.Boxes = make([]statusBox, 0, len(boxes))
	for _, b := range boxes {
		if t := t3Line(b, now); t != "" {
			out.NeedsYou = append(out.NeedsYou, t)
		}
		var st map[string]boxd.RepoStatus
		json.Unmarshal([]byte(b.ReposJSON), &st)
		sb := statusBox{Name: b.Name, Role: b.Role, OS: b.OS, Version: b.Version, Online: b.Online, LastSeen: b.LastSeen, Repos: st}
		if !b.T3ExpiresAt.IsZero() {
			t := b.T3ExpiresAt
			sb.T3ExpiresAt = &t
		}
		out.Boxes = append(out.Boxes, sb)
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
	for _, b := range boxes {
		if b.Version != "" && b.Name != a.cfg.BoxName() && b.Version != buildVersion().String() && b.Online {
			out.Drift = append(out.Drift, fmt.Sprintf("%s runs %s, this box %s", b.Name, b.Version, buildVersion()))
		}
	}
	recs := boxd.ReadScaffoldRecords(stateDir())
	for _, name := range sortedKeys(recs) {
		switch r := recs[name]; {
		case r.Failed != "":
			out.Drift = append(out.Drift, fmt.Sprintf("scaffold of %s failed on %s: %s", name, a.cfg.BoxName(), cut(r.Failed, 120)))
		case r.Customized:
			out.Drift = append(out.Drift, fmt.Sprintf("%s's rules block is hand-customized, kept as it is (bmesh repo scaffold %s --check)", name, name))
		}
	}
	out.Queued, out.NeedsYou = a.queuedBuilds(ctx, c, boxes, out.Nodes, out.NeedsYou, now)
	out.Steps = a.openSteps(ctx, c, repos, boxes)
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
	if len(out.Nodes) > 0 || len(out.Queued) == 0 {
		printTrees(w, out.Nodes)
	}
	for _, q := range out.Queued {
		path := fmt.Sprintf("%s-%03d", gitwork.RepoToken(q.Repo), q.SpecID)
		extra := fmt.Sprintf(" (job %s", q.ID)
		if q.Family != "" {
			extra += ", family " + q.Family
		}
		extra += ")"
		fmt.Fprintf(w, "  %s queued on %s%s%s\n", path, q.Host, extra, prefixed(": ", cut(q.Reason, 100)))
	}
	fmt.Fprintln(w, "boxes:")
	ms := a.readMetrics(ctx)
	for _, b := range boxes {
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
	if len(out.Steps) <= maxShownSteps || *all {
		for _, l := range out.Steps {
			fmt.Fprintf(w, "steps: %s\n", l)
		}
	} else {
		var stepRepos []string
		seen := map[string]bool{}
		for _, l := range out.Steps {
			if repo, _, ok := strings.Cut(l, " "); ok && !seen[repo] {
				seen[repo] = true
				stepRepos = append(stepRepos, repo)
			}
		}
		fmt.Fprintf(w, "steps: %d specs with open steps (%s; bmesh status --all)\n", len(out.Steps), strings.Join(stepRepos, ", "))
	}
	return nil
}

// queuedBuilds collects queued build.<box> jobs across boxes and flags
// recent failed queued builds (not superseded by a live/done lead or newer
// queued job) under needs you.
func (a *app) queuedBuilds(ctx context.Context, c *hubclient.Client, boxes []store.Box, nodes []store.Node, needs []string, now time.Time) ([]queuedBuildOut, []string) {
	nodeLive := map[string]bool{}
	nodeDone := map[string]time.Time{}
	for _, n := range nodes {
		if n.Role != auth.RoleLead || n.SpecID <= 0 {
			continue
		}
		key := fmt.Sprintf("%s:%d", n.Repo, n.SpecID)
		if live(n.State) {
			nodeLive[key] = true
		} else if n.State == store.Done && n.UpdatedAt.After(nodeDone[key]) {
			nodeDone[key] = n.UpdatedAt
		}
	}
	var queued []queuedBuildOut
	queuedKeys := map[string]bool{}
	var failed []struct {
		box string
		job store.Job
		qb  boxd.QueuedBuild
	}
	for _, b := range boxes {
		jobs, err := c.ListJobs(ctx, store.JobFilter{
			Queue:    boxd.BuildQueue(b.Name),
			Statuses: []store.JobStatus{store.JobQueued, store.JobRunning, store.JobFail},
			Limit:    200,
		})
		if err != nil {
			continue
		}
		seenFail := map[string]bool{}
		for _, j := range jobs {
			qb, ok := boxd.ParseQueuedBuild(j)
			if !ok {
				continue
			}
			key := fmt.Sprintf("%s:%d", j.Repo, qb.SpecID)
			switch j.Status {
			case store.JobQueued, store.JobRunning:
				queuedKeys[key] = true
				queued = append(queued, queuedBuildOut{
					ID: j.ID, Repo: j.Repo, SpecID: qb.SpecID, Title: qb.Title,
					Host: b.Name, Family: qb.Family, Reason: qb.Reason,
				})
			case store.JobFail:
				if seenFail[key] || now.Sub(j.FinishedAt) > keepDone {
					continue
				}
				seenFail[key] = true
				failed = append(failed, struct {
					box string
					job store.Job
					qb  boxd.QueuedBuild
				}{box: b.Name, job: j, qb: qb})
			}
		}
	}
	sort.Slice(queued, func(i, j int) bool {
		if queued[i].Repo != queued[j].Repo {
			return queued[i].Repo < queued[j].Repo
		}
		return queued[i].SpecID < queued[j].SpecID
	})
	for _, f := range failed {
		key := fmt.Sprintf("%s:%d", f.job.Repo, f.qb.SpecID)
		if queuedKeys[key] || nodeLive[key] {
			continue
		}
		if t, ok := nodeDone[key]; ok && !t.Before(f.job.FinishedAt) {
			continue
		}
		path := fmt.Sprintf("%s-%03d", gitwork.RepoToken(f.job.Repo), f.qb.SpecID)
		needs = append(needs, fmt.Sprintf("queued build %s failed on %s (job %s): %s", path, f.box, f.job.ID, cut(strings.ReplaceAll(f.job.Output, "\n", " "), 120)))
	}
	return queued, needs
}

// openSteps is a line per landed spec with steps the operator has yet to
// tick, from each registry repo's main checkout on this box.
func (a *app) openSteps(ctx context.Context, c *hubclient.Client, repos []store.Repo, boxes []store.Box) []string {
	names := map[string]bool{}
	for _, b := range boxes {
		names[b.Name] = true
	}
	isBox := func(n string) bool { return names[n] }
	var out []string
	for _, r := range repos {
		dir := repoDir(r)
		if r.Mode == "dormant" || dir == "" {
			continue
		}
		specs, err := spec.ScanRef(dir, a.cfg.Spec.Glob, "main")
		if err != nil {
			continue
		}
		for _, s := range specs {
			steps, err := s.OperatorSteps(isBox)
			if err != nil || len(steps) == 0 || s.Status() != "done" {
				continue
			}
			ticks, err := c.ListSteps(ctx, r.Name, s.ID)
			if err != nil {
				continue
			}
			if n := spec.Open(spec.Ticked(steps, ticks)); n > 0 {
				out = append(out, fmt.Sprintf("%s %s %s: %d open (bmesh spec steps %s --repo %s)", r.Name, s.IDString(), cut(s.Title(), 60), n, s.IDString(), r.Name))
			}
		}
	}
	return out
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
	evs, _ := c.RecentEvents(ctx, path, "", 10)
	if a.json {
		return a.printJSON(map[string]any{"node": n, "unread": msgs, "children": kids, "events": evs})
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
	if len(evs) > 0 {
		fmt.Fprintln(a.stdout, "events:")
	}
	for _, e := range evs {
		fmt.Fprintf(a.stdout, "  %s %s by %s%s\n", e.At.UTC().Format(time.RFC3339), e.Kind, e.From, prefixed(": ", cut(strings.ReplaceAll(e.Text, "\n", " "), 100)))
	}
	return nil
}
