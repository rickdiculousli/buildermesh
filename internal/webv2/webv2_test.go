package webv2

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// clock is a settable hub clock.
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

func newStore(t *testing.T) (*store.Store, *clock) {
	t.Helper()
	st, err := store.OpenMemory()
	must(t, err)
	t.Cleanup(func() { st.Close() })
	clk := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	st.Now = clk.Now
	return st, clk
}

func get(t *testing.T, h http.Handler, host, path string, v any) int {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if v != nil && rec.Code == http.StatusOK {
		must(t, json.Unmarshal(rec.Body.Bytes(), v))
	}
	return rec.Code
}

func TestHostAllowlist(t *testing.T) {
	t.Parallel()
	st, _ := newStore(t)
	h := Handler(st, Options{AllowedHosts: []string{"k16.tail1234.ts.net"}})
	for host, want := range map[string]int{
		"evil.example:3774":           http.StatusForbidden,
		"evil.example":                http.StatusForbidden,
		"127.0.0.1.evil.example:3774": http.StatusForbidden,
		"127.0.0.1:3774":              http.StatusOK,
		"localhost:3774":              http.StatusOK,
		"[::1]:3774":                  http.StatusOK,
		"k16.tail1234.ts.net:3774":    http.StatusOK,
	} {
		for _, path := range []string{"/", "/app.js", "/api/overview"} {
			if got := get(t, h, host, path, nil); got != want {
				t.Errorf("Host %s GET %s: %d, want %d", host, path, got, want)
			}
		}
	}
	req := httptest.NewRequest("POST", "/api/overview", nil)
	req.Host = "127.0.0.1:3774"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/overview: %d, want 405", rec.Code)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("CSP %q", csp)
	}
}

// seed is a mesh with a live lead and its executors, a stuck lead, a
// finished lead, a pending approval, three boxes and some routine jobs.
func seed(t *testing.T, st *store.Store, clk *clock, repoDir string) {
	t.Helper()
	ctx := context.Background()
	now := clk.Now()
	must(t, st.UpsertBox(ctx, store.Box{Name: "k16", Role: "worker", OS: "linux", Version: "v2.0.0", Online: true, T3ExpiresAt: now.Add(30 * 24 * time.Hour)}))
	must(t, st.UpsertBox(ctx, store.Box{Name: "mac", Role: "admin", OS: "darwin", Online: true, T3ExpiresAt: now.Add(2 * 24 * time.Hour)}))
	must(t, st.UpsertBox(ctx, store.Box{Name: "win", Role: "secure", OS: "windows", Online: false, T3ExpiresAt: now.Add(-time.Hour)}))
	must(t, st.HeartbeatBox(ctx, store.Heartbeat{Box: "k16", Metrics: &store.BoxMetrics{CPUPct: 12.5,
		MemUsedBytes: 1, MemTotalBytes: 4, DiskUsedBytes: 3, DiskTotalBytes: 4}}))
	must(t, st.UpsertRepo(ctx, store.Repo{Name: "alpha", Path: repoDir, Mode: "ship"}))

	for _, n := range []store.Node{
		{Path: "alpha-7", Role: "lead", Repo: "alpha", SpecID: 7, Host: "k16", Branch: "spec-7", State: store.Working, HoldGate: "land", ReadyPhase: "queued", RunnerThread: "th-1"},
		{Path: "alpha-7.1", Role: "executor", Parent: "alpha-7", Repo: "alpha", Host: "k16", Branch: "spec-7-a", State: store.Asking, StateText: "which flag?"},
		{Path: "alpha-7.2", Role: "executor", Parent: "alpha-7", Repo: "alpha", Host: "k16", State: store.Done},
		{Path: "alpha-8", Role: "lead", Repo: "alpha", SpecID: 8, Host: "mac", State: store.Blocked, StateText: "needs a key"},
		{Path: "alpha-9", Role: "lead", Repo: "alpha", SpecID: 9, Host: "mac", State: store.Done},
	} {
		_, err := st.CreateNode(ctx, n)
		must(t, err)
	}
	_, err := st.CreateApproval(ctx, store.Approval{ID: "ab12", Box: "win", Kind: "level", Target: "alpha", Summary: "fast-forward alpha to 1234abcd"})
	must(t, err)

	_, err = st.EnqueueJob(ctx, store.Job{Queue: "routine.verify", Repo: "alpha", CommitSHA: "aaaaaaaaaaaa", Requester: "alpha-7"})
	must(t, err)
	_, err = st.EnqueueJob(ctx, store.Job{Queue: "box.k16", Requester: "operator"})
	must(t, err)
	_, err = st.EnqueueJob(ctx, store.Job{Queue: "routine.review", Repo: "alpha", Requester: "alpha-7"})
	must(t, err)
	j, ok, err := st.ClaimJob(ctx, "routine.review", "box:k16", 0)
	if !ok {
		t.Fatal("no review job to claim")
	}
	must(t, err)
	clk.Add(90 * time.Second)
	must(t, st.CompleteJob(ctx, j.ID, "box:k16", store.JobFail, "2 findings", ""))
}

func writeSpecs(t *testing.T, dir string) {
	t.Helper()
	p := filepath.Join(dir, "docs", "proposals")
	must(t, os.MkdirAll(p, 0o755))
	for name, body := range map[string]string{
		"007-console.md": "---\nid: 7\ntitle: Live console\nstatus: proposed\nsize: M\n---\n\n# Live console\n\nBody of seven.\n",
		"008-keys.md":    "---\nid: 8\ntitle: Keys\nstatus: accepted\n---\nBody.\n",
		"009-old.md":     "---\nid: 9\ntitle: Old\nstatus: done\n---\n",
		"010-idea.md":    "---\nid: 10\ntitle: Idea\nstatus: proposed\n---\n",
		"README.md":      "# Proposals\n",
	} {
		must(t, os.WriteFile(filepath.Join(p, name), []byte(body), 0o644))
	}
}

func TestOverview(t *testing.T) {
	t.Parallel()
	st, clk := newStore(t)
	dir := t.TempDir()
	writeSpecs(t, dir)
	seed(t, st, clk, dir)
	h := Handler(st, Options{ThreadURL: func(n store.Node) string {
		if n.RunnerThread == "" {
			return "javascript:alert(1)" // refused: not http(s)
		}
		return "https://t3.example/thread/" + n.RunnerThread
	}})
	var o overviewJSON
	if code := get(t, h, "127.0.0.1:3774", "/api/overview", &o); code != http.StatusOK {
		t.Fatalf("overview: %d", code)
	}

	kinds := map[string][]string{}
	for _, n := range o.NeedsYou {
		kinds[n.Kind] = append(kinds[n.Kind], n.Title)
	}
	for kind, want := range map[string]string{"asking": "alpha-7.1", "blocked": "alpha-8", "approval": "level alpha",
		"t3_expiring": "mac: T3 sign-in expires soon", "t3_expired": "win: T3 sign-in expired", "offline": "win is offline"} {
		if !slices.Contains(kinds[kind], want) {
			t.Errorf("needs you %s lacks %q: %+v", kind, want, o.NeedsYou)
		}
	}
	if len(kinds["t3_expiring"]) != 1 {
		t.Errorf("only mac's T3 sign-in is under 7 days: %v", kinds["t3_expiring"])
	}
	for _, n := range o.NeedsYou {
		if n.Kind == "approval" && n.Command != "bmesh box approve ab12" {
			t.Errorf("approval command %q", n.Command)
		}
	}

	if len(o.Boxes) != 3 || o.Boxes[0].Name != "k16" || o.Boxes[0].CPUPct == nil || *o.Boxes[0].CPUPct != 12.5 ||
		*o.Boxes[0].MemPct != 25 || *o.Boxes[0].DiskPct != 75 || o.Boxes[1].CPUPct != nil {
		t.Errorf("boxes %+v", o.Boxes)
	}

	if len(o.Leads) != 1 || o.Leads[0].Repo != "alpha" || len(o.Leads[0].Leads) != 2 {
		t.Fatalf("leads %+v", o.Leads)
	}
	l := o.Leads[0].Leads[0]
	if l.Path != "alpha-7" || l.HoldGate != "land" || l.ReadyPhase != "queued" || l.T3URL != "https://t3.example/thread/th-1" ||
		len(l.Executors) != 2 || l.Executors[0].Path != "alpha-7.1" || l.Executors[0].State != "asking" {
		t.Errorf("lead tree %+v", l)
	}
	if l.Executors[0].T3URL != "" {
		t.Errorf("non-http T3 URL kept: %q", l.Executors[0].T3URL)
	}

	if len(o.Routines.Active) != 1 || o.Routines.Active[0].Kind != "verify" || o.Routines.Active[0].Status != "queued" {
		t.Errorf("active routines %+v", o.Routines.Active)
	}
	if len(o.Routines.Recent) != 1 || o.Routines.Recent[0].Kind != "review" || o.Routines.Recent[0].Status != "fail" || o.Routines.Recent[0].Seconds != 90 {
		t.Errorf("recent routines %+v", o.Routines.Recent)
	}

	status := map[int]specJSON{}
	for _, s := range o.Specs {
		status[s.ID] = s
	}
	if len(o.Specs) != 4 || status[7].Status != "building" || status[7].Lead != "alpha-7" || status[7].Title != "Live console" ||
		status[8].Status != "building" || status[9].Status != "done" || status[10].Status != "proposed" || status[10].Lead != "" {
		t.Errorf("specs %+v", o.Specs)
	}
}

func TestLeadDetail(t *testing.T) {
	t.Parallel()
	st, clk := newStore(t)
	dir := t.TempDir()
	writeSpecs(t, dir)
	seed(t, st, clk, dir)
	ctx := context.Background()
	for i := 0; i < 60; i++ {
		_, _, err := st.SendInbox(ctx, store.InboxMsg{To: "alpha-7", From: "operator", Kind: "message", Body: "msg"})
		must(t, err)
	}
	_, _, err := st.SendInbox(ctx, store.InboxMsg{To: "alpha-7", From: "alpha-7.1", Kind: "report", Body: "last"})
	must(t, err)
	_, _, err = st.SendInbox(ctx, store.InboxMsg{To: "alpha-8", From: "operator", Kind: "message", Body: "other lead"})
	must(t, err)
	_, _, err = st.TransitionNode(ctx, store.Transition{Path: "alpha-7.1", To: store.Working, Actor: "alpha-7.1", Kind: "progress", Text: "on it"})
	must(t, err)
	_, _, err = st.AppendEvent(ctx, store.Event{From: "box:k16", Kind: "noise", PayloadJSON: `{"node":"alpha-70"}`})
	must(t, err)
	_, _, err = st.AppendEvent(ctx, store.Event{From: "alpha-7", Kind: "ready", Text: "landing"})
	must(t, err)

	h := Handler(st, Options{})
	var d leadDetail
	if code := get(t, h, "localhost", "/api/lead/alpha-7", &d); code != http.StatusOK {
		t.Fatalf("lead: %d", code)
	}
	if d.Node.Path != "alpha-7" || len(d.Node.Executors) != 2 || d.Node.Executors[0].State != "working" {
		t.Errorf("node %+v", d.Node)
	}
	if d.Spec == nil || d.Spec.ID != 7 || !strings.Contains(d.Spec.Text, "Body of seven.") {
		t.Errorf("spec %+v", d.Spec)
	}
	if len(d.Inbox) != detailRows || d.Inbox[0].Body != "last" || !d.Inbox[0].Unread {
		t.Errorf("inbox: %d rows, newest %+v", len(d.Inbox), d.Inbox[0])
	}
	var evs []string
	for _, e := range d.Events {
		evs = append(evs, e.Kind+":"+e.Node)
	}
	if !slices.Equal(evs, []string{"ready:alpha-7", "progress:alpha-7.1"}) {
		t.Errorf("events newest first, only the tree's: %v", evs)
	}

	if code := get(t, h, "localhost", "/api/lead/nope-1", nil); code != http.StatusNotFound {
		t.Errorf("missing node: %d", code)
	}
	if code := get(t, h, "localhost", "/api/lead/Bad%20Path", nil); code != http.StatusBadRequest {
		t.Errorf("bad path: %d", code)
	}
}

func TestTailSeq(t *testing.T) {
	t.Parallel()
	st, _ := newStore(t)
	ctx := context.Background()
	for n := int64(0); n <= 40; n++ {
		got, err := tailSeq(ctx, st)
		must(t, err)
		if got != n {
			t.Fatalf("after %d events tailSeq is %d", n, got)
		}
		_, _, err = st.AppendEvent(ctx, store.Event{From: "operator", Kind: "x"})
		must(t, err)
	}
}

func TestStream(t *testing.T) {
	t.Parallel()
	st, _ := newStore(t)
	ctx := context.Background()
	_, _, err := st.AppendEvent(ctx, store.Event{From: "operator", Kind: "old"})
	must(t, err)
	srv := httptest.NewServer(Handler(st, Options{PollEvery: 10 * time.Millisecond}))
	t.Cleanup(srv.Close)
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(cctx, "GET", srv.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	sc := bufio.NewScanner(resp.Body)
	next := func() (event, data string) {
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				event = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			} else if line == "" && event != "" {
				return event, data
			}
		}
		t.Fatalf("stream ended: %v", sc.Err())
		return
	}
	if ev, data := next(); ev != "hello" || data != `{"seq":1}` {
		t.Fatalf("first frame %s %s", ev, data)
	}
	_, _, err = st.AppendEvent(ctx, store.Event{From: "alpha-7", Kind: "progress", Text: "secret text"})
	must(t, err)
	ev, data := next()
	if ev != "change" || data != `{"kind":"progress","node":"alpha-7","seq":2}` {
		t.Fatalf("change frame %s %s (no replay of seq 1, no text)", ev, data)
	}
}

// TestPageIsDOMSafe: the page builds its DOM from text only, and loads
// nothing inline.
func TestPageIsDOMSafe(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function"} {
		if strings.Contains(string(appJS), bad) {
			t.Errorf("app.js uses %s", bad)
		}
	}
	if regexp.MustCompile(`<script(?:\s[^>]*)?>\s*[^<\s]`).Match(indexHTML) || strings.Contains(string(indexHTML), "style=") {
		t.Error("index.html carries inline script or style")
	}
	if !strings.Contains(string(appJS), `/^https?:\/\//i`) || !strings.Contains(string(appJS), "noopener") {
		t.Error("app.js links T3 URLs without the http(s) check or rel=noopener")
	}
}

// TestGrafanaDashboard: contrib/grafana/dashboard.json parses, and its
// queries name exactly the metric families the hub's GET /metrics serves.
func TestGrafanaDashboard(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("..", "..", "contrib", "grafana", "dashboard.json"))
	must(t, err)
	var dash struct {
		UID    string `json:"uid"`
		Panels []struct {
			Type    string `json:"type"`
			Title   string `json:"title"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	must(t, json.Unmarshal(b, &dash))
	if dash.UID == "" || len(dash.Panels) == 0 {
		t.Fatal("dashboard has no uid or panels")
	}

	st, _ := newStore(t)
	srv, err := hub.New(hub.Config{Store: st})
	must(t, err)
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Host = "127.0.0.1"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics: %d", rec.Code)
	}
	served := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^# TYPE (\S+) `).FindAllStringSubmatch(rec.Body.String(), -1) {
		served[m[1]] = false
	}
	name := regexp.MustCompile(`\bbmesh_[a-z0-9_]+`)
	for _, p := range dash.Panels {
		for _, tg := range p.Targets {
			for _, n := range name.FindAllString(tg.Expr, -1) {
				if _, ok := served[n]; !ok {
					t.Errorf("panel %q queries %s, which /metrics doesn't serve", p.Title, n)
				}
				served[n] = true
			}
		}
	}
	for n, used := range served {
		if !used {
			t.Errorf("/metrics serves %s, which no panel shows", n)
		}
	}
}

func TestHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clk := newStore(t)
	clk.Add(5 * time.Minute) // inside a 15m bucket so now and now-2m share one bucket
	now := clk.Now()
	must(t, st.UpsertBox(ctx, store.Box{Name: "k16", Role: "worker", OS: "linux", Version: "v1"}))
	must(t, st.UpsertBox(ctx, store.Box{Name: "mac", Role: "admin", OS: "darwin", Version: "v1"}))
	// Two samples in the same 15m bucket average cleanly; an earlier bucket stays separate.
	must(t, st.HeartbeatBox(ctx, store.Heartbeat{Box: "k16",
		Metrics: &store.BoxMetrics{CPUPct: 20, MemUsedBytes: 4, MemTotalBytes: 8, DiskUsedBytes: 5, DiskTotalBytes: 10},
		Backfill: []store.BoxMetrics{
			{At: now.Add(-2 * time.Minute), CPUPct: 40, MemUsedBytes: 4, MemTotalBytes: 8, DiskUsedBytes: 5, DiskTotalBytes: 10},
			{At: now.Add(-2 * time.Hour), CPUPct: 10, MemUsedBytes: 2, MemTotalBytes: 8, DiskUsedBytes: 5, DiskTotalBytes: 10},
		},
	}))
	_, _, err := st.AppendEvent(ctx, store.Event{From: "box:k16", Kind: "landed"})
	must(t, err)
	finishJob := func(queue string, status store.JobStatus) {
		j, err := st.EnqueueJob(ctx, store.Job{Queue: queue, Repo: "app", Requester: "app-001"})
		must(t, err)
		_, ok, err := st.ClaimJob(ctx, queue, "box:k16", time.Minute)
		must(t, err)
		if !ok {
			t.Fatalf("claim %s: none", queue)
		}
		must(t, st.CompleteJob(ctx, j.ID, "box:k16", status, string(status), ""))
	}
	finishJob("routine.verify", store.JobOK)
	finishJob("routine.review", store.JobFail)
	finishJob("box.k16", store.JobOK)
	_, err = st.AddUsage(ctx, store.Usage{Box: "k16", Model: "sonnet", InputTokens: 100, OutputTokens: 50, CostUSD: 0.10})
	must(t, err)
	_, err = st.AddUsage(ctx, store.Usage{Box: "k16", Model: "opus", InputTokens: 200, OutputTokens: 100, CacheReadTokens: 50, CostUSD: 1.25})
	must(t, err)

	h := Handler(st, Options{})
	if code := get(t, h, "evil.example", "/api/history", nil); code != http.StatusForbidden {
		t.Fatalf("evil host /api/history: %d, want 403", code)
	}
	if code := get(t, h, "127.0.0.1:3774", "/api/history?range=30d", nil); code != http.StatusBadRequest {
		t.Fatalf("30d range: %d, want 400", code)
	}

	var out historyJSON
	if code := get(t, h, "127.0.0.1:3774", "/api/history", &out); code != http.StatusOK {
		t.Fatalf("GET /api/history: %d", code)
	}
	if out.Range != "24h" || len(out.Activity) != 24 {
		t.Fatalf("range=%q activity=%d", out.Range, len(out.Activity))
	}
	if out.Summary.BoxCount != 2 || out.Summary.SampleCount != 3 || out.Summary.Landings != 1 ||
		out.Summary.RoutinesOK != 1 || out.Summary.RoutinesFail != 1 || out.Summary.RoutinesTotal != 2 ||
		out.Summary.Tokens != 500 || out.Summary.CostUSD < 1.34 || out.Summary.CostUSD > 1.36 {
		t.Fatalf("summary = %+v", out.Summary)
	}
	if len(out.Models) != 2 || out.Models[0].Model != "opus" || out.Models[1].Model != "sonnet" {
		t.Fatalf("models = %+v", out.Models)
	}
	if len(out.Boxes) != 2 || out.Boxes[0].Name != "k16" || len(out.Boxes[0].Points) != 2 {
		t.Fatalf("boxes = %+v", out.Boxes)
	}
	// Latest bucket averaged 20% and 40% -> 30%.
	if p := out.Boxes[0].Points[1].CPUPct; p == nil || *p != 30 {
		t.Fatalf("averaged cpu = %v, want 30", p)
	}

	var out1h historyJSON
	if code := get(t, h, "localhost", "/api/history?range=1h", &out1h); code != http.StatusOK || out1h.Range != "1h" ||
		len(out1h.Activity) != 12 || out1h.MetricStep != 60 || out1h.ActivityStep != 300 {
		t.Fatalf("1h: code=%d range=%q len=%d mStep=%d aStep=%d", code, out1h.Range, len(out1h.Activity), out1h.MetricStep, out1h.ActivityStep)
	}
	lastAct := out1h.Activity[len(out1h.Activity)-1]
	if lastAct.ByModel["opus"] != 350 || lastAct.ByModel["sonnet"] != 150 {
		t.Fatalf("1h last bucket by_model = %+v, want opus=350 sonnet=150", lastAct.ByModel)
	}

	var out7d historyJSON
	if code := get(t, h, "localhost", "/api/history?range=7d", &out7d); code != http.StatusOK || out7d.Range != "7d" || len(out7d.Activity) != 7 {
		t.Fatalf("7d: code=%d range=%q len=%d", code, out7d.Range, len(out7d.Activity))
	}
}
