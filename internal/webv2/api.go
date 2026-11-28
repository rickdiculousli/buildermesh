package webv2

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

const (
	t3Warn      = 7 * 24 * time.Hour // a T3 sign-in this close to expiry needs you
	sampleFresh = 10 * time.Minute   // a box's metrics older than this don't show
	recentJobs  = 20
	detailRows  = 50
)

// nodeJSON is a node as the console shows it; times are unix seconds.
type nodeJSON struct {
	Path       string     `json:"path"`
	Role       string     `json:"role"`
	Parent     string     `json:"parent,omitempty"`
	Repo       string     `json:"repo"`
	SpecID     int        `json:"spec_id,omitempty"`
	Host       string     `json:"host"`
	Branch     string     `json:"branch,omitempty"`
	Model      string     `json:"model,omitempty"`
	State      string     `json:"state"`
	StateText  string     `json:"state_text,omitempty"`
	StateAt    int64      `json:"state_at"`
	HoldGate   string     `json:"hold_gate,omitempty"`
	HoldText   string     `json:"hold_text,omitempty"`
	ReadyPhase string     `json:"ready_phase,omitempty"`
	ReadyText  string     `json:"ready_text,omitempty"`
	UpdatedAt  int64      `json:"updated_at"`
	T3URL      string     `json:"t3_url,omitempty"`
	Executors  []nodeJSON `json:"executors,omitempty"`
}

// need is one thing waiting on the operator.
type need struct {
	Kind    string `json:"kind"` // asking | blocked | silent | approval | t3_expiring | t3_expired | offline
	Title   string `json:"title"`
	Text    string `json:"text,omitempty"`
	Path    string `json:"path,omitempty"`
	Box     string `json:"box,omitempty"`
	Command string `json:"command,omitempty"`
	At      int64  `json:"at"`
}

type boxJSON struct {
	Name      string   `json:"name"`
	Role      string   `json:"role"`
	OS        string   `json:"os"`
	Version   string   `json:"version"`
	Online    bool     `json:"online"`
	LastSeen  int64    `json:"last_seen"`
	T3Expires int64    `json:"t3_expires_at,omitempty"`
	CPUPct    *float64 `json:"cpu_pct"`
	MemPct    *float64 `json:"mem_pct"`
	DiskPct   *float64 `json:"disk_pct"`
}

type repoLeads struct {
	Repo  string     `json:"repo"`
	Leads []nodeJSON `json:"leads"`
}

type jobJSON struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Repo      string `json:"repo"`
	Commit    string `json:"commit,omitempty"`
	Requester string `json:"requester"`
	Status    string `json:"status"`
	ClaimedBy string `json:"claimed_by,omitempty"`
	CreatedAt int64  `json:"created_at"`
	Finished  int64  `json:"finished_at,omitempty"`
	Seconds   int64  `json:"seconds,omitempty"` // queued to finished
}

type overviewJSON struct {
	Now      int64       `json:"now"`
	NeedsYou []need      `json:"needs_you"`
	Boxes    []boxJSON   `json:"boxes"`
	Leads    []repoLeads `json:"leads"`
	Routines struct {
		Active []jobJSON `json:"active"`
		Recent []jobJSON `json:"recent"`
	} `json:"routines"`
	Specs []specJSON `json:"specs"`
}

func live(n store.Node) bool { return n.State != store.Done && n.State != store.Stopped }

func (c *console) nodeJSON(n store.Node, kids map[string][]store.Node) nodeJSON {
	j := nodeJSON{Path: n.Path, Role: n.Role, Parent: n.Parent, Repo: n.Repo, SpecID: n.SpecID, Host: n.Host, Branch: n.Branch,
		Model: n.Model, State: string(n.State), StateText: n.StateText, StateAt: n.StateAt.Unix(), HoldGate: n.HoldGate,
		HoldText: n.HoldText, ReadyPhase: n.ReadyPhase, ReadyText: n.ReadyText, UpdatedAt: n.UpdatedAt.Unix()}
	if c.opts.ThreadURL != nil {
		if u := c.opts.ThreadURL(n); strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
			j.T3URL = u
		}
	}
	for _, k := range kids[n.Path] {
		j.Executors = append(j.Executors, c.nodeJSON(k, kids))
	}
	return j
}

func children(nodes []store.Node) map[string][]store.Node {
	kids := map[string][]store.Node{}
	for _, n := range nodes {
		if n.Parent != "" {
			kids[n.Parent] = append(kids[n.Parent], n)
		}
	}
	return kids
}

func pct(used, total int64) *float64 {
	if total <= 0 {
		return nil
	}
	v := float64(used) * 100 / float64(total)
	return &v
}

func jobOf(j store.Job) jobJSON {
	kind, _ := strings.CutPrefix(j.Queue, "routine.")
	out := jobJSON{ID: j.ID, Kind: kind, Repo: j.Repo, Commit: j.CommitSHA, Requester: j.Requester, Status: string(j.Status),
		ClaimedBy: j.ClaimedBy, CreatedAt: j.CreatedAt.Unix()}
	if !j.FinishedAt.IsZero() {
		out.Finished, out.Seconds = j.FinishedAt.Unix(), int64(j.FinishedAt.Sub(j.CreatedAt).Seconds())
	}
	return out
}

func (c *console) overview(r *http.Request) (any, error) {
	ctx, now := r.Context(), c.now()
	out := overviewJSON{Now: now.Unix(), NeedsYou: []need{}, Boxes: []boxJSON{}, Leads: []repoLeads{}, Specs: []specJSON{}}
	out.Routines.Active, out.Routines.Recent = []jobJSON{}, []jobJSON{}

	nodes, err := c.st.ListNodes(ctx, store.NodeFilter{})
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		switch n.State {
		case store.Asking, store.Blocked, store.Silent:
			out.NeedsYou = append(out.NeedsYou, need{Kind: string(n.State), Title: n.Path, Text: n.StateText, Path: n.Path, Box: n.Host, At: n.StateAt.Unix()})
		}
	}
	approvals, err := c.st.ListApprovals(ctx, "", store.ApprovalPending)
	if err != nil {
		return nil, err
	}
	for _, a := range approvals {
		out.NeedsYou = append(out.NeedsYou, need{Kind: "approval", Title: a.Kind + " " + a.Target, Text: a.Summary, Box: a.Box,
			Command: "bmesh box approve " + a.ID, At: a.CreatedAt.Unix()})
	}

	boxes, err := c.st.ListBoxes(ctx)
	if err != nil {
		return nil, err
	}
	for _, b := range boxes {
		bj := boxJSON{Name: b.Name, Role: b.Role, OS: b.OS, Version: b.Version, Online: b.Online, LastSeen: b.LastSeen.Unix()}
		ms, err := c.st.ListBoxMetrics(ctx, b.Name, now.Add(-sampleFresh))
		if err != nil {
			return nil, err
		}
		if len(ms) > 0 {
			m := ms[len(ms)-1]
			cpu := m.CPUPct
			bj.CPUPct, bj.MemPct, bj.DiskPct = &cpu, pct(m.MemUsedBytes, m.MemTotalBytes), pct(m.DiskUsedBytes, m.DiskTotalBytes)
		}
		if !b.Online {
			out.NeedsYou = append(out.NeedsYou, need{Kind: "offline", Title: b.Name + " is offline", Box: b.Name, At: b.LastSeen.Unix()})
		}
		if !b.T3ExpiresAt.IsZero() {
			bj.T3Expires = b.T3ExpiresAt.Unix()
			if left := b.T3ExpiresAt.Sub(now); left <= 0 {
				out.NeedsYou = append(out.NeedsYou, need{Kind: "t3_expired", Title: b.Name + ": T3 sign-in expired", Box: b.Name, At: bj.T3Expires})
			} else if left < t3Warn {
				out.NeedsYou = append(out.NeedsYou, need{Kind: "t3_expiring", Title: b.Name + ": T3 sign-in expires soon", Box: b.Name, At: bj.T3Expires})
			}
		}
		out.Boxes = append(out.Boxes, bj)
	}

	kids, byRepo := children(nodes), map[string]int{}
	for _, n := range nodes {
		if n.Parent != "" || !live(n) {
			continue
		}
		i, ok := byRepo[n.Repo]
		if !ok {
			i, byRepo[n.Repo] = len(out.Leads), len(out.Leads)
			out.Leads = append(out.Leads, repoLeads{Repo: n.Repo})
		}
		out.Leads[i].Leads = append(out.Leads[i].Leads, c.nodeJSON(n, kids))
	}
	slices.SortFunc(out.Leads, func(a, b repoLeads) int { return strings.Compare(a.Repo, b.Repo) })

	active, err := c.st.ListJobs(ctx, store.JobFilter{Statuses: []store.JobStatus{store.JobQueued, store.JobRunning}})
	if err != nil {
		return nil, err
	}
	for _, j := range active {
		if strings.HasPrefix(j.Queue, "routine.") {
			out.Routines.Active = append(out.Routines.Active, jobOf(j))
		}
	}
	// shortcut: the recent list is drawn from the newest 500 finished jobs of
	// any queue; filter by queue in the store if box jobs ever crowd it out.
	done, err := c.st.ListJobs(ctx, store.JobFilter{Statuses: []store.JobStatus{store.JobOK, store.JobFail, store.JobCancelled}, Limit: 500})
	if err != nil {
		return nil, err
	}
	for _, j := range done {
		if strings.HasPrefix(j.Queue, "routine.") && len(out.Routines.Recent) < recentJobs {
			out.Routines.Recent = append(out.Routines.Recent, jobOf(j))
		}
	}

	repos, err := c.st.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range repos {
		out.Specs = append(out.Specs, c.repoSpecs(p, nodes)...)
	}
	return out, nil
}

type leadDetail struct {
	Node   nodeJSON    `json:"node"`
	Spec   *specJSON   `json:"spec,omitempty"`
	Inbox  []inboxJSON `json:"inbox"`
	Events []eventJSON `json:"events"`
}

type inboxJSON struct {
	ID     int64  `json:"id"`
	From   string `json:"from"`
	Kind   string `json:"kind"`
	Body   string `json:"body"`
	At     int64  `json:"at"`
	Unread bool   `json:"unread"`
}

type eventJSON struct {
	Seq  int64  `json:"seq"`
	At   int64  `json:"at"`
	From string `json:"from"`
	Kind string `json:"kind"`
	Node string `json:"node,omitempty"`
	Text string `json:"text,omitempty"`
}

// shortcut: a tree's events are found by scanning back from the log's tail
// at most eventScan rows; index events by node if older ones must show.
const eventScan = 20000

func (c *console) lead(r *http.Request) (any, error) {
	ctx, path := r.Context(), r.PathValue("path")
	if !auth.ValidNodePath(path) {
		return nil, httpError{http.StatusBadRequest, "bad node path"}
	}
	n, err := c.st.GetNode(ctx, path)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, httpError{http.StatusNotFound, "no node " + path}
		}
		return nil, err
	}
	nodes, err := c.st.ListNodes(ctx, store.NodeFilter{Repo: n.Repo})
	if err != nil {
		return nil, err
	}
	d := leadDetail{Node: c.nodeJSON(n, children(nodes)), Inbox: []inboxJSON{}, Events: []eventJSON{}}
	if n.SpecID != 0 && n.Repo != "" {
		if p, err := c.st.GetRepo(ctx, n.Repo); err == nil {
			d.Spec = c.specByID(p, n.SpecID)
		}
	}

	// ListInbox is oldest first with no offset; a node's inbox is small
	// enough to read whole and keep the newest detailRows.
	msgs, err := c.st.ListInbox(ctx, path, false, 0)
	if err != nil {
		return nil, err
	}
	for _, m := range msgs[max(0, len(msgs)-detailRows):] {
		d.Inbox = append(d.Inbox, inboxJSON{ID: m.ID, From: m.From, Kind: m.Kind, Body: m.Body, At: m.CreatedAt.Unix(), Unread: m.ReadAt.IsZero()})
	}
	slices.Reverse(d.Inbox)

	tail, err := tailSeq(ctx, c.st)
	if err != nil {
		return nil, err
	}
	inTree := func(p string) bool { return p == path || strings.HasPrefix(p, path+".") }
	const window = 1000
	for hi := tail; hi > 0 && hi > tail-eventScan && len(d.Events) < detailRows; hi -= window {
		evs, err := c.st.ListEvents(ctx, max(0, hi-window), window, store.EventFilter{})
		if err != nil {
			return nil, err
		}
		for i := len(evs) - 1; i >= 0 && len(d.Events) < detailRows; i-- {
			e := evs[i]
			if node := eventNode(e); inTree(node) || inTree(e.To) {
				d.Events = append(d.Events, eventJSON{Seq: e.Seq, At: e.At.Unix(), From: e.From, Kind: e.Kind, Node: node, Text: e.Text})
			}
		}
	}
	return d, nil
}
