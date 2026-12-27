package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/brief"
	"github.com/rickdiculousli/buildermesh/internal/gitwork"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/runner"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

const buildUsage = "usage: bmesh build <repo> <NNN> [<NNN>...] [--model M] [--effort E] [--family F] [--hold land|now] [--context <text|->] [--force] | bmesh build --cancel <job-id>"

var familyNRE = regexp.MustCompile(`^(.*)-build-(\d+)$`)

// rpcArgsT is a box command's arguments as the hub carries them: the
// flags of the command it runs on the box.
type rpcArgsT struct {
	IDs     []int  `json:",omitempty"`
	Model   string `json:",omitempty"`
	Effort  string `json:",omitempty"`
	Family  string `json:",omitempty"`
	Hold    string `json:",omitempty"`
	Context string `json:",omitempty"`
	Force   bool   `json:",omitempty"`
	Idea    bool   `json:",omitempty"`
	// ideate's one thread on this box
	Round  int    `json:",omitempty"`
	NextID int    `json:",omitempty"`
	Child  string `json:",omitempty"`
	Part   string `json:",omitempty"`
}

// rpcArgs is req as this binary's own argv, every value a flag's.
func rpcArgs(req boxd.RPCRequest) ([]string, error) {
	var p rpcArgsT
	if len(req.Args) > 0 {
		if err := json.Unmarshal(req.Args, &p); err != nil {
			return nil, fmt.Errorf("box command args: %w", err)
		}
	}
	if req.Repo != "" && !auth.ValidRepoName(req.Repo) {
		return nil, fmt.Errorf("box command: repo %q", req.Repo)
	}
	args := []string{req.Op}
	if req.Op != "fix" {
		args = append(args, req.Repo)
	} else if req.Repo != "" {
		args = append(args, "--repo", req.Repo)
	}
	for _, id := range p.IDs {
		args = append(args, strconv.Itoa(id))
	}
	args = append(args, "--here")
	for flag, v := range map[string]string{"model": p.Model, "effort": p.Effort, "family": cmpOr(p.Family, req.Family), "hold": p.Hold,
		"context": p.Context, "child": p.Child, "part": p.Part} {
		if v != "" {
			args = append(args, "--"+flag+"="+v)
		}
	}
	if p.Round > 0 {
		args = append(args, "--round="+strconv.Itoa(p.Round), "--next-id="+strconv.Itoa(p.NextID))
	}
	if p.Force {
		args = append(args, "--force")
	}
	if p.Idea {
		args = append(args, "--idea")
	}
	return args, nil
}

// dispatchTo sends a box command to host through the hub and waits up to
// wait for its answer, which it prints; a box that doesn't answer in time
// leaves the command queued for it.
func (a *app) dispatchTo(ctx context.Context, c *hubclient.Client, host string, req boxd.RPCRequest, wait time.Duration) error {
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	j, err := c.Enqueue(ctx, store.Job{Queue: "box." + host, Repo: req.Repo, PayloadJSON: string(payload)})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stderr, "bmesh: %s on %s: job %s\n", req.Op, host, j.ID)
	deadline := time.Now().Add(wait)
	for {
		if j, err = c.GetJob(ctx, j.ID); err != nil {
			return err
		}
		switch j.Status {
		case store.JobOK:
			fmt.Fprintln(a.stdout, j.Output)
			return nil
		case store.JobFail, store.JobCancelled:
			return fail(exitRefused, "%s on %s: %s", req.Op, host, strings.TrimSpace(j.Output))
		}
		if time.Now().After(deadline) {
			return fail(exitTimeout, "%s on %s: job %s is %s; it runs when %s's daemon claims it (bmesh routine wait %s)", req.Op, host, j.ID, j.Status, host, j.ID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// buildStarted is one lead build started.
type buildStarted struct {
	Path     string   `json:"path"`
	Thread   string   `json:"thread"`
	Branch   string   `json:"branch"`
	Worktree string   `json:"worktree"`
	Model    string   `json:"model"`
	Spec     string   `json:"spec"`
	Family   string   `json:"family"`
	Hold     string   `json:"hold,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

func (a *app) cmdBuild(args []string) error {
	fs := a.flags("build")
	model := fs.String("model", "", "model the leads run on (default each spec's judge)")
	effort := fs.String("effort", "", "the leads' effort (default [models] lead_effort)")
	familyFlag := fs.String("family", "", "join this build family (default a fresh <repo>-build-<N>)")
	force := fs.Bool("force", false, "dispatch past another family still running and a red main")
	holdGate := fs.String("hold", "", "dispatch each lead held at this gate (land or now) until bmesh release")
	words := fs.String("context", "", "the operator's words for these leads' briefs (- reads stdin)")
	here := fs.Bool("here", false, "start the leads on this box, whatever the repo's host")
	wait := fs.Duration("wait", 2*time.Minute, "how long to wait for another box to start them")
	cancelID := fs.String("cancel", "", "cancel a queued build job by id")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if *cancelID != "" {
		if len(pos) != 0 {
			return fail(exitUsage, "usage: bmesh build --cancel <job-id>")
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
		j, err := c.GetJob(ctx, *cancelID)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(j.Queue, "build.") {
			return fail(exitRefused, "refused: job %s is on queue %s, not a queued build", j.ID, j.Queue)
		}
		if err := c.Cancel(ctx, *cancelID); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "build cancelled %s\n", *cancelID)
		return nil
	}
	if len(pos) < 2 {
		return fail(exitUsage, buildUsage)
	}
	var ids []int
	for _, p := range pos[1:] {
		n, err := strconv.Atoi(p)
		if err != nil {
			return fail(exitUsage, "spec id %q is not a number", p)
		}
		if !slices.Contains(ids, n) {
			ids = append(ids, n)
		}
	}
	slices.Sort(ids)
	if *holdGate != "" && *holdGate != "land" && *holdGate != "now" {
		return fail(exitUsage, "--hold %q: want land or now", *holdGate)
	}
	if err := checkEffort(*effort); err != nil {
		return err
	}
	if *familyFlag != "" && !auth.ValidNodePath(*familyFlag) {
		return fail(exitUsage, "--family %q is not a family name", *familyFlag)
	}
	if *words, err = a.readWords(*words); err != nil {
		return err
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(a.baseCtx(), 15*time.Minute)
	defer cancel()
	var c *hubclient.Client
	if inSession() {
		c, err = a.hub()
	} else {
		c, err = a.boxHub()
	}
	if err != nil {
		return err
	}
	a.hc = c
	row, err := a.repo(ctx, pos[0])
	if err != nil {
		return err
	}
	if row.Mode != "ship" {
		return fail(exitRefused, "refused: %s is %s; builds are for ship repos only", row.Name, row.Mode)
	}
	if host := cmpOr(row.Host, a.cfg.BoxName()); inSession() || (host != a.cfg.BoxName() && !*here) {
		b, _ := json.Marshal(rpcArgsT{IDs: ids, Model: *model, Effort: *effort, Family: *familyFlag, Hold: *holdGate, Context: *words, Force: *force})
		return a.dispatchTo(ctx, c, host, boxd.RPCRequest{Op: "build", Repo: row.Name, Family: *familyFlag, Args: b}, *wait)
	}
	repoPath := repoDir(row)
	if err := gitwork.LevelMain(ctx, repoPath); err != nil {
		return fail(exitRefused, "refused: %v", err)
	}
	specs, err := spec.ScanRef(repoPath, a.cfg.Spec.Glob, "main")
	if err != nil {
		return err
	}
	var picked []*spec.Spec
	for _, n := range ids {
		s, ok := spec.Find(specs, n)
		if !ok {
			return fail(exitError, "no spec %03d on main in %s", n, repoPath)
		}
		picked = append(picked, s)
	}
	nodes, err := c.ListNodes(ctx, store.NodeFilter{Repo: row.Name})
	if err != nil {
		return err
	}
	buildQueue := boxd.BuildQueue(a.cfg.BoxName())
	queuedJobs, err := c.ListJobs(ctx, store.JobFilter{
		Queue:    buildQueue,
		Repo:     row.Name,
		Statuses: []store.JobStatus{store.JobQueued, store.JobRunning},
	})
	if err != nil {
		return err
	}
	boxWorking := 0
	if a.cfg.Runner.MaxLeads > 0 {
		ls, err := c.ListNodes(ctx, store.NodeFilter{Host: a.cfg.BoxName(), Role: auth.RoleLead})
		if err != nil {
			return err
		}
		for _, l := range ls {
			if live(l.State) {
				boxWorking++
			}
		}
	}
	b := &batch{a: a, c: c, row: row, repoPath: repoPath, specs: specs, nodes: nodes, model: *model, effort: *effort, hold: *holdGate, words: *words}
	if b.family = *familyFlag; b.family == "" {
		b.family = nextFamily(nodes, queuedJobs, row.Name)
	}
	one := len(picked) == 1
	if one {
		if err := b.refusal(picked[0]); err != nil {
			return err
		}
	}
	note := a.stderr
	if hold, err := a.familyGate(ctx, c, row.Name, b.family, nodes, queuedJobs); err != nil {
		return err
	} else if hold != "" {
		if !*force {
			return fail(exitRefused, "held: %s (pass --force to build past it)", hold)
		}
		fmt.Fprintf(note, "--force: past %s\n", hold)
	}
	if err := a.verifyMain(ctx, c, row, repoPath, note, *force); err != nil {
		return err
	}
	queuedBySpec := map[int]store.Job{}
	for _, j := range queuedJobs {
		if j.Status != store.JobQueued {
			continue
		}
		if qb, ok := boxd.ParseQueuedBuild(j); ok {
			queuedBySpec[qb.SpecID] = j
		}
	}
	enqueueWait := func(s *spec.Spec, reason string) (string, string, error) {
		if existing, ok := queuedBySpec[s.ID]; ok {
			qb, _ := boxd.ParseQueuedBuild(existing)
			return existing.ID, fmt.Sprintf("already queued (job %s, family %s)", existing.ID, cmpOr(qb.Family, b.family)), nil
		}
		payload, err := json.Marshal(boxd.QueuedBuild{
			SpecID: s.ID, Title: s.Title(), Family: b.family,
			Model: b.model, Effort: b.effort, Hold: b.hold, Context: b.words,
			Force: *force, Reason: reason,
		})
		if err != nil {
			return "", "", err
		}
		j, err := c.Enqueue(ctx, store.Job{Queue: buildQueue, Repo: row.Name, PayloadJSON: string(payload)})
		if err != nil {
			return "", "", err
		}
		queuedBySpec[s.ID] = j
		return j.ID, fmt.Sprintf("job %s (%s, family %s)", j.ID, reason, b.family), nil
	}
	var out []buildLine
	for _, s := range picked {
		l := buildLine{ID: s.IDString(), Title: s.Title(), Family: b.family}
		if lead := b.lead(s); lead != nil && live(lead.State) {
			l.State, l.Reason = "building", fmt.Sprintf("%s (%s)", lead.Path, lead.State)
			out = append(out, l)
			continue
		}
		if err := b.refusal(s); err != nil {
			l.State, l.Reason = "not started", err.Error()
			out = append(out, l)
			continue
		}
		waitReason := ""
		switch {
		case len(spec.WaitsOn(s, specs)) > 0:
			waitReason = "waits on " + strings.Join(spec.WaitsOn(s, specs), ", ")
		case b.working() >= boxd.BuildSlots:
			waitReason = fmt.Sprintf("waits on %d leads working on %s", b.working(), row.Name)
		case a.cfg.Runner.MaxLeads > 0 && boxWorking >= a.cfg.Runner.MaxLeads:
			waitReason = fmt.Sprintf("waits on %d leads working on %s ([runner] max_leads)", boxWorking, a.cfg.BoxName())
		}
		if waitReason != "" {
			jid, why, err := enqueueWait(s, waitReason)
			if err != nil {
				if one {
					return err
				}
				l.State, l.Reason = "not started", err.Error()
			} else {
				l.State, l.Job, l.Reason = "queued", jid, why
			}
			out = append(out, l)
			continue
		}
		if started, err := b.start(ctx, s); err != nil {
			if one {
				return err
			}
			l.State, l.Reason = "not started", err.Error()
		} else {
			boxWorking++
			l.State, l.buildStarted = "started", &started
		}
		out = append(out, l)
	}
	if one && out[0].buildStarted != nil {
		return a.printJSON(out[0].buildStarted)
	}
	if a.json {
		return a.printJSON(out)
	}
	for _, l := range out {
		if l.State == "started" {
			fmt.Fprintf(a.stdout, "started %s %s: %s on %s (thread %s, family %s)\n", l.ID, l.Title, l.Path, l.Model, l.Thread, l.Family)
			continue
		}
		fmt.Fprintf(a.stdout, "%s %s %s: %s\n", l.State, l.ID, l.Title, l.Reason)
	}
	return nil
}

type buildLine struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Job    string `json:"job,omitempty"`
	Reason string `json:"reason,omitempty"`
	Family string `json:"family"`
	*buildStarted
}

// batch is one build: the repo, main's ledger, its nodes and what every
// lead it starts shares.
type batch struct {
	a                          *app
	c                          *hubclient.Client
	row                        store.Repo
	repoPath                   string
	specs                      []*spec.Spec
	nodes                      []store.Node
	model, effort, hold, words string
	family                     string
}

// lead is s's newest lead.
func (b *batch) lead(s *spec.Spec) *store.Node {
	var out *store.Node
	for i, n := range b.nodes {
		if n.Role == auth.RoleLead && n.SpecID == s.ID && (out == nil || n.CreatedAt.After(out.CreatedAt)) {
			out = &b.nodes[i]
		}
	}
	return out
}

func live(s store.State) bool { return s != store.Done && s != store.Blocked && s != store.Stopped }

// working counts the repo's live leads.
func (b *batch) working() int {
	n := 0
	for _, x := range b.nodes {
		if x.Role == auth.RoleLead && live(x.State) {
			n++
		}
	}
	return n
}

// refusal is why spec s is not built: done, declined, unaccepted under a
// fixer family, its newest lead live, or no model.
func (b *batch) refusal(s *spec.Spec) error {
	switch s.Status() {
	case "done":
		return fail(exitRefused, "refused: spec %s is done", s.IDString())
	case "rejected":
		return fail(exitRefused, "refused: spec %s was declined%s", s.IDString(), prefixed(": ", s.Fields["reason"]))
	}
	if b.family != "" && s.Status() != "accepted" && slices.ContainsFunc(b.nodes, func(n store.Node) bool {
		return n.Path == b.family && n.Role == auth.RoleFixer
	}) {
		return fail(exitRefused, "refused: spec %s is %s; a fixer builds only accepted specs", s.IDString(), s.Status())
	}
	if l := b.lead(s); l != nil && live(l.State) {
		return fail(exitRefused, "refused: spec %s is building: %s (%s)", s.IDString(), l.Path, l.State)
	}
	_, err := b.modelFor(s)
	return err
}

func prefixed(p, s string) string {
	if s == "" {
		return ""
	}
	return p + s
}

func (b *batch) modelFor(s *spec.Spec) (string, error) {
	if b.model != "" {
		return b.model, nil
	}
	m, err := spec.ModelFor(s)
	if err != nil {
		if b.a.cfg.Models.Lead != "" {
			return b.a.cfg.Models.Lead, nil
		}
		return "", fail(exitRefused, "refused: spec %s has no judge; pass --model", s.IDString())
	}
	return m, nil
}

// start renders s's build brief and starts its lead.
func (b *batch) start(ctx context.Context, s *spec.Spec) (buildStarted, error) {
	model, err := b.modelFor(s)
	if err != nil {
		return buildStarted{}, err
	}
	p := gitwork.RepoToken(b.row.Name) + "-" + s.IDString()
	values := brief.BuildValues(configRepo(b.row), b.repoPath, s.Text, s.Path, s.IDString(), p, time.Now().UTC().Format("2006-01-02"))
	values["operator_words"] = brief.OperatorWords(b.words)
	if ownModuleRepo(b.repoPath) {
		values["upgrading"] = brief.UpgradingBullet
	}
	text, err := brief.Render(b.repoPath, "build", values)
	if err != nil {
		return buildStarted{}, err
	}
	rc, err := kind.LoadRepoConfigAt(b.repoPath, "main")
	if err != nil {
		return buildStarted{}, err
	}
	text = brief.WithSetup(text, brief.SetupStep(rc.Setup.Command, ""))
	if b.a.cfg.Runner.Kind == "t3" {
		text = strings.TrimRight(text, "\n") + "\n" + brief.T3WaitNote(p) + "\n"
	}
	if section := values["operator_words"]; section != "" && !strings.Contains(text, section) {
		text = strings.TrimRight(text, "\n") + "\n\n" + strings.TrimRight(section, "\n") + "\n"
	}
	ss, err := b.a.startSession(ctx, b.c, sessionSpec{Path: p, Role: auth.RoleLead, Family: b.family, Repo: b.row, RepoPath: b.repoPath,
		SpecID: s.ID, Model: model, Effort: cmpOr(b.effort, b.a.cfg.Models.LeadEffort), Brief: text, Hold: b.hold,
		Title: fmt.Sprintf("[build] %s %s: %s", b.row.Name, s.IDString(), s.Title())})
	if err != nil {
		return buildStarted{}, err
	}
	b.nodes = append(b.nodes, store.Node{Path: p, Role: auth.RoleLead, SpecID: s.ID, State: store.Idle, CreatedAt: time.Now()})
	return buildStarted{Path: p, Thread: ss.Thread, Branch: ss.Branch, Worktree: ss.Worktree, Model: model, Spec: s.IDString(),
		Family: b.family, Hold: b.hold, Warnings: spec.CommandClashes(s, b.specs, nil)}, nil
}

// nextFamily is <repo>-build-<N>, one past the highest family of that
// shape among the repo's nodes and queued builds.
func nextFamily(nodes []store.Node, queued []store.Job, repo string) string {
	base, n := gitwork.RepoToken(repo), 0
	bump := func(fam string) {
		if m := familyNRE.FindStringSubmatch(fam); m != nil && m[1] == base {
			if k, err := strconv.Atoi(m[2]); err == nil && k > n {
				n = k
			}
		}
	}
	for _, x := range nodes {
		bump(x.Family)
	}
	for _, j := range queued {
		if qb, ok := boxd.ParseQueuedBuild(j); ok {
			bump(qb.Family)
		}
	}
	return fmt.Sprintf("%s-build-%d", base, n+1)
}

// familyGate is the build family gate: another family of the repo whose
// leads still run, whose builds are still queued, or whose feedback is
// still pending for its fixer; "" when there is none. A fixer's own build
// (family the fixer's path) passes the family it clears, whose feedback it
// drains only at its end.
func (a *app) familyGate(ctx context.Context, c *hubclient.Client, repo, family string, nodes []store.Node, queued []store.Job) (string, error) {
	cleared := map[string]bool{}
	for _, n := range nodes {
		if family != "" && n.Path == family && n.Role == auth.RoleFixer {
			cleared[n.Family] = true
		}
	}
	seen := map[string]bool{}
	for _, n := range nodes {
		if n.Family == "" || n.Family == family || n.Role != auth.RoleLead || cleared[n.Family] || seen[n.Family] {
			continue
		}
		seen[n.Family] = true
		if live(n.State) {
			return fmt.Sprintf("family %s still runs %s (%s)", n.Family, n.Path, n.State), nil
		}
		fb, err := c.ListFeedback(ctx, n.Family, true)
		if err != nil {
			return "", err
		}
		if len(fb) > 0 {
			return fmt.Sprintf("family %s has %d feedback pending for its fixer", n.Family, len(fb)), nil
		}
	}
	counts := map[string]int{}
	for _, j := range queued {
		qb, ok := boxd.ParseQueuedBuild(j)
		if !ok || qb.Family == "" || qb.Family == family || cleared[qb.Family] {
			continue
		}
		counts[qb.Family]++
	}
	var fams []string
	for fam := range counts {
		fams = append(fams, fam)
	}
	slices.Sort(fams)
	for _, fam := range fams {
		return fmt.Sprintf("family %s has %d queued build(s)", fam, counts[fam]), nil
	}
	return "", nil
}

// sessionSpec is a session to start on this box.
type sessionSpec struct {
	Path, Role, Parent, Family string
	Repo                       store.Repo
	RepoPath                   string
	SpecID                     int
	Model, Effort, Title       string
	Brief                      string // the rendered brief
	Branch, Worktree           string // a worktree made for it; "" lets the runner make one
	Hold                       string // a lead hold at dispatch: land | now
}

// sessionStarted is the session a runner started.
type sessionStarted struct{ Thread, Branch, Worktree string }

// startSession starts s through this box's runner, registers its node on
// the hub, records it as this box's (local-nodes) and mints its node
// token. A done, blocked or stopped node at the path is replaced.
func (a *app) startSession(ctx context.Context, c *hubclient.Client, s sessionSpec) (sessionStarted, error) {
	if !auth.ValidNodePath(s.Path) {
		return sessionStarted{}, fail(exitUsage, "%q is not a node path", s.Path)
	}
	if max := a.cfg.Runner.MaxLeads; max > 0 && s.Role == auth.RoleLead {
		ls, err := c.ListNodes(ctx, store.NodeFilter{Host: a.cfg.BoxName(), Role: auth.RoleLead})
		if err != nil {
			return sessionStarted{}, err
		}
		n := 0
		for _, l := range ls {
			if live(l.State) {
				n++
			}
		}
		if n >= max {
			return sessionStarted{}, fail(exitRefused, "refused: %d leads already working on %s ([runner] max_leads)", n, a.cfg.BoxName())
		}
	}
	if old, err := c.GetNode(ctx, s.Path); err == nil {
		if live(old.State) {
			return sessionStarted{}, fail(exitRefused, "refused: node %s is taken (%s)", s.Path, old.State)
		}
		if err := c.DeleteNode(ctx, s.Path); err != nil {
			return sessionStarted{}, err
		}
	} else if !errors.Is(err, hubclient.ErrNotFound) {
		return sessionStarted{}, err
	}
	r, err := runner.New(a.cfg)
	if err != nil {
		return sessionStarted{}, err
	}
	if err := runner.Preflight(ctx, r); err != nil {
		var se *runner.SignInError
		if errors.As(err, &se) {
			return sessionStarted{}, fail(exitRefused, "%s", se.Msg)
		}
		return sessionStarted{}, err
	}
	thread, err := uuid4()
	if err != nil {
		return sessionStarted{}, err
	}
	briefPath, err := writeBrief(s.Path, s.Brief)
	if err != nil {
		return sessionStarted{}, err
	}
	n := store.Node{Path: s.Path, Role: s.Role, Parent: s.Parent, Family: s.Family, Repo: s.Repo.Name, SpecID: s.SpecID,
		Host: a.cfg.BoxName(), Branch: s.Branch, RunnerKind: a.cfg.Runner.Kind, Model: s.Model, State: store.Idle}
	if s.Hold != "" {
		n.HoldGate, n.HoldText = s.Hold, "held at dispatch (--hold "+s.Hold+")"
	}
	if _, err := c.CreateNode(ctx, n); err != nil {
		return sessionStarted{}, err
	}
	tokenPath := filepath.Join(tokenDir(), s.Path+".token")
	tok, err := a.mintToken(s.Path, s.Role, tokenPath)
	if err != nil {
		c.DeleteNode(context.WithoutCancel(ctx), s.Path)
		return sessionStarted{}, err
	}
	// The session speaks as its node, and its bmesh reads this one's config.
	cfgFile, err := filepath.Abs(a.configFile())
	if err != nil {
		return sessionStarted{}, err
	}
	started, err := r.Start(context.WithoutCancel(ctx), runner.StartSpec{RepoPath: s.RepoPath, Model: s.Model, Effort: s.Effort,
		Title: s.Title, BriefPath: briefPath, ThreadID: thread, Branch: s.Branch, Worktree: s.Worktree,
		Env: []string{"BMESH_NODE=" + s.Path, "BMESH_TOKEN=" + tok, "BMESH_CONFIG=" + cfgFile}})
	if err != nil {
		c.DeleteNode(context.WithoutCancel(ctx), s.Path)
		var se *runner.SignInError
		if errors.As(err, &se) {
			return sessionStarted{}, fail(exitRefused, "%s", se.Msg)
		}
		return sessionStarted{}, fmt.Errorf("runner start (thread id %s): %w", thread, err)
	}
	ln := boxd.LocalNode{Path: s.Path, Role: s.Role, Parent: s.Parent, Family: s.Family, Repo: s.Repo.Name, RepoPath: s.RepoPath,
		Worktree: cmpOr(started.Worktree, s.Worktree), Branch: cmpOr(started.Branch, s.Branch), RunnerKind: a.cfg.Runner.Kind,
		RunnerThread: started.Thread, TokenPath: tokenPath, CreatedAt: time.Now().UTC()}
	if err := localNodes().Save(ln); err != nil {
		return sessionStarted{}, fmt.Errorf("thread %s started but recording it failed: %w", started.Thread, err)
	}
	if _, err := c.UpdateNode(ctx, s.Path, store.NodeUpdate{Branch: &ln.Branch, RunnerThread: &ln.RunnerThread}); err != nil {
		return sessionStarted{}, fmt.Errorf("thread %s started (worktree %s) but registering it failed: %w", started.Thread, ln.Worktree, err)
	}
	return sessionStarted{Thread: started.Thread, Branch: ln.Branch, Worktree: ln.Worktree}, nil
}

// writeBrief writes the rendered brief of the node at path where it stays
// for reading (brief.CachePath).
func writeBrief(path, text string) (string, error) {
	p, err := brief.CachePath(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	return p, os.WriteFile(p, []byte(text), 0o600)
}

func checkEffort(e string) error {
	if e != "" && !slices.Contains([]string{"low", "medium", "high", "xhigh", "max"}, e) {
		return fail(exitUsage, "--effort %q: want low, medium, high, xhigh or max", e)
	}
	return nil
}

// ownModuleRepo is whether repoPath is the module this binary was built
// from.
func ownModuleRepo(repoPath string) bool {
	m := buildModule()
	return m != "" && modulePath(filepath.Join(repoPath, "go.mod")) == m
}
