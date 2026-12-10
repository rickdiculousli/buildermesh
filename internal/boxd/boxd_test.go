package boxd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/level"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func head(t testing.TB, dir string) string { return run(t, dir, "rev-parse", "HEAD") }

// announce has the operator tell the mesh repo landed, as a lander would.
func (e *env) announce(repo string) {
	e.t.Helper()
	_, err := e.op.AppendEvent(bg, hub.AppendEventRequest{Kind: "repo.landed", PayloadJSON: mustJSON(map[string]string{"repo": repo})})
	must(e.t, err)
}

// landedEvents is the repo.landed events in the hub's log.
func (e *env) landedEvents() []store.Event {
	e.t.Helper()
	evs, err := e.st.ListEvents(bg, 0, 1000, store.EventFilter{Kinds: []string{"repo.landed"}})
	must(e.t, err)
	return evs
}

func (e *env) job(id string) store.Job {
	e.t.Helper()
	j, err := e.op.GetJob(bg, id)
	must(e.t, err)
	return j
}

func (e *env) finished(id string) store.Job {
	e.t.Helper()
	var j store.Job
	eventually(e.t, "job "+id+" to finish", func() bool {
		j = e.job(id)
		return j.Status == store.JobOK || j.Status == store.JobFail
	})
	return j
}

func (e *env) enqueue(j store.Job) string {
	e.t.Helper()
	j, err := e.op.Enqueue(bg, j)
	must(e.t, err)
	return j.ID
}

// A repo added on the hub reaches the running daemon live: the leveler
// clones it and the routine worker runs its kind, fetching only then, and
// answers a repeat of a deterministic kind from its record.
func TestLiveRegistryReachesLevelerAndRoutines(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	bare, dev := e.origin("tool")
	sha := commit(t, dev, ".bmesh/routines/check.toml", "command = \"echo checked\"\ndeterministic = true\n", "kind")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	cfg := e.config()
	cfg.RoutinesEnabled = true
	e.start(cfg)
	dir := filepath.Join(e.home(), "repos", "tool")
	e.putRepo(store.Repo{Name: "tool", Path: "~/repos/tool", Mode: "ship", Remote: bare, AutoClone: true, RoutinesJSON: `["check"]`})
	eventually(t, "the new repo cloned", func() bool { return isCheckout(dir) })

	j := e.finished(e.enqueue(store.Job{Queue: "routine.check", Repo: "tool", CommitSHA: sha, PayloadJSON: `{"Args":["a1"]}`}))
	if j.Status != store.JobOK || !strings.Contains(j.Output, "checked a1") || j.ResultKey == "" {
		t.Fatalf("first job: %+v", j)
	}
	tree := run(t, dir, "rev-parse", sha+"^{tree}")
	res, ok, err := e.op.FindResult(bg, "check", tree, ArgsHash([]string{"a1"}))
	must(t, err)
	if !ok || res.RecordedBy != "box:k16" || !res.OK {
		t.Fatalf("result %+v ok %v", res, ok)
	}
	again := e.finished(e.enqueue(store.Job{Queue: "routine.check", Repo: "tool", CommitSHA: sha, PayloadJSON: `{"Args":["a1"]}`}))
	if again.Status != store.JobOK || !strings.HasPrefix(again.Output, "recorded by box:k16") {
		t.Fatalf("repeat job not answered from its record: %+v", again)
	}
	if wts := run(t, dir, "worktree", "list"); strings.Count(wts, "\n") != 0 {
		t.Fatalf("routine worktrees left behind:\n%s", wts)
	}
	unknown := e.finished(e.enqueue(store.Job{Queue: "routine.check", Repo: "nope", CommitSHA: sha}))
	if unknown.Status != store.JobFail || !strings.Contains(unknown.Output, "not in the registry") {
		t.Fatalf("job for an unknown repo: %+v", unknown)
	}
}

// The heartbeat reports each repo as the disk holds it, never an absent
// one as cloned, and the box's metrics reach /metrics.
func TestPresenceReportsDiskAndMetrics(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("here")
	dir := e.clone(bare, "here")
	e.putRepo(store.Repo{Name: "here", Path: "~/repos/here", Mode: "ship", Remote: bare})
	e.putRepo(store.Repo{Name: "absent", Path: "~/repos/absent", Mode: "ship", Remote: bare})
	e.join(false)
	e.start(e.config())
	var repos map[string]RepoStatus
	eventually(t, "a heartbeat with both repos", func() bool {
		b, err := e.st.GetBox(bg, e.name)
		must(t, err)
		repos = nil
		_ = json.Unmarshal([]byte(b.ReposJSON), &repos)
		return len(repos) == 2
	})
	if h := repos["here"]; !h.Cloned || h.Head != head(t, dir) || h.Branch != "main" || h.Dirty {
		t.Fatalf("here: %+v", h)
	}
	if a := repos["absent"]; a.Cloned || a.Head != "" {
		t.Fatalf("absent reported cloned: %+v", a)
	}
	resp, err := http.Get(e.ts.URL + "/metrics")
	must(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{`bmesh_box_cpu_percent{box="k16"}`, `bmesh_box_memory_total_bytes{box="k16"}`, `bmesh_box_online{box="k16"} 1`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("/metrics lacks %s:\n%s", want, body)
		}
	}
}

// A worker box fast-forwards its clean checkout when the hub says the repo
// landed, without waiting for its tick.
func TestLevelsOnLanded(t *testing.T) {
	e := newEnv(t, "worker")
	bare, dev := e.origin("app")
	dir := e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	var levels atomic.Int32
	cfg := e.config()
	cfg.Level = func(ctx context.Context, req level.Request) level.Outcome {
		levels.Add(1)
		return level.Level(ctx, req)
	}
	e.start(cfg)
	eventually(t, "the start pass", func() bool { return levels.Load() > 0 })
	time.Sleep(200 * time.Millisecond) // the stream's connect pass, if separate
	before := levels.Load()
	sha := commit(t, dev, "b.txt", "b\n", "second")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	e.announce("app")
	eventually(t, "the checkout at the landed commit", func() bool { return head(t, dir) == sha })
	if levels.Load() <= before {
		t.Fatal("moved without a level pass")
	}
}

// pendingLevel waits for the secure box's pending level approval for sha.
func (e *env) pendingLevel(repo, sha string) store.Approval {
	e.t.Helper()
	var got store.Approval
	eventually(e.t, "a level approval for "+selfupdate.Short(sha), func() bool {
		as, err := e.st.ListApprovals(bg, e.name, store.ApprovalPending)
		must(e.t, err)
		for _, a := range as {
			var p hub.LevelApproval
			_ = json.Unmarshal([]byte(a.PayloadJSON), &p)
			if a.Kind == "level" && a.Target == repo && p.SHA == sha {
				got = a
				return true
			}
		}
		return false
	})
	return got
}

type shaLog struct {
	mu   sync.Mutex
	shas []string
}

func (l *shaLog) add(s string) { l.mu.Lock(); l.shas = append(l.shas, s); l.mu.Unlock() }
func (l *shaLog) has(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.shas, s)
}
func (l *shaLog) len() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.shas) }

// A secure box never moves or syncs a plugin-bearing repo on its own: it
// raises a level approval and waits until the human's key approves it,
// then fast-forwards to the commit approved and syncs its plugins.
func TestSecureHoldsForApproval(t *testing.T) {
	e := newEnv(t, "secure")
	bare, dev := e.origin("tools")
	dir := e.clone(bare, "tools")
	head0 := head(t, dir)
	e.putRepo(store.Repo{Name: "tools", Path: "~/repos/tools", Mode: "ship", Remote: bare, PluginsJSON: `["*"]`})
	e.join(true)
	synced := &shaLog{}
	cfg := e.config()
	cfg.ApprovalPubKey = e.appPub
	cfg.LoadsPlugins = func(context.Context, string) bool { return true }
	cfg.SyncRepoPlugins = func(_ context.Context, o plugin.SyncOptions) ([]string, error) {
		if o.Repo != "tools" || o.RepoDir != dir || !slices.Equal(o.Plugins, []string{"*"}) {
			t.Errorf("sync options %+v", o)
		}
		synced.add(o.CommitSHA)
		return nil, nil
	}
	e.start(cfg)

	a1 := e.pendingLevel("tools", head0)
	if synced.len() != 0 {
		t.Fatal("synced plugins before approval")
	}
	must(t, e.approval.ApproveLevel(bg, a1, e.appPriv))
	eventually(t, "plugins synced at the approved HEAD", func() bool { return synced.has(head0) })

	head1 := commit(t, dev, "plugins/x/SKILL.md", "x\n", "plugin change")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	e.announce("tools")
	a2 := e.pendingLevel("tools", head1)
	time.Sleep(100 * time.Millisecond)
	if h := head(t, dir); h != head0 || synced.has(head1) {
		t.Fatalf("moved to %s before approval", h)
	}
	must(t, e.approval.ApproveLevel(bg, a2, e.appPriv))
	eventually(t, "fast-forwarded and synced once approved", func() bool { return head(t, dir) == head1 && synced.has(head1) })
	as, err := e.st.ListApprovals(bg, e.name, "")
	must(t, err)
	if len(as) != 2 {
		t.Fatalf("want one approval per commit, got %d: %+v", len(as), as)
	}
}

// A hub node this box never started is never polled, woken, landed or
// stopped here, whatever thread or landing request it claims (F-01); the
// box's own session still is.
func TestForgedNodeIsIgnored(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	var lands atomic.Int32
	cfg := e.config()
	cfg.Runner, cfg.PollEvery = fr, 30*time.Millisecond
	cfg.Land = func(context.Context, LandRequest) (LandResult, error) { lands.Add(1); return LandResult{}, nil }
	_, err := e.op.CreateNode(bg, store.Node{Path: "evil", Role: "lead", Host: e.name, Repo: "app", RunnerKind: "t3",
		RunnerThread: "forged-thread", State: store.Working, ReadyPhase: "queued"})
	must(t, err)
	_, err = e.op.Send(bg, "evil", hub.InboxRequest{Body: "wake up"})
	must(t, err)
	_, err = e.box.CreateNode(bg, store.Node{Path: "good", Role: "lead", Repo: "app", RunnerKind: "t3", RunnerThread: "good-thread", State: store.Working})
	must(t, err)
	must(t, LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}.Save(LocalNode{Path: "good", Role: "lead", Repo: "app", RunnerKind: "t3", RunnerThread: "good-thread"}))
	e.start(cfg)
	_, err = e.op.Send(bg, "good", hub.InboxRequest{Body: "hello"})
	must(t, err)
	eventually(t, "the box's own session woken", func() bool { return fr.has("send good-thread") })
	stop := e.finished(e.enqueue(store.Job{Queue: "box.k16", PayloadJSON: `{"Op":"stop","Node":"evil"}`}))
	if stop.Status != store.JobFail || !strings.Contains(stop.Output, "not a session") {
		t.Fatalf("stop of the forged node: %+v", stop)
	}
	eventually(t, "several polls", func() bool {
		n := 0
		for _, c := range fr.Calls() {
			if c == "status good-thread" {
				n++
			}
		}
		return n >= 3
	})
	for _, c := range fr.Calls() {
		if strings.Contains(c, "forged") {
			t.Fatalf("acted on the forged node: %q", c)
		}
	}
	if lands.Load() != 0 {
		t.Fatal("landed the forged node")
	}
	if n, _ := e.op.GetNode(bg, "evil"); n.State != store.Working || n.ReadyPhase != "queued" {
		t.Fatalf("forged node touched: %+v", n)
	}
}

// The lander holds a lead whose hold lands mid-landing (rechecked right
// before the push), resumes once the hold is lifted, then marks it landed
// and done, tells the mesh and the lead.
func TestLanderRechecksHoldThenLands(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	var calls atomic.Int32
	wt := filepath.Join(e.root, "wt", "app", "lead1")
	cfg := e.config()
	cfg.Runner, cfg.PollEvery = fr, 30*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		if req.Node.Worktree != wt || req.Repo.Name != "app" || req.RepoPath != filepath.Join(e.home(), "repos", "app") {
			return LandResult{}, errors.New("wrong landing request")
		}
		if calls.Add(1) == 1 {
			must(t, e.op.Hold(bg, "lead1", "now", "operator looks first"))
		}
		if err := req.BeforePush(ctx); err != nil {
			return LandResult{}, err
		}
		return LandResult{SHA: "abc1234def", Text: "landed spec 42"}, nil
	}
	_, err := e.box.CreateNode(bg, store.Node{Path: "lead1", Role: "lead", Repo: "app", Family: "app-fix-1", RunnerKind: "t3", RunnerThread: "lead1-thread", State: store.Working})
	must(t, err)
	_, err = e.box.CreateNode(bg, store.Node{Path: "app-fix-1", Role: "fixer", Repo: "app", Family: "app-build-1", RunnerKind: "t3", RunnerThread: "fix-thread", State: store.Working})
	must(t, err)
	must(t, LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}.Save(LocalNode{Path: "lead1", Role: "lead", Repo: "app", Family: "app-fix-1",
		Worktree: wt, Branch: "lead1", RunnerKind: "t3", RunnerThread: "lead1-thread"}))
	must(t, LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}.Save(LocalNode{Path: "app-fix-1", Role: "fixer", Repo: "app", Family: "app-build-1",
		RunnerKind: "t3", RunnerThread: "fix-thread"}))
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))
	node := func() store.Node { n, err := e.op.GetNode(bg, "lead1"); must(t, err); return n }
	eventually(t, "the lead held before its push", func() bool { return node().State == store.Held })
	if calls.Load() != 1 {
		t.Fatalf("land ran %d times while held", calls.Load())
	}
	must(t, e.op.Release(bg, "lead1"))
	eventually(t, "the lead landed", func() bool { n := node(); return n.State == store.Done && n.ReadyPhase == "landed" })
	if evs := e.landedEvents(); len(evs) != 1 || evs[0].From != "box:k16" || !strings.Contains(evs[0].PayloadJSON, `"repo":"app"`) ||
		!strings.Contains(evs[0].PayloadJSON, "abc1234def") {
		t.Fatalf("repo.landed events %+v", evs)
	}
	eventually(t, "the lead told", func() bool { return fr.has("send lead1-thread landed: landed spec 42") })
	eventually(t, "its fixer told", func() bool { return fr.has("send fix-thread lead1 landed: landed spec 42") })
	if !slices.ContainsFunc(fr.Keys(), func(k string) bool { return strings.HasPrefix(k, "lead1-thread tell:lead1:") }) {
		t.Fatalf("tell sent unkeyed: keys %v", fr.Keys())
	}
}

// Box RPC: a command queued for this box on the hub runs here, no SSH:
// build goes to the executor, stop to the session this box started.
func TestBoxRPC(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	fr := &fakeRunner{}
	var mu sync.Mutex
	var got []RPCRequest
	cfg := e.config()
	cfg.Runner = fr
	cfg.RPC = RPCFunc(func(_ context.Context, req RPCRequest) (string, error) {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
		return "started lead app-7", nil
	})
	_, err := e.box.CreateNode(bg, store.Node{Path: "lead2", Role: "lead", RunnerKind: "t3", RunnerThread: "t2", State: store.Working})
	must(t, err)
	must(t, LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}.Save(LocalNode{Path: "lead2", Role: "lead", RunnerKind: "t3", RunnerThread: "t2"}))
	e.start(cfg)

	id := e.enqueue(store.Job{Queue: "box.k16", PayloadJSON: `{"Op":"build","Repo":"app","Args":{"spec":7}}`})
	if j := e.finished(id); j.Status != store.JobOK || j.Output != "started lead app-7" {
		t.Fatalf("build: %+v", j)
	}
	mu.Lock()
	if len(got) != 1 || got[0].Op != "build" || got[0].Repo != "app" || got[0].Job.ID != id || string(got[0].Args) != `{"spec":7}` {
		t.Fatalf("executor got %+v", got)
	}
	mu.Unlock()
	if j := e.finished(e.enqueue(store.Job{Queue: "box.k16", PayloadJSON: `{"Op":"stop","Node":"lead2"}`})); j.Status != store.JobOK {
		t.Fatalf("stop: %+v", j)
	}
	if n, _ := e.op.GetNode(bg, "lead2"); n.State != store.Stopped || !fr.has("interrupt t2") || !fr.has("forget t2") {
		t.Fatalf("stop left %+v, runner %v", n, fr.Calls())
	}
	if j := e.finished(e.enqueue(store.Job{Queue: "box.k16", PayloadJSON: `{"Op":"rm-rf"}`})); j.Status != store.JobFail {
		t.Fatalf("unknown command: %+v", j)
	}
}

// Auto-prune removes a done session's clean, merged worktree inside the
// worktrees root and forgets it, and keeps one outside the root.
func TestAutoPruneRespectsContainment(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	dir := e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	cfg := e.config()
	cfg.Runner, cfg.PruneEvery = fr, 30*time.Millisecond
	cfg.Now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	local := LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}
	wts := map[string]string{"old": filepath.Join(e.root, "wt", "app", "old"), "out": filepath.Join(e.root, "elsewhere", "out")}
	for path, wt := range wts {
		run(t, dir, "worktree", "add", "--quiet", "-b", "lead/"+path, wt, "main")
		_, err := e.box.CreateNode(bg, store.Node{Path: path, Role: "lead", Repo: "app", Branch: "lead/" + path, State: store.Working})
		must(t, err)
		_, err = e.box.Emit(bg, path, hub.EventRequest{State: store.Done, Kind: "done"})
		must(t, err)
		must(t, local.Save(LocalNode{Path: path, Role: "lead", Repo: "app", RepoPath: dir, Worktree: wt, Branch: "lead/" + path, RunnerThread: path + "-thread"}))
	}
	e.start(cfg)
	eventually(t, "the old worktree pruned and forgotten", func() bool {
		_, err := os.Stat(wts["old"])
		_, ok, _ := local.Load("old")
		_, herr := e.op.GetNode(bg, "old")
		return os.IsNotExist(err) && !ok && herr != nil
	})
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(wts["out"]); err != nil {
		t.Fatalf("worktree outside the root removed: %v", err)
	}
	if _, ok, _ := local.Load("out"); !ok {
		t.Fatal("forgot the session outside the root")
	}
	if strings.Contains(run(t, dir, "branch", "--list", "lead/old"), "lead/old") {
		t.Fatal("old branch kept")
	}
	if !fr.has("forget old-thread") || fr.has("forget out-thread") {
		t.Fatalf("runner forgets %v, want old-thread's only", fr.Calls())
	}
}

// The repo's host scaffolds a ship repo whose row changed: a commit on
// origin/main from a temporary worktree, setup then verify run, pushed under
// land.<repo>, announced so the checkout levels to it.
func TestScaffoldPushesToMain(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("ship1")
	dir := e.clone(bare, "ship1")
	e.putRepo(store.Repo{Name: "ship1", Path: "~/repos/ship1", Mode: "ship", Host: e.name, Remote: bare, VerifyJSON: `["test -f AGENTS.md && test -f installed"]`, SetupCmd: "touch installed"})
	e.join(false)
	d, _ := e.start(e.config())
	eventually(t, "the scaffold commit on origin/main", func() bool {
		return run(t, bare, "log", "-1", "--format=%s", "main") == "bmesh: scaffold ship1"
	})
	sha := run(t, bare, "rev-parse", "main")
	files := run(t, bare, "ls-tree", "-r", "--name-only", "main")
	for _, f := range []string{"AGENTS.md", ".bmesh/routines/verify.toml", ".bmesh/routines/review.toml"} {
		if !strings.Contains(files, f) {
			t.Fatalf("scaffold commit lacks %s:\n%s", f, files)
		}
	}
	eventually(t, "the record", func() bool { return d.ScaffoldRecords()["ship1"].Commit == sha })
	eventually(t, "the checkout levelled to the scaffold", func() bool { return head(t, dir) == sha })
	if evs := e.landedEvents(); len(evs) != 1 || evs[0].From != "box:k16" || !strings.Contains(evs[0].PayloadJSON, sha) {
		t.Fatalf("repo.landed events %+v", evs)
	}
	if nodes, err := e.op.ListNodes(bg, store.NodeFilter{}); err != nil || len(nodes) != 0 {
		t.Fatalf("the scaffold's announcement left nodes %+v (%v)", nodes, err)
	}
	if _, held, err := e.op.GetLease(bg, "land.ship1"); err != nil || held {
		t.Fatalf("land lease left held (%v)", err)
	}
	if wts := run(t, dir, "worktree", "list"); strings.Count(wts, "\n") != 0 {
		t.Fatalf("scaffold worktree left behind:\n%s", wts)
	}
}

type fakeUpdater struct {
	target, notice string
	mu             sync.Mutex
	installed      []string
	gate           func(selfupdate.Gate) error
}

func (f *fakeUpdater) Check(context.Context) (string, string, error) { return f.target, f.notice, nil }
func (f *fakeUpdater) Install(_ context.Context, target string, gate selfupdate.Gate) error {
	f.mu.Lock()
	f.installed = append(f.installed, target)
	f.mu.Unlock()
	return f.gate(gate)
}

// Every box, routines or not, writes its plugin at start and restarts onto
// a binary `bmesh update` swapped in; an auto-updating box gates and swaps
// the update itself; another writes update.txt.
func TestUpdaterRestarts(t *testing.T) {
	t.Parallel()
	t.Run("swap-in", func(t *testing.T) {
		e := newEnv(t, "secure")
		e.join(true)
		exe := filepath.Join(e.root, "bin", "bmesh")
		must(t, os.MkdirAll(filepath.Dir(exe), 0o755))
		must(t, os.WriteFile(exe, []byte("v1"), 0o755))
		var rev atomic.Value
		rev.Store("aaaaaaaa")
		var ensured atomic.Int32
		cfg := e.config()
		cfg.ExePath, cfg.Revision, cfg.UpdateEvery = exe, "aaaaaaaa1111", 20*time.Millisecond
		cfg.InstalledRevision = func(context.Context, string) string { return rev.Load().(string) }
		cfg.EnsurePlugin = func(context.Context) ([]string, error) { ensured.Add(1); return nil, nil }
		_, done := e.start(cfg)
		eventually(t, "the plugin written at start", func() bool { return ensured.Load() == 1 })
		rev.Store("bbbbbbbb")
		must(t, os.WriteFile(exe, []byte("v2, longer"), 0o755))
		select {
		case err := <-done:
			if !errors.Is(err, ErrRestart) {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no restart onto the swapped-in binary")
		}
	})
	t.Run("auto", func(t *testing.T) {
		e := newEnv(t, "worker")
		e.join(false)
		ok := filepath.Join(e.root, "ok.sh")
		must(t, os.WriteFile(ok, []byte("#!/bin/sh\n[ \"$1 $2\" = \"serve --check\" ]\n"), 0o755))
		fu := &fakeUpdater{target: "cccccccc2222", gate: func(g selfupdate.Gate) error { return g(ok) }}
		cfg := e.config()
		cfg.Updater, cfg.AutoUpdate = fu, true
		var reexec atomic.Int32
		cfg.Reexec = func() error { reexec.Add(1); return nil }
		_, done := e.start(cfg)
		select {
		case err := <-done:
			if !errors.Is(err, ErrRestart) || reexec.Load() != 1 || !slices.Equal(fu.installed, []string{"cccccccc2222"}) {
				t.Fatalf("Run: %v, reexec %d, installed %v", err, reexec.Load(), fu.installed)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no restart after the update")
		}
	})
	t.Run("notice", func(t *testing.T) {
		e := newEnv(t, "secure")
		e.join(true)
		fu := &fakeUpdater{target: "cccccccc2222", notice: "bmesh: v9.9.9 is out; run bmesh update"}
		cfg := e.config()
		cfg.Updater = fu
		e.start(cfg)
		eventually(t, "update.txt", func() bool { return selfupdate.ReadNotice(cfg.StateDir) == fu.notice })
		if len(fu.installed) != 0 {
			t.Fatal("a box that doesn't update itself installed")
		}
	})
}

func TestLocalNodes(t *testing.T) {
	t.Parallel()
	l := LocalNodes{Dir: filepath.Join(t.TempDir(), "local-nodes")}
	if _, ok, err := l.Load("a"); ok || err != nil {
		t.Fatalf("load of nothing: %v %v", ok, err)
	}
	must(t, l.Save(LocalNode{Path: "b.x", Worktree: "/w/b"}))
	must(t, l.Save(LocalNode{Path: "a", Worktree: "/w/a"}))
	ns, err := l.List()
	must(t, err)
	if len(ns) != 2 || ns[0].Path != "a" || ns[1].Worktree != "/w/b" {
		t.Fatalf("list %+v", ns)
	}
	for _, bad := range []string{"../x", "a/b", "", "operator", "A"} {
		if err := l.Save(LocalNode{Path: bad}); err == nil {
			t.Fatalf("saved %q", bad)
		}
	}
	must(t, l.Remove("a"))
	must(t, l.Remove("a"))
	if ns, _ := l.List(); len(ns) != 1 {
		t.Fatalf("after remove %+v", ns)
	}
}
