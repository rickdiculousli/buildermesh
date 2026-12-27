package boxd

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// StateCache is the daemon's live view of the hub: the registry, boxes,
// nodes and this box's approvals, read whole when the stream connects and
// kept current from its events. Reads are snapshots, safe from any
// goroutine.
type StateCache struct {
	mu        sync.RWMutex
	repos     map[string]store.Repo
	boxes     map[string]store.Box
	nodes     map[string]store.Node
	approvals map[string]store.Approval
}

func newStateCache() *StateCache {
	return &StateCache{repos: map[string]store.Repo{}, boxes: map[string]store.Box{}, nodes: map[string]store.Node{}, approvals: map[string]store.Approval{}}
}

func sorted[T any](m map[string]T) []T {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]T, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}

// Repos is the registry, by name.
func (c *StateCache) Repos() []store.Repo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return sorted(c.repos)
}

func (c *StateCache) Repo(name string) (store.Repo, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, ok := c.repos[name]
	return r, ok
}

// Boxes is the mesh's boxes, by name.
func (c *StateCache) Boxes() []store.Box {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return sorted(c.boxes)
}

// Nodes is every node, by path.
func (c *StateCache) Nodes() []store.Node {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return sorted(c.nodes)
}

func (c *StateCache) Node(path string) (store.Node, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	n, ok := c.nodes[path]
	return n, ok
}

// Approvals is this box's approvals, by id.
func (c *StateCache) Approvals() []store.Approval {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return sorted(c.approvals)
}

// The collections a refresh rereads.
const (
	dirtyRepos = 1 << iota
	dirtyBoxes
	dirtyNodes
	dirtyApprovals
	dirtyAll = dirtyRepos | dirtyBoxes | dirtyNodes | dirtyApprovals
)

// refresh rereads the collections in dirty from the hub; a collection whose
// read fails keeps what it had.
func (c *StateCache) refresh(ctx context.Context, hc *hubclient.Client, box string, dirty int) error {
	var firstErr error
	keep := func(err error) bool {
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return err == nil
	}
	if dirty&dirtyRepos != 0 {
		if rs, err := hc.ListRepos(ctx); keep(err) {
			m := make(map[string]store.Repo, len(rs))
			for _, r := range rs {
				m[r.Name] = r
			}
			c.mu.Lock()
			c.repos = m
			c.mu.Unlock()
		}
	}
	if dirty&dirtyBoxes != 0 {
		if bs, err := hc.ListBoxes(ctx); keep(err) {
			m := make(map[string]store.Box, len(bs))
			for _, b := range bs {
				m[b.Name] = b
			}
			c.mu.Lock()
			c.boxes = m
			c.mu.Unlock()
		}
	}
	if dirty&dirtyNodes != 0 {
		if ns, err := hc.ListNodes(ctx, store.NodeFilter{}); keep(err) {
			m := make(map[string]store.Node, len(ns))
			for _, n := range ns {
				m[n.Path] = n
			}
			c.mu.Lock()
			c.nodes = m
			c.mu.Unlock()
		}
	}
	if dirty&dirtyApprovals != 0 {
		if as, err := hc.ListApprovals(ctx, box, ""); keep(err) {
			m := make(map[string]store.Approval, len(as))
			for _, a := range as {
				m[a.ID] = a
			}
			c.mu.Lock()
			c.approvals = m
			c.mu.Unlock()
		}
	}
	return firstErr
}

func (c *StateCache) hydrate(ctx context.Context, hc *hubclient.Client, box string) error {
	return c.refresh(ctx, hc, box, dirtyAll)
}

// seqFile keeps the last event seq applied, so a restart follows on; a
// hub whose log restarted (hub.StreamReset) starts it over.
const seqFile = "stream-seq.json"

// inbound is what the stream handed over and the applier hasn't applied.
type inbound struct {
	mu        sync.Mutex
	events    []store.Event
	connected bool // the stream (re)connected: reread everything, wake everyone
	c         chan struct{}
}

func (in *inbound) push(e *store.Event, connected bool) {
	in.mu.Lock()
	if e != nil {
		in.events = append(in.events, *e)
	}
	in.connected = in.connected || connected
	in.mu.Unlock()
	select {
	case in.c <- struct{}{}:
	default:
	}
}

func (in *inbound) take() ([]store.Event, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	evs, conn := in.events, in.connected
	in.events, in.connected = nil, false
	return evs, conn
}

// follow holds the hub's event stream until ctx ends: each (re)connect
// rereads the whole cache and wakes every controller; each batch of events
// rereads the collections they touch, once, then wakes the controllers
// they concern. The stream handler only queues, so a long replay never
// stalls the stream.
func (d *Daemon) follow(ctx context.Context) {
	var saved struct{ Seq int64 }
	if err := d.readJSON(seqFile, &saved); err != nil {
		d.log.Warn("boxd: stream seq unreadable; replaying", "err", err)
	}
	in := &inbound{c: make(chan struct{}, 1)}
	sub := *d.hub
	sub.HTTP = &http.Client{Transport: connectHook{base: transport(d.hub.HTTP), on: func() { in.push(nil, true) }}}
	d.wg.Add(1)
	go func(from int64) {
		defer d.wg.Done()
		d.apply(ctx, in, from)
	}(saved.Seq)
	for ctx.Err() == nil {
		err := sub.Subscribe(ctx, saved.Seq, func(e store.Event) error {
			saved.Seq = e.Seq
			in.push(&e, false)
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		d.log.Warn("boxd: hub stream refused; retrying", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// apply applies what follow queues, in batches.
func (d *Daemon) apply(ctx context.Context, in *inbound, seq int64) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-in.c:
		}
		evs, connected := in.take()
		reset := false
		for _, e := range evs {
			if e.Seq == 0 && e.Kind == hub.StreamReset {
				reset, seq = true, 0
			}
		}
		if reset {
			// A new log: its inbox ids start over too.
			connected = true
			d.mu.Lock()
			clear(d.woken)
			d.mu.Unlock()
			d.log.Warn("boxd: the hub's event log restarted; following it from its start")
		}
		dirty := 0
		if connected {
			dirty = dirtyAll
		}
		for _, e := range evs {
			dirty |= touches(e)
		}
		if dirty != 0 {
			if err := d.cache.refresh(ctx, d.hub, d.cfg.BoxName, dirty); err != nil && ctx.Err() == nil {
				d.log.Warn("boxd: cache refresh", "err", err)
			}
		}
		if connected {
			for _, t := range []*trigger{d.presenceT, d.levelT, d.scaffoldT, d.sessionT, d.landT, d.rpcT, d.routineT} {
				t.fire("")
			}
		}
		for _, e := range evs {
			d.dispatch(e)
		}
		if n := len(evs); n > 0 && (reset || evs[n-1].Seq > seq) {
			seq = evs[n-1].Seq
			if err := d.writeJSON(seqFile, struct{ Seq int64 }{seq}); err != nil {
				d.log.Warn("boxd: save stream seq", "err", err)
			}
		}
	}
}

// payload is the fields of an event's payload the daemon routes by.
type payload struct {
	Repo, Node, Queue, To, Kind, Status, Box, Family, ID, Phase string
}

func payloadOf(e store.Event) payload {
	var raw map[string]any
	_ = json.Unmarshal([]byte(e.PayloadJSON), &raw)
	s := func(k string) string { v, _ := raw[k].(string); return v }
	return payload{Repo: s("repo"), Node: s("node"), Queue: s("queue"), To: s("to"), Kind: s("kind"),
		Status: s("status"), Box: s("box"), Family: s("family"), ID: s("id"), Phase: s("phase")}
}

// touches is the cache collections an event changes.
func touches(e store.Event) int {
	p := payloadOf(e)
	dirty := 0
	switch {
	case strings.HasPrefix(e.Kind, "repo.") && e.Kind != "repo.landed":
		dirty |= dirtyRepos
	case strings.HasPrefix(e.Kind, "box."):
		dirty |= dirtyBoxes
	case strings.HasPrefix(e.Kind, "approval."):
		dirty |= dirtyApprovals
	}
	if p.Node != "" {
		dirty |= dirtyNodes
	}
	return dirty
}

// dispatch wakes the controllers e concerns, after the cache holds it.
func (d *Daemon) dispatch(e store.Event) {
	p := payloadOf(e)
	switch e.Kind {
	case "repo.updated":
		d.levelT.fire(p.Repo)
		d.scaffoldT.fire(p.Repo)
		d.presenceT.fire("")
		d.routineT.fire("")
	case "repo.deleted":
		d.presenceT.fire("")
	case "repo.landed":
		d.levelT.fire(p.Repo)
		d.rpcT.fire("")
	case "approval.resolved":
		if p.Box == d.cfg.BoxName && p.Kind == "level" {
			for _, a := range d.cache.Approvals() {
				if a.ID == p.ID {
					d.levelT.fire(a.Target)
				}
			}
		}
	case "job.queued":
		switch q := p.Queue; {
		case q == "box."+d.cfg.BoxName || q == BuildQueue(d.cfg.BoxName):
			d.rpcT.fire("")
		case strings.HasPrefix(q, "routine."):
			d.routineT.fire(strings.TrimPrefix(q, "routine."))
		}
	case "inbox.sent":
		d.sessionT.fire(p.To)
	case "node.ready":
		if p.Phase == "cancelled" && p.Node != "" {
			d.cancelLand(p.Node)
		}
	case "feedback.added":
		d.noteFamily(p.Family)
		d.sessionT.fire("")
	}
	if p.Node != "" {
		d.landT.fire(p.Node)
		d.sessionT.fire(p.Node)
		d.rpcT.fire("")
	}
}

// connectHook calls on each time the hub accepts a stream.
type connectHook struct {
	base http.RoundTripper
	on   func()
}

func (h connectHook) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := h.base.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusOK && strings.HasSuffix(req.URL.Path, "/v1/stream") {
		h.on()
	}
	return resp, err
}

func transport(c *http.Client) http.RoundTripper {
	if c != nil && c.Transport != nil {
		return c.Transport
	}
	return http.DefaultTransport
}
