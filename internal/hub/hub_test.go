package hub_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/sysmetrics"
)

var ctx = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// mesh is a hub on an in-memory store behind httptest, its maintenance
// loop running, with the operator on box "mac" by the loopback secret.
type mesh struct {
	t   *testing.T
	st  *store.Store
	clk *clock
	ts  *httptest.Server
	op  *hubclient.Client
	// approval is each admin or secure box's approval key, from join.
	approval map[string]ed25519.PrivateKey
}

const localSecret = "local-secret"

func newMesh(t *testing.T) *mesh {
	t.Helper()
	t.Parallel()
	st, err := store.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clk := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	st.Now = clk.Now
	hubPub, _, _ := ed25519.GenerateKey(rand.Reader)
	srv, err := hub.New(hub.Config{Store: st, HubKey: hubPub, LocalToken: localSecret, LocalBox: "mac", Now: clk.Now,
		SweepEvery: 5 * time.Millisecond, KeepAlive: 50 * time.Millisecond, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { srv.Run(runCtx); close(done) }()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); cancel(); <-done })
	m := &mesh{t: t, st: st, clk: clk, ts: ts, approval: map[string]ed25519.PrivateKey{}}
	m.op = m.client(hubclient.LocalTokenAuth(localSecret))
	return m
}

func (m *mesh) client(a hubclient.Auth) *hubclient.Client {
	c := hubclient.New(m.ts.URL, a)
	c.Now = m.clk.Now
	c.MinBackoff, c.MaxBackoff = 5*time.Millisecond, 50*time.Millisecond
	return c
}

// join invites and joins box through the API and returns its signed client.
func (m *mesh) join(box, role string) (*hubclient.Client, ed25519.PrivateKey) {
	m.t.Helper()
	inv, err := m.op.Invite(ctx, box, role, 0)
	must(m.t, err)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var approvalPub ed25519.PublicKey
	if role != auth.BoxWorker { // an admin or secure invite needs one
		approvalPub, m.approval[box], _ = ed25519.GenerateKey(rand.Reader)
	}
	res, err := m.client(nil).JoinWithApprovalKey(ctx, inv.Code, box, pub, approvalPub)
	must(m.t, err)
	if res.Box != box || res.Role != role || len(res.HubKey) != ed25519.PublicKeySize {
		m.t.Fatalf("join result %+v", res)
	}
	return m.client(hubclient.BoxAuth(box, priv)), priv
}

// node is a client holding a node token box minted for path.
func (m *mesh) node(box string, priv ed25519.PrivateKey, path, role string, ttl time.Duration) *hubclient.Client {
	m.t.Helper()
	tok, err := auth.MintNodeToken(priv, auth.Claims{Box: box, NodePath: path, Role: role, IssuedAt: m.clk.Now(), ExpiresAt: m.clk.Now().Add(ttl)})
	must(m.t, err)
	return m.client(hubclient.NodeTokenAuth(tok))
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t testing.TB, err, target error, what string) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("%s: got %v, want %v", what, err, target)
	}
}

func eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// collect subscribes c from after and gathers events until the test ends.
func collect(t *testing.T, c *hubclient.Client, after int64) func() []store.Event {
	var mu sync.Mutex
	var got []store.Event
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- c.Subscribe(sctx, after, func(e store.Event) error {
			mu.Lock()
			got = append(got, e)
			mu.Unlock()
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return func() []store.Event { mu.Lock(); defer mu.Unlock(); return append([]store.Event(nil), got...) }
}

func TestJoinHeartbeatMetrics(t *testing.T) {
	m := newMesh(t)
	inv, err := m.op.Invite(ctx, "k16", auth.BoxWorker, time.Minute)
	must(t, err)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, err = m.client(nil).Join(ctx, inv.Code, "k16", pub)
	must(t, err)
	_, err = m.client(nil).Join(ctx, inv.Code, "k16", pub)
	wantErr(t, err, hubclient.ErrUnauthenticated, "second join with a used invite")

	k16 := m.client(hubclient.BoxAuth("k16", priv))
	t3 := m.clk.Now().Add(time.Hour)
	must(t, k16.Heartbeat(ctx, "k16", hub.HeartbeatRequest{Version: "v2.0.0", OS: "linux", T3ExpiresAt: t3,
		Metrics: &sysmetrics.Sample{CPUPct: 12.5, MemUsedBytes: 4 << 30, MemTotalBytes: 16 << 30, DiskUsedBytes: 100, DiskTotalBytes: 1000}}))
	wantErr(t, k16.Heartbeat(ctx, "mac", hub.HeartbeatRequest{}), hubclient.ErrForbidden, "k16 heartbeating for mac")
	_, err = m.client(nil).ListBoxes(ctx)
	wantErr(t, err, hubclient.ErrUnauthenticated, "unsigned request")
	_, err = m.client(hubclient.BoxAuth("k16", ed25519.NewKeyFromSeed(make([]byte, 32)))).ListBoxes(ctx)
	wantErr(t, err, hubclient.ErrUnauthenticated, "request signed with the wrong key")

	boxes, err := k16.ListBoxes(ctx)
	must(t, err)
	if len(boxes) != 1 || !boxes[0].Online || boxes[0].OS != "linux" || boxes[0].Role != auth.BoxWorker {
		t.Fatalf("boxes %+v", boxes)
	}
	_, err = m.op.AddUsage(ctx, store.Usage{Model: "opus", InputTokens: 10, OutputTokens: 5, CostUSD: 0.25})
	must(t, err)
	_, err = m.op.CreateNode(ctx, store.Node{Path: "k16-1", Role: auth.RoleLead, Host: "k16"})
	must(t, err)

	resp, err := http.Get(m.ts.URL + "/metrics")
	must(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("content type %q", ct)
	}
	text := string(body)
	for _, want := range []string{
		`bmesh_box_cpu_percent{box="k16"} 12.5`,
		`bmesh_box_memory_used_bytes{box="k16"} 4294967296`,
		`bmesh_box_disk_total_bytes{box="k16"} 1000`,
		`bmesh_box_online{box="k16"} 1`,
		`bmesh_t3_token_seconds_remaining{box="k16"} 3600`,
		`bmesh_nodes_active{role="lead"} 1`,
		`bmesh_landings_total 0`,
		`bmesh_tokens_total{model="opus",type="input"} 10`,
		`bmesh_cost_usd_total{model="opus"} 0.25`,
		"# TYPE bmesh_routine_jobs_total counter",
	} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("metrics lack %q:\n%s", want, text)
		}
	}
	if !strings.HasSuffix(text, "# EOF\n") {
		t.Errorf("metrics do not end with # EOF")
	}

	// Heartbeat backfill accepts in-window samples, drops expired/future ones, and caps batch size.
	now := m.clk.Now()
	tGood := now.Add(-10 * time.Minute)
	must(t, k16.Heartbeat(ctx, "k16", hub.HeartbeatRequest{Backfill: []hub.MetricsSample{
		{At: now.Add(-8 * 24 * time.Hour), Sample: sysmetrics.Sample{CPUPct: 1}}, // >7d retention, dropped
		{At: now.Add(5 * time.Minute), Sample: sysmetrics.Sample{CPUPct: 2}},     // future past skew, dropped
		{At: tGood, Sample: sysmetrics.Sample{CPUPct: 44.5, MemUsedBytes: 2 << 30, MemTotalBytes: 16 << 30}},
	}}))
	ms, err := m.st.ListBoxMetrics(ctx, "k16", now.Add(-30*24*time.Hour))
	must(t, err)
	if len(ms) != 2 || !ms[0].At.Equal(tGood) || ms[0].CPUPct != 44.5 {
		t.Fatalf("backfill stored %+v, want tGood(44.5) then now(12.5)", ms)
	}
	tooMany := make([]hub.MetricsSample, hub.MaxBackfillSamples+1)
	wantErr(t, k16.Heartbeat(ctx, "k16", hub.HeartbeatRequest{Backfill: tooMany}), hubclient.ErrInvalid, "backfill over cap")

	req, _ := http.NewRequest("GET", m.ts.URL+"/metrics", nil)
	req.Host = "evil.example"
	resp, err = http.DefaultClient.Do(req)
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign Host header: status %d, want 403", resp.StatusCode)
	}
}

func TestNodeTokenBoundaries(t *testing.T) {
	m := newMesh(t)
	k16, k16Priv := m.join("k16", auth.BoxWorker)
	mac, _ := m.join("mac", auth.BoxAdmin)
	lead0, err := k16.CreateNode(ctx, store.Node{Path: "k16-1", Role: auth.RoleLead, Repo: "r"})
	must(t, err)
	if lead0.Host != "k16" {
		t.Fatalf("a box's node without a host lands on that box, got %q", lead0.Host)
	}
	_, err = mac.CreateNode(ctx, store.Node{Path: "mac-1", Role: auth.RoleLead})
	must(t, err)
	lead := m.node("k16", k16Priv, "k16-1", auth.RoleLead, time.Hour)

	// What a lead may do.
	rep, err := lead.Emit(ctx, "k16-1", hub.EventRequest{State: store.Working, Kind: "started", Text: "on it"})
	must(t, err)
	n, err := lead.GetNode(ctx, "k16-1")
	must(t, err)
	if n.State != store.Working || n.StateText != "on it" || rep.Seq == 0 {
		t.Fatalf("after started: %+v %+v", n, rep)
	}
	exec, err := lead.CreateNode(ctx, store.Node{Path: "k16-1.e1", Role: auth.RoleExecutor, Parent: "k16-1", Branch: "b"})
	must(t, err)
	if exec.Host != "k16" {
		t.Fatalf("executor host %q", exec.Host)
	}
	sent, err := lead.Send(ctx, "k16-1.e1", hub.InboxRequest{Body: "build piece 1"})
	must(t, err)
	must(t, lead.SetReady(ctx, "k16-1", "queued", ""))
	_, err = lead.Enqueue(ctx, store.Job{Queue: "routine.verify", Repo: "r"})
	must(t, err)
	msgs, err := k16.Inbox(ctx, "k16-1.e1", true, 0)
	must(t, err)
	if len(msgs) != 1 || msgs[0].From != "k16-1" || msgs[0].ID != sent.ID {
		t.Fatalf("executor inbox %+v", msgs)
	}
	must(t, k16.MarkRead(ctx, "k16-1.e1", sent.ID))
	must(t, k16.MarkRead(ctx, "k16-1.e1", sent.ID))

	// What it may not.
	forbidden := map[string]error{
		"emit on another box's node": func() error {
			_, err := lead.Emit(ctx, "mac-1", hub.EventRequest{Kind: "progress"})
			return err
		}(),
		"emit on its own executor": func() error {
			_, err := lead.Emit(ctx, "k16-1.e1", hub.EventRequest{Kind: "progress"})
			return err
		}(),
		"create an executor on another box": func() error {
			_, err := lead.CreateNode(ctx, store.Node{Path: "k16-1.e2", Role: auth.RoleExecutor, Host: "mac"})
			return err
		}(),
		"create a node outside its subtree": func() error {
			_, err := lead.CreateNode(ctx, store.Node{Path: "mac-1.e1", Role: auth.RoleExecutor})
			return err
		}(),
		"create a child with a runner thread": func() error {
			_, err := lead.CreateNode(ctx, store.Node{Path: "k16-1.e3", Role: auth.RoleExecutor, RunnerThread: "t-evil"})
			return err
		}(),
		"create a child already landed": func() error {
			_, err := lead.CreateNode(ctx, store.Node{Path: "k16-1.e4", Role: auth.RoleExecutor, ReadyPhase: "landed"})
			return err
		}(),
		"set its own runner thread": func() error {
			evil := "t-evil"
			_, err := lead.UpdateNode(ctx, "k16-1", store.NodeUpdate{RunnerThread: &evil})
			return err
		}(),
		"forge from_actor on an event": func() error {
			_, err := lead.Emit(ctx, "k16-1", hub.EventRequest{Kind: "done", Actor: "operator"})
			return err
		}(),
		"forge from on an inbox message": func() error {
			_, err := lead.Send(ctx, "mac-1", hub.InboxRequest{From: "operator", Body: "land now"})
			return err
		}(),
		"put a repo": func() error {
			id, err := lead.PutRepo(ctx, store.Repo{Name: "r", Path: "~/r", Mode: "ship"})
			if id != "" || errors.Is(err, hubclient.ErrNeedsApproval) {
				t.Errorf("a node's repo edit became approval %q", id)
			}
			return err
		}(),
		"delete a repo":                     func() error { _, err := lead.DeleteRepo(ctx, "r"); return err }(),
		"set another box's node ready":      lead.SetReady(ctx, "mac-1", "landed", ""),
		"box sets another box's node ready": k16.SetReady(ctx, "mac-1", "landed", ""),
		"box creates a node on another box": func() error {
			_, err := k16.CreateNode(ctx, store.Node{Path: "k16-x", Role: auth.RoleLead, Host: "mac"})
			return err
		}(),
		"hold itself":               lead.Hold(ctx, "k16-1", "now", ""),
		"read its executor's inbox": func() error { _, err := lead.Inbox(ctx, "k16-1.e1", false, 0); return err }(),
		"queue a box command":       func() error { _, err := lead.Enqueue(ctx, store.Job{Queue: "box.mac"}); return err }(),
		"claim a job":               func() error { _, _, err := lead.Claim(ctx, "routine.verify", 0); return err }(),
		"write an approval": func() error {
			_, err := lead.CreateApproval(ctx, store.Approval{Kind: "level", Target: "r"})
			return err
		}(),
		"invite a box": func() error { _, err := lead.Invite(ctx, "evil", auth.BoxAdmin, 0); return err }(),
		"queue as someone else": func() error {
			_, err := lead.Enqueue(ctx, store.Job{Queue: "routine.verify", Requester: "operator"})
			return err
		}(),
		"record a result as a box":   lead.PutResult(ctx, store.Result{Key: "k", Kind: "verify", TreeHash: "t", RecordedBy: "box:k16"}),
		"box claims another's queue": func() error { _, _, err := k16.Claim(ctx, "box.mac", 0); return err }(),
	}
	for what, err := range forbidden {
		wantErr(t, err, hubclient.ErrForbidden, what)
	}
	if n, _ := mac.GetNode(ctx, "k16-1"); n.RunnerThread != "" || n.State != store.Working {
		t.Fatalf("refused writes changed the node: %+v", n)
	}
	if mn, _ := mac.GetNode(ctx, "mac-1"); mn.ReadyPhase != "" || mn.State != store.Idle {
		t.Fatalf("refused writes changed mac's node: %+v", mn)
	}

	// Its own inbox it may read; an expired token or a revoked box is refused.
	_, err = lead.Inbox(ctx, "k16-1", false, 0)
	must(t, err)
	short := m.node("k16", k16Priv, "k16-1", auth.RoleLead, time.Minute)
	m.clk.Add(2 * time.Minute)
	_, err = short.GetNode(ctx, "k16-1")
	wantErr(t, err, hubclient.ErrUnauthenticated, "expired token")
	_, err = m.op.ListBoxes(ctx)
	wantErr(t, err, hubclient.ErrUnauthenticated, "the loopback secret on a hub with two boxes")
	must(t, m.client(hubclient.ApprovalAuth("mac", m.approval["mac"])).DeleteBox(ctx, "k16"))
	_, err = lead.GetNode(ctx, "k16-1")
	wantErr(t, err, hubclient.ErrUnauthenticated, "token of a revoked box")
	_, err = k16.ListBoxes(ctx)
	wantErr(t, err, hubclient.ErrUnauthenticated, "revoked box")
}

func TestRepoEditApproval(t *testing.T) {
	m := newMesh(t)
	k16, _ := m.join("k16", auth.BoxWorker)
	mac, _ := m.join("mac", auth.BoxAdmin)
	events := collect(t, k16, 0)

	repo := store.Repo{Name: "tools", Path: "~/repos/tools", Mode: "ship", Host: "k16"}
	id, err := k16.PutRepo(ctx, repo)
	wantErr(t, err, hubclient.ErrNeedsApproval, "worker repo edit")
	if id == "" {
		t.Fatal("no approval id")
	}
	_, err = mac.GetRepo(ctx, "tools")
	wantErr(t, err, hubclient.ErrNotFound, "repo before approval")
	pending, err := mac.ListApprovals(ctx, "mac", store.ApprovalPending)
	must(t, err)
	if len(pending) != 1 || pending[0].ID != id || pending[0].Kind != "repo_edit" || pending[0].Target != "tools" {
		t.Fatalf("pending %+v", pending)
	}
	wantErr(t, k16.ResolveApproval(ctx, id, store.ApprovalApproved), hubclient.ErrForbidden, "proposer resolving its own edit")
	_, err = k16.CreateApproval(ctx, store.Approval{Box: "k16", Kind: "repo_edit", Target: "tools"})
	wantErr(t, err, hubclient.ErrForbidden, "self-made repo_edit approval")

	wantErr(t, mac.ResolveApproval(ctx, id, store.ApprovalApproved), hubclient.ErrForbidden, "the admin box's daemon key resolving an edit")
	macApproved := m.client(hubclient.ApprovalAuth("mac", m.approval["mac"]))
	must(t, macApproved.ResolveApproval(ctx, id, store.ApprovalApproved))
	must(t, macApproved.ResolveApproval(ctx, id, store.ApprovalApproved))
	wantErr(t, macApproved.ResolveApproval(ctx, id, store.ApprovalDenied), hubclient.ErrConflict, "denying an approved edit")
	got, err := k16.GetRepo(ctx, "tools")
	must(t, err)
	if got.Path != repo.Path || got.Host != "k16" {
		t.Fatalf("repo %+v", got)
	}
	eventually(t, "repo.updated over SSE", func() bool {
		for _, e := range events() {
			if e.Kind == "repo.updated" && strings.Contains(e.PayloadJSON, `"tools"`) && e.From == "box:mac" {
				return true
			}
		}
		return false
	})

	// The admin edits directly; a worker's delete waits too.
	repo.Pin = "v1"
	_, err = mac.PutRepo(ctx, repo)
	must(t, err)
	id, err = k16.DeleteRepo(ctx, "tools")
	wantErr(t, err, hubclient.ErrNeedsApproval, "worker repo delete")
	must(t, macApproved.ResolveApproval(ctx, id, store.ApprovalDenied))
	got, err = k16.GetRepo(ctx, "tools")
	must(t, err)
	if got.Pin != "v1" {
		t.Fatalf("pin %q", got.Pin)
	}
	first, err := k16.ClaimSpecID(ctx, "tools", 2, 10)
	must(t, err)
	if first != 10 {
		t.Fatalf("claimed %d, want 10", first)
	}
}

func TestStreamReplayAndReconnect(t *testing.T) {
	m := newMesh(t)
	k16, priv := m.join("k16", auth.BoxWorker)
	_, err := k16.CreateNode(ctx, store.Node{Path: "k16-1", Role: auth.RoleLead})
	must(t, err)
	lead := m.node("k16", priv, "k16-1", auth.RoleLead, time.Hour)
	// CloseClientConnections below also drops pooled idle connections, which
	// a POST would then reuse and fail on; the writer keeps none.
	lead.HTTP = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	emit := func(n int) {
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range n {
					if _, err := lead.Emit(ctx, "k16-1", hub.EventRequest{Kind: "progress"}); err != nil {
						t.Error(err)
						return
					}
				}
			}()
		}
		wg.Wait()
	}
	emit(10) // replayed

	events := collect(t, k16, 0)
	lastSeq := func() int64 {
		evs, err := m.st.ListEvents(ctx, 0, 100000, store.EventFilter{})
		must(t, err)
		return evs[len(evs)-1].Seq
	}
	for round := range 3 {
		emit(10) // live, racing the stream
		want := lastSeq()
		eventually(t, "live events", func() bool { evs := events(); return len(evs) > 0 && evs[len(evs)-1].Seq == want })
		m.ts.CloseClientConnections()
		if round == 1 {
			emit(5) // while disconnected
		}
	}
	m.ts.CloseClientConnections()
	emit(3)
	want := lastSeq()
	eventually(t, "events after reconnects", func() bool { evs := events(); return len(evs) > 0 && evs[len(evs)-1].Seq == want })
	evs := events()
	for i, e := range evs {
		if e.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d: gap or repeat", i, e.Seq)
		}
	}
	var payload map[string]string
	must(t, json.Unmarshal([]byte(evs[len(evs)-1].PayloadJSON), &payload))
	if payload["node"] != "k16-1" || payload["state"] != "idle" {
		t.Fatalf("event payload %v", payload)
	}

	// A stream resumed from a seq starts after it.
	from := want - 3
	tail := collect(t, k16, from)
	eventually(t, "resumed stream", func() bool { return len(tail()) == 3 })
	if tail()[0].Seq != from+1 {
		t.Fatalf("resumed at %d, want %d", tail()[0].Seq, from+1)
	}
}

func TestLeasesAndJobs(t *testing.T) {
	m := newMesh(t)
	k16, _ := m.join("k16", auth.BoxWorker)
	mac, _ := m.join("mac", auth.BoxAdmin)

	l, err := k16.AcquireLease(ctx, "land.r", time.Minute)
	must(t, err)
	if l.Holder != "box:k16" {
		t.Fatalf("holder %q", l.Holder)
	}
	_, err = mac.AcquireLease(ctx, "land.r", time.Minute)
	wantErr(t, err, hubclient.ErrLeaseHeld, "contended acquire")
	wantErr(t, err, hubclient.ErrConflict, "contended acquire")
	wantErr(t, mac.ReleaseLease(ctx, "land.r"), hubclient.ErrNotHolder, "releasing another's lease")
	_, err = k16.RenewLease(ctx, "land.r", time.Minute)
	must(t, err)
	if got, held, err := mac.GetLease(ctx, "land.r"); err != nil || !held || got.Holder != "box:k16" {
		t.Fatalf("lease %+v %v %v", got, held, err)
	}
	m.clk.Add(2 * time.Minute)
	_, err = mac.AcquireLease(ctx, "land.r", time.Minute)
	must(t, err)
	must(t, mac.ReleaseLease(ctx, "land.r"))
	if _, held, err := k16.GetLease(ctx, "land.r"); err != nil || held {
		t.Fatalf("released lease still held: %v %v", held, err)
	}

	j, err := mac.Enqueue(ctx, store.Job{Queue: "routine.verify", Repo: "r", CommitSHA: "abc"})
	must(t, err)
	if j.Requester != "box:mac" || j.Status != store.JobQueued {
		t.Fatalf("job %+v", j)
	}
	got, claimed, err := k16.Claim(ctx, "routine.verify", time.Minute)
	must(t, err)
	if !claimed || got.ID != j.ID || got.ClaimedBy != "box:k16" {
		t.Fatalf("claim %+v %v", got, claimed)
	}
	if _, claimed, err := mac.Claim(ctx, "routine.verify", time.Minute); err != nil || claimed {
		t.Fatalf("second claim of a one-job queue: %v %v", claimed, err)
	}
	wantErr(t, mac.HeartbeatJob(ctx, j.ID), hubclient.ErrNotHolder, "heartbeat of another's job")
	must(t, k16.HeartbeatJob(ctx, j.ID))
	must(t, k16.Complete(ctx, j.ID, store.JobOK, "all green", "verify:t:a"))
	if got, err := mac.GetJob(ctx, j.ID); err != nil || got.Status != store.JobOK || got.Output != "all green" {
		t.Fatalf("finished job %+v %v", got, err)
	}
	wantErr(t, mac.Cancel(ctx, j.ID), hubclient.ErrConflict, "cancelling a finished job")

	must(t, k16.PutResult(ctx, store.Result{Key: store.ResultKey("verify", "t", "a"), Kind: "verify", Repo: "r", TreeHash: "t", OK: true}))
	res, found, err := mac.FindResult(ctx, "verify", "t", "a")
	must(t, err)
	if !found || !res.OK || res.RecordedBy != "box:k16" {
		t.Fatalf("result %+v %v", res, found)
	}
	if _, found, err := mac.FindResult(ctx, "verify", "t", "other"); err != nil || found {
		t.Fatalf("missing result: %v %v", found, err)
	}

	b, err := mac.Enqueue(ctx, store.Job{Queue: "box.k16", PayloadJSON: `{"cmd":"prune"}`})
	must(t, err)
	if _, claimed, err := k16.Claim(ctx, "box.k16", 0); err != nil || !claimed {
		t.Fatalf("k16 claiming its own box queue: %v %v", claimed, err)
	}
	must(t, mac.Cancel(ctx, b.ID))
	jobs, err := mac.ListJobs(ctx, store.JobFilter{Statuses: []store.JobStatus{store.JobCancelled}})
	must(t, err)
	if len(jobs) != 1 || jobs[0].ID != b.ID {
		t.Fatalf("cancelled jobs %+v", jobs)
	}

	// build.<box> follows the same box ownership policy as box.<box> and supports ClaimID.
	q1, err := mac.Enqueue(ctx, store.Job{Queue: "build.k16", Repo: "r", PayloadJSON: `{"spec_id":1,"family":"r-build-1"}`})
	must(t, err)
	q2, err := mac.Enqueue(ctx, store.Job{Queue: "build.k16", Repo: "r", PayloadJSON: `{"spec_id":2,"family":"r-build-1"}`})
	must(t, err)
	wantErr(t, func() error { _, _, err := mac.ClaimID(ctx, "build.k16", q2.ID, 0); return err }(), hubclient.ErrForbidden, "admin claiming worker build queue")
	gotJob, claimed, err := k16.ClaimID(ctx, "build.k16", q2.ID, 0)
	must(t, err)
	if !claimed || gotJob.ID != q2.ID {
		t.Fatalf("ClaimID(q2) = %+v %v", gotJob, claimed)
	}
	// q1 stays queued while q2 is claimed.
	if st, err := mac.GetJob(ctx, q1.ID); err != nil || st.Status != store.JobQueued {
		t.Fatalf("q1 status after ClaimID(q2) = %+v %v", st, err)
	}
	must(t, k16.Complete(ctx, q2.ID, store.JobOK, "started", ""))
}

func TestOfflineSweep(t *testing.T) {
	m := newMesh(t)
	k16, _ := m.join("k16", auth.BoxWorker)
	must(t, k16.Heartbeat(ctx, "k16", hub.HeartbeatRequest{OS: "linux"}))
	online := func() bool {
		b, err := m.st.GetBox(ctx, "k16")
		must(t, err)
		return b.Online
	}
	m.clk.Add(60 * time.Second)
	time.Sleep(50 * time.Millisecond) // several sweeps inside the window
	if !online() {
		t.Fatal("box marked offline inside the window")
	}
	m.clk.Add(31 * time.Second)
	eventually(t, "k16 offline", func() bool { return !online() })
	must(t, k16.Heartbeat(ctx, "k16", hub.HeartbeatRequest{}))
	if !online() {
		t.Fatal("heartbeat did not bring the box back")
	}
	evs, err := m.st.ListEvents(ctx, 0, 0, store.EventFilter{Kinds: []string{"box.offline", "box.online"}})
	must(t, err)
	if len(evs) != 2 || evs[0].Kind != "box.offline" || evs[1].Kind != "box.online" {
		t.Fatalf("presence events %+v", evs)
	}

	// A stale box revoked mid-sweep stays revoked.
	m.clk.Add(2 * time.Minute)
	must(t, m.op.DeleteBox(ctx, "k16"))
	time.Sleep(50 * time.Millisecond)
	if _, err := m.st.GetBox(ctx, "k16"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoked box after sweeps: %v", err)
	}
}

func TestListenRefusesOpenBind(t *testing.T) {
	t.Parallel()
	st, err := store.OpenMemory()
	must(t, err)
	defer st.Close()
	for _, addr := range []string{"0.0.0.0:0", ":0", "192.168.1.5:3774"} {
		srv, err := hub.New(hub.Config{Store: st, Listen: addr})
		must(t, err)
		if err := srv.ListenAndServe(ctx); err == nil || !strings.Contains(err.Error(), "TLS") {
			t.Errorf("listen %s without TLS: %v", addr, err)
		}
	}
}
