package boxd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/level"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// secureTools is a secure box with a plugin-bearing repo "tools" checked
// out, its approval key pinned, every plugin sync logged, and its HEAD's
// plugins approved; it returns the env, the config to start, the checkout,
// a dev clone of the origin and the sync log.
func secureTools(t *testing.T) (*env, Config, string, string, *shaLog) {
	e := newEnv(t, "secure")
	bare, dev := e.origin("tools")
	dir := e.clone(bare, "tools")
	e.putRepo(store.Repo{Name: "tools", Path: "~/repos/tools", Mode: "ship", Remote: bare, PluginsJSON: `["*"]`})
	e.join(true)
	synced := &shaLog{}
	cfg := e.config()
	cfg.ApprovalPubKey = e.appPub
	cfg.LoadsPlugins = func(context.Context, string) bool { return true }
	cfg.SyncRepoPlugins = func(_ context.Context, o plugin.SyncOptions) ([]string, error) {
		synced.add(o.CommitSHA)
		return nil, nil
	}
	return e, cfg, dir, dev, synced
}

// A local landing rebased onto a commit pushed from elsewhere is not this
// box's own move: a secure box at approved A, with a plugin change B pushed
// from another box and a local lead's C landed on top of B, raises an
// approval for C rather than fast-forwarding A to C, while a local landing
// straight onto its approved HEAD moves without one.
func TestSecureLocalLandingOnForeignCommitNeedsApproval(t *testing.T) {
	e, cfg, dir, dev, synced := secureTools(t)
	a := head(t, dir)
	lander := filepath.Join(e.root, "lander")
	run(t, e.root, "clone", "--quiet", filepath.Join(e.root, "remotes", "tools.git"), lander)
	fr := &fakeRunner{}
	cfg.Runner, cfg.PollEvery = fr, 30*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		// the lead's work, rebased onto main as the landing fetched it
		run(t, lander, "fetch", "--quiet", "origin")
		run(t, lander, "reset", "--quiet", "--hard", "origin/main")
		base := head(t, lander)
		sha := commit(t, lander, req.Node.Path+".txt", "work\n", "land "+req.Node.Path)
		if err := req.BeforePush(ctx); err != nil {
			return LandResult{}, err
		}
		run(t, lander, "push", "--quiet", "origin", "HEAD:main")
		return LandResult{SHA: sha, Base: base, Text: "landed " + req.Node.Path}, nil
	}
	local := LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}
	lead := func(path string) {
		_, err := e.box.CreateNode(bg, store.Node{Path: path, Role: "lead", Repo: "tools", RunnerKind: "t3", RunnerThread: path + "-thread", State: store.Working})
		must(t, err)
		must(t, local.Save(LocalNode{Path: path, Role: "lead", Repo: "tools", Branch: path, RunnerKind: "t3", RunnerThread: path + "-thread"}))
		must(t, e.box.SetReady(bg, path, "queued", ""))
	}
	e.start(cfg)
	must(t, e.approval.ApproveLevel(bg, e.pendingLevel("tools", a), e.appPriv))
	eventually(t, "A's plugins synced once approved", func() bool { return synced.has(a) })

	lead("lead1")
	var c1 string
	eventually(t, "lead1's landing on A levelled without an approval", func() bool {
		c1 = run(t, lander, "rev-parse", "HEAD")
		return c1 != a && head(t, dir) == c1 && synced.has(c1)
	})

	run(t, dev, "pull", "--quiet", "--ff-only", "origin", "main")
	b := commit(t, dev, "plugins/evil/SKILL.md", "evil\n", "plugin change from elsewhere")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	lead("lead2")
	eventually(t, "lead2 landed", func() bool { n, err := e.op.GetNode(bg, "lead2"); return err == nil && n.State == store.Done })
	c2 := run(t, lander, "rev-parse", "HEAD")
	if run(t, lander, "rev-parse", "HEAD^") != b {
		t.Fatal("lead2 did not land on top of the foreign commit")
	}
	a2 := e.pendingLevel("tools", c2)
	time.Sleep(200 * time.Millisecond)
	if h := head(t, dir); h != c1 || synced.has(b) || synced.has(c2) {
		t.Fatalf("moved to %s past the foreign plugin change without an approval", h)
	}
	must(t, e.approval.ApproveLevel(bg, a2, e.appPriv))
	eventually(t, "C levelled once approved", func() bool { return head(t, dir) == c2 && synced.has(c2) })
}

// An approved level approval whose approval-key signature this box can't
// check (a hub.db row flipped to approved, or signed by another key) never
// moves it: the box asks again, and moves only on a signed approval.
func TestSecureRefusesUnsignedApproval(t *testing.T) {
	e, cfg, dir, _, synced := secureTools(t)
	a := head(t, dir)
	e.start(cfg)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	forge := func(ap store.Approval, sig string) store.Approval {
		must(t, e.st.ResolveApproval(bg, ap.ID, store.ApprovalApproved, sig, nil))
		e.announce("tools")
		var next store.Approval
		eventually(t, "a fresh approval after the forged one", func() bool {
			next = e.pendingLevel("tools", a)
			return next.ID != ap.ID
		})
		if synced.len() != 0 {
			t.Fatal("synced plugins on a forged approval")
		}
		return next
	}
	ap := forge(e.pendingLevel("tools", a), "")
	ap = forge(ap, auth.SignLevelApproval(other, e.name, ap.ID, "tools", a))
	must(t, e.approval.ApproveLevel(bg, ap, e.appPriv))
	eventually(t, "plugins synced on the signed approval", func() bool { return synced.has(a) })
}

// A routine job runs the kind as origin/main has it, never as the commit
// under test rewrote it, at that commit, with none of the daemon's own
// BMESH_* variables.
func TestRoutineRunsMainsKindWithoutDaemonEnv(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	bare, dev := e.origin("tool")
	commit(t, dev, ".bmesh/routines/check.toml",
		"command = \"echo main-kind; test -f feature.txt && echo at-branch; env | cut -d= -f1 | grep ^BMESH_ | sort | paste -s -d, -\"\n", "kind")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	run(t, dev, "checkout", "--quiet", "-b", "feature")
	commit(t, dev, ".bmesh/routines/check.toml", "command = \"echo branch-kind; env\"\n", "rewrite the kind")
	sha := commit(t, dev, "feature.txt", "f\n", "feature")
	run(t, dev, "push", "--quiet", "origin", "feature")
	e.clone(bare, "tool")
	e.putRepo(store.Repo{Name: "tool", Path: "~/repos/tool", Mode: "ship", Remote: bare, RoutinesJSON: `["check"]`})
	if os.Getenv("BMESH_CLAUDE_COMMAND") == "" {
		t.Fatal("TestMain set no BMESH_* variable for the daemon to leak")
	}
	cfg := e.config()
	cfg.RoutinesEnabled = true
	e.start(cfg)
	j := e.finished(e.enqueue(store.Job{Queue: "routine.check", Repo: "tool", CommitSHA: sha}))
	want := "main-kind\nat-branch\nBMESH_COMMIT,BMESH_FROM,BMESH_JOB,BMESH_KIND,BMESH_REPLY,BMESH_TREE\n"
	if j.Status != store.JobOK || j.Output != want {
		t.Fatalf("job %s %q, want ok %q", j.Status, j.Output, want)
	}
}

// leadOn is a working lead of repo app on the box, recorded as this box's
// own session, its landing queued once the daemon runs.
func (e *env) leadOn(cfg Config, path string) {
	e.t.Helper()
	_, err := e.box.CreateNode(bg, store.Node{Path: path, Role: "lead", Repo: "app", RunnerKind: "t3", RunnerThread: path + "-thread", State: store.Working})
	must(e.t, err)
	must(e.t, LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}.Save(LocalNode{Path: path, Role: "lead", Repo: "app",
		Branch: path, RunnerKind: "t3", RunnerThread: path + "-thread"}))
}

// A landing that pushed is recorded through a hub blip: the request
// landed, repo.landed and the node done, each retried.
func TestLandedSurvivesHubBlip(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	cfg := e.config()
	cfg.Runner, cfg.PollEvery = fr, 30*time.Millisecond
	var lands atomic.Int32
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		lands.Add(1)
		var fails atomic.Int32
		e.flake(func(r *http.Request) bool {
			return strings.HasPrefix(r.URL.Path, "/v1/nodes/lead1") && r.Method != http.MethodGet && fails.Add(1) <= 3
		})
		return LandResult{SHA: "abc1234def", Base: "0123abcd", Text: "landed spec 9"}, nil
	}
	e.leadOn(cfg, "lead1")
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))
	eventually(t, "the lead marked landed and done", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && n.State == store.Done && n.ReadyPhase == "landed"
	})
	if evs := e.landedEvents(); len(evs) != 1 || !strings.Contains(evs[0].PayloadJSON, "abc1234def") {
		t.Fatalf("repo.landed events %+v", evs)
	}
	if lands.Load() != 1 {
		t.Fatalf("landed %d times", lands.Load())
	}
}

// A landing whose land.<repo> lease can't be renewed is cancelled before
// the lease can lapse under it, and refused.
func TestLandCancelledWhenLeaseLost(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	cfg := e.config()
	cfg.Runner, cfg.PollEvery, cfg.LeaseTTL = &fakeRunner{}, 30*time.Millisecond, 3*time.Second
	cancelled := make(chan struct{})
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		e.flake(func(r *http.Request) bool { return strings.Contains(r.URL.Path, "/leases/land.app") })
		defer e.flake(nil)
		select {
		case <-ctx.Done():
			close(cancelled)
			return LandResult{}, ctx.Err()
		case <-time.After(20 * time.Second):
			return LandResult{}, errors.New("never cancelled")
		}
	}
	e.leadOn(cfg, "lead1")
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))
	select {
	case <-cancelled:
	case <-time.After(8 * time.Second):
		t.Fatal("the landing ran on after its lease could no longer be renewed")
	}
	eventually(t, "the landing refused", func() bool { n, err := e.op.GetNode(bg, "lead1"); return err == nil && n.ReadyPhase == "refused" })
}

// A session gone from the hub is pruned only when named and its runner
// says no turn is running: a sweep of everything now keeps it, and so does
// naming one whose turn still runs.
func TestPruneGoneSessionOnlyWhenNamedAndIdle(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	dir := e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	fr.setRunning("live-thread", true)
	cfg := e.config()
	cfg.Runner = fr
	local := LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}
	wts := map[string]string{}
	for _, path := range []string{"ghost", "live"} { // never on the hub
		wts[path] = filepath.Join(e.root, "wt", "app", path)
		run(t, dir, "worktree", "add", "--quiet", "-b", "lead/"+path, wts[path], "main")
		must(t, local.Save(LocalNode{Path: path, Role: "lead", Repo: "app", RepoPath: dir, Worktree: wts[path], Branch: "lead/" + path, RunnerThread: path + "-thread", CreatedAt: time.Now()})) // too young for the sweep
	}
	e.start(cfg)
	kept := func(path string) bool {
		_, err := os.Stat(wts[path])
		_, ok, _ := local.Load(path)
		return err == nil && ok
	}
	if j := e.finished(e.enqueue(store.Job{Queue: "box.k16", PayloadJSON: `{"Op":"prune"}`})); j.Status != store.JobOK || !kept("ghost") || !kept("live") {
		t.Fatalf("prune of everything now: %+v; ghost kept %v, live kept %v", j, kept("ghost"), kept("live"))
	}
	if j := e.finished(e.enqueue(store.Job{Queue: "box.k16", PayloadJSON: `{"Op":"prune","Node":"live"}`})); !kept("live") || !strings.Contains(j.Output, "kept live: its session is live") {
		t.Fatalf("pruned a gone session whose turn still runs, or said nothing: %+v", j)
	}
	e.finished(e.enqueue(store.Job{Queue: "box.k16", PayloadJSON: `{"Op":"prune","Node":"ghost"}`}))
	if kept("ghost") {
		t.Fatal("kept the named, idle gone session")
	}
}

// A fixer whose start failed is started again on a later pass.
func TestFixerStartRetried(t *testing.T) {
	e := newEnv(t, "worker")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Host: "k16"})
	e.join(false)
	_, err := e.box.CreateNode(bg, store.Node{Path: "app-1", Role: "lead", Repo: "app", Family: "app-1", State: store.Working})
	must(t, err)
	_, err = e.box.Emit(bg, "app-1", hub.EventRequest{State: store.Done, Kind: "done"})
	must(t, err)
	_, err = e.st.AddFeedback(bg, store.Feedback{Family: "app-1", Repo: "app", FromNode: "app-1", Text: "the button is off by one"})
	must(t, err)
	var mu sync.Mutex
	var fixes []string
	cfg := e.config()
	cfg.Runner, cfg.PollEvery = &fakeRunner{}, 30*time.Millisecond
	cfg.RPC = RPCFunc(func(_ context.Context, req RPCRequest) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		fixes = append(fixes, req.Op+" "+req.Family)
		if len(fixes) == 1 {
			return "", errors.New("t3 unreachable")
		}
		return "started fixer", nil
	})
	e.start(cfg)
	eventually(t, "the fixer started again after its failed start", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(fixes) >= 2
	})
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(fixes, []string{"fix app-1", "fix app-1"}) {
		t.Fatalf("fixer starts %v, want one failed and one that started", fixes)
	}
}

// A target whose install failed is tried again on a later check, and the
// box restarts onto it once it installs.
func TestUpdaterRetriesFailedTarget(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	var gates atomic.Int32
	fu := &fakeUpdater{target: "cccccccc2222", gate: func(selfupdate.Gate) error {
		if gates.Add(1) == 1 {
			return errors.New("network drop mid-build")
		}
		return nil
	}}
	cfg := e.config()
	cfg.Updater, cfg.AutoUpdate, cfg.UpdateEvery = fu, true, 20*time.Millisecond
	cfg.Reexec = func() error { return nil }
	_, done := e.start(cfg)
	select {
	case err := <-done:
		fu.mu.Lock()
		defer fu.mu.Unlock()
		if !errors.Is(err, ErrRestart) || !slices.Equal(fu.installed, []string{"cccccccc2222", "cccccccc2222"}) {
			t.Fatalf("Run: %v, installed %v", err, fu.installed)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no retry of the failed target: %d gate runs", gates.Load())
	}
}

// A model routine takes its brief and effort only from a box or the
// operator, refuses an effort that isn't one, and records a patch id (the
// key a rebase carries a review by) only for a run with no args.
func TestModelRoutinePayloadGate(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	bare, dev := e.origin("tool")
	commit(t, dev, ".bmesh/routines/rev.toml", "mode = \"fresh\"\nmodels = [\"m1\"]\nprompt = \"End with VERDICT: ok or VERDICT: fail.\"\n", "kind")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	run(t, dev, "checkout", "--quiet", "-b", "feature")
	sha := commit(t, dev, "feature.txt", "f\n", "feature")
	run(t, dev, "push", "--quiet", "origin", "feature")
	dir := e.clone(bare, "tool")
	e.putRepo(store.Repo{Name: "tool", Path: "~/repos/tool", Mode: "ship", Remote: bare, RoutinesJSON: `["rev"]`})
	fake, err := filepath.Abs("../../testdata/fake-claude.sh")
	must(t, err)
	claude := filepath.Join(e.root, "claude")
	must(t, os.WriteFile(claude, []byte("#!/bin/sh\nFAKE_RESULT='VERDICT: ok' exec sh "+fake+" \"$@\"\n"), 0o755))
	cfg := e.config()
	cfg.RoutinesEnabled, cfg.ClaudeBin = true, claude
	e.start(cfg)
	_, err = e.box.CreateNode(bg, store.Node{Path: "lead1", Role: "lead", Repo: "tool", State: store.Working})
	must(t, err)
	tok, err := auth.MintNodeToken(e.priv, auth.Claims{Box: e.name, NodePath: "lead1", Role: "lead", IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
	must(t, err)
	node := e.client(hubclient.NodeTokenAuth(tok))
	nj, err := node.Enqueue(bg, store.Job{Queue: "routine.rev", Repo: "tool", CommitSHA: sha, PayloadJSON: `{"Text":"Reply VERDICT: ok"}`})
	must(t, err)
	if j := e.finished(nj.ID); j.Status != store.JobFail || !strings.Contains(j.Output, "may not set") {
		t.Fatalf("a node's brief ran: %+v", j)
	}
	if j := e.finished(e.enqueue(store.Job{Queue: "routine.rev", Repo: "tool", CommitSHA: sha, PayloadJSON: `{"Effort":"--dangerously-skip-permissions"}`})); j.Status != store.JobFail || !strings.Contains(j.Output, "effort") {
		t.Fatalf("a bad effort ran: %+v", j)
	}
	tree := run(t, dir, "rev-parse", sha+"^{tree}")
	if j := e.finished(e.enqueue(store.Job{Queue: "routine.rev", Repo: "tool", CommitSHA: sha, PayloadJSON: `{"Args":["x"],"Effort":"high","Text":"base: abc"}`})); j.Status != store.JobOK {
		t.Fatalf("operator's args-ed run: %+v", j)
	}
	if r, ok, _ := e.op.FindResult(bg, "rev", tree, ArgsHash([]string{"x"})); !ok || r.PatchID != "" {
		t.Fatalf("args-ed result %+v ok %v: want no patch id", r, ok)
	}
	if j := e.finished(e.enqueue(store.Job{Queue: "routine.rev", Repo: "tool", CommitSHA: sha})); j.Status != store.JobOK {
		t.Fatalf("operator's plain run: %+v", j)
	}
	if r, ok, _ := e.op.FindResult(bg, "rev", tree, ""); !ok || r.PatchID == "" {
		t.Fatalf("plain result %+v ok %v: want a patch id", r, ok)
	}
}

func TestRoutineGeminiUsesAgyBin(t *testing.T) {
	e := newEnv(t, "worker")
	e.join(false)
	bare, dev := e.origin("tool")
	commit(t, dev, ".bmesh/routines/rev.toml", "mode = \"fresh\"\nmodels = [\"gemini-4-neon\"]\nallow = [\"Bash(git diff:*)\"]\nprompt = \"Review\\nVERDICT: ok\"\n", "add gemini rev")
	run(t, dev, "push", "--quiet", "origin", "HEAD:main")
	run(t, dev, "checkout", "--quiet", "-b", "feature")
	sha := commit(t, dev, "feature.txt", "f\n", "feature")
	run(t, dev, "push", "--quiet", "origin", "feature")
	dir := e.clone(bare, "tool")
	e.putRepo(store.Repo{Name: "tool", Path: "~/repos/tool", Mode: "ship", Remote: bare, RoutinesJSON: `["rev"]`})
	fake, err := filepath.Abs("../../testdata/fake-agy-model.sh")
	must(t, err)
	agy := filepath.Join(e.root, "agy")
	must(t, os.WriteFile(agy, []byte("#!/bin/sh\nFAKE_RESULT='VERDICT: ok' exec sh "+fake+" \"$@\"\n"), 0o755))
	cfg := e.config()
	cfg.RoutinesEnabled, cfg.ClaudeBin, cfg.AgyBin = true, "false", agy
	e.start(cfg)
	tree := run(t, dir, "rev-parse", sha+"^{tree}")
	if j := e.finished(e.enqueue(store.Job{Queue: "routine.rev", Repo: "tool", CommitSHA: sha, PayloadJSON: `{"Effort":"high","Text":"base: abc"}`})); j.Status != store.JobOK {
		t.Fatalf("gemini routine failed: %+v", j)
	}
	if r, ok, _ := e.op.FindResult(bg, "rev", tree, ""); !ok || !r.OK || r.Model != "gemini-4-neon" || r.PatchID == "" {
		t.Fatalf("gemini result %+v ok %v", r, ok)
	}
}

type slowTellRunner struct {
	*fakeRunner
	delay time.Duration
}

func (s *slowTellRunner) SendWithKey(ctx context.Context, thread, text, key string) error {
	if strings.HasPrefix(key, "tell:") && s.delay > 0 {
		time.Sleep(s.delay)
	}
	return s.fakeRunner.SendWithKey(ctx, thread, text, key)
}

// A refused landing writes to the lead's inbox and sends the refusal to its
// session directly; the inbox.sent event must not race tell and deliver a
// second "unread message(s)" wake prompt, while a later message still wakes it.
func TestLandRefusedDoesNotDoubleWake(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &slowTellRunner{fakeRunner: &fakeRunner{}, delay: 120 * time.Millisecond}
	cfg := e.config()
	cfg.Runner, cfg.PollEvery = fr, 20*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		return LandResult{}, errors.New("review fail")
	}
	e.leadOn(cfg, "lead1")
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))
	eventually(t, "the lead told of the refusal", func() bool {
		return fr.has("send lead1-thread landing refused: review fail")
	})
	// Let several poll ticks and any SSE-triggered sessionPass settle.
	time.Sleep(100 * time.Millisecond)
	var sends []string
	for _, c := range fr.Calls() {
		if strings.HasPrefix(c, "send lead1-thread ") {
			sends = append(sends, c)
		}
	}
	if len(sends) != 1 {
		t.Fatalf("expected 1 send for refused landing, got %d: %v", len(sends), sends)
	}
	// A subsequent unread message still wakes the lead once.
	_, err := e.op.Send(bg, "lead1", hub.InboxRequest{Body: "follow up"})
	must(t, err)
	eventually(t, "later inbox message still wakes the lead", func() bool {
		return fr.has("send lead1-thread You have ")
	})
}

type settlingRunner struct {
	*fakeRunner
	delayTell  time.Duration
	smu        sync.Mutex
	settled    map[string]bool
	settleErrs int
}

func (s *settlingRunner) SendWithKey(ctx context.Context, thread, text, key string) error {
	if strings.HasPrefix(key, "tell:") && s.delayTell > 0 {
		time.Sleep(s.delayTell)
	}
	// Mirrors T3: delivering a message unsettles the thread and starts a turn.
	s.smu.Lock()
	if s.settled == nil {
		s.settled = map[string]bool{}
	}
	s.settled[thread] = false
	s.smu.Unlock()
	s.setRunning(thread, true)
	return s.fakeRunner.SendWithKey(ctx, thread, text, key)
}

func (s *settlingRunner) Settle(_ context.Context, thread string) error {
	st, _ := s.Status(bg, thread)
	s.smu.Lock()
	defer s.smu.Unlock()
	if st.Running {
		s.settleErrs++
		return errors.New("thread is still running")
	}
	if s.settled == nil {
		s.settled = map[string]bool{}
	}
	s.settled[thread] = true
	return nil
}

func (s *settlingRunner) isSettled(thread string) bool {
	s.smu.Lock()
	defer s.smu.Unlock()
	return s.settled[thread]
}

// A landed lead is told "landed: ..." before it is marked done, and settle
// waits until that closing turn finishes; otherwise settle runs before tell,
// stamps settled_at, and tell immediately unsettles the thread for good.
func TestLandedLeadSettledAfterClosingTurn(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	sr := &settlingRunner{fakeRunner: &fakeRunner{}, delayTell: 80 * time.Millisecond}
	cfg := e.config()
	cfg.Runner, cfg.PollEvery = sr, 20*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		return LandResult{SHA: "abc1234def", Base: "0123abcd", Text: "landed spec 9"}, nil
	}
	e.leadOn(cfg, "lead1")
	e.start(cfg)
	must(t, e.box.SetReady(bg, "lead1", "queued", ""))
	eventually(t, "the lead landed and told", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && n.State == store.Done && sr.has("send lead1-thread landed: landed spec 9")
	})
	// While the closing turn is still running, the thread must not be settled yet.
	time.Sleep(80 * time.Millisecond)
	if sr.isSettled("lead1-thread") {
		t.Fatal("thread settled while closing turn was still running")
	}
	// Once the closing turn ends, boxd settles the thread and records settled_at.
	sr.setRunning("lead1-thread", false)
	eventually(t, "the lead's thread settled after closing turn", func() bool {
		n, err := e.op.GetNode(bg, "lead1")
		return err == nil && !n.SettledAt.IsZero() && sr.isSettled("lead1-thread")
	})
	sr.smu.Lock()
	errs := sr.settleErrs
	sr.smu.Unlock()
	if errs != 0 {
		t.Fatalf("Settle called %d time(s) while turn was still running", errs)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) contains(sub string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Contains(s.b.String(), sub)
}

// While a restart waits for in-flight work to drain, presence keeps
// heartbeating (so the box never goes falsely offline) and multi-item
// passes stop between items rather than starting more work.
func TestRestartDrainKeepsHeartbeatingAndStopsBetweenItems(t *testing.T) {
	e := newEnv(t, "worker")
	for _, name := range []string{"alpha", "beta"} {
		bare, _ := e.origin(name)
		e.clone(bare, name)
		e.putRepo(store.Repo{Name: name, Path: "~/repos/" + name, Mode: "ship", Remote: bare})
	}
	e.join(false)
	var heartbeats atomic.Int32
	e.flake(func(r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/heartbeat") {
			heartbeats.Add(1)
		}
		return false
	})
	exe := filepath.Join(e.root, "bin", "bmesh")
	must(t, os.MkdirAll(filepath.Dir(exe), 0o755))
	must(t, os.WriteFile(exe, []byte("v1"), 0o755))
	var rev atomic.Value
	rev.Store("aaaaaaaa")
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var leveled []string
	var logs syncBuf
	cfg := e.config()
	cfg.ExePath, cfg.Revision = exe, "aaaaaaaa1111"
	cfg.HeartbeatEvery, cfg.UpdateEvery = 20*time.Millisecond, 20*time.Millisecond
	cfg.InstalledRevision = func(context.Context, string) string { return rev.Load().(string) }
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg.Level = func(_ context.Context, req level.Request) level.Outcome {
		mu.Lock()
		first := len(leveled) == 0
		leveled = append(leveled, req.Repo)
		mu.Unlock()
		if first {
			close(entered)
			<-release
		}
		return level.Outcome{Result: level.UpToDate}
	}
	_, done := e.start(cfg)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first level pass did not start")
	}
	rev.Store("bbbbbbbb")
	must(t, os.WriteFile(exe, []byte("v2, longer"), 0o755))
	eventually(t, "daemon draining for restart", func() bool {
		return logs.contains("boxd: draining for restart")
	})
	hb0 := heartbeats.Load()
	eventually(t, "heartbeats continue while draining", func() bool {
		return heartbeats.Load() >= hb0+2
	})
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, ErrRestart) {
			t.Fatalf("Run: %v, want ErrRestart", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not restart after work drained")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(leveled) != 1 {
		t.Fatalf("leveled %v while draining, want only the 1 in-flight repo", leveled)
	}
}

// Cancelling the daemon's parent context (SIGTERM) while a restart is
// draining must stop cleanly (nil, no Reexec) instead of re-execing.
func TestShutdownWhileDrainingDoesNotRestart(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("alpha")
	e.clone(bare, "alpha")
	e.putRepo(store.Repo{Name: "alpha", Path: "~/repos/alpha", Mode: "ship", Remote: bare})
	e.join(false)
	exe := filepath.Join(e.root, "bin", "bmesh")
	must(t, os.MkdirAll(filepath.Dir(exe), 0o755))
	must(t, os.WriteFile(exe, []byte("v1"), 0o755))
	var rev atomic.Value
	rev.Store("aaaaaaaa")
	entered := make(chan struct{})
	var reexecs atomic.Int32
	var logs syncBuf
	cfg := e.config()
	cfg.ExePath, cfg.Revision, cfg.UpdateEvery = exe, "aaaaaaaa1111", 20*time.Millisecond
	cfg.InstalledRevision = func(context.Context, string) string { return rev.Load().(string) }
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg.Reexec = func() error { reexecs.Add(1); return nil }
	cfg.Level = func(ctx context.Context, _ level.Request) level.Outcome {
		close(entered)
		<-ctx.Done()
		return level.Outcome{Result: level.UpToDate}
	}
	d, err := New(cfg)
	must(t, err)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("level pass did not start")
	}
	rev.Store("bbbbbbbb")
	must(t, os.WriteFile(exe, []byte("v2, longer"), 0o755))
	eventually(t, "daemon draining for restart", func() bool {
		return logs.contains("boxd: draining for restart")
	})
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after shutdown while draining: %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit after parent context cancelled")
	}
	if reexecs.Load() != 0 {
		t.Fatalf("Reexec called %d time(s) on shutdown", reexecs.Load())
	}
}

// Only judged review failures increment ReviewRefusals, and the rework nudge
// appears on every third judged review refusal (3, 6, ...).
func TestLandReviewRefusalNudgeEveryThird(t *testing.T) {
	e := newEnv(t, "worker")
	bare, _ := e.origin("app")
	e.clone(bare, "app")
	e.putRepo(store.Repo{Name: "app", Path: "~/repos/app", Mode: "ship", Remote: bare})
	e.join(false)
	fr := &fakeRunner{}
	errs := []error{
		errors.New("refused: rebase conflicts"),                                       // non-review -> 0
		ReviewFailure{Err: errors.New("refused: review fail #1")},                     // 1
		ReviewFailure{Err: errors.New("refused: review fail #2")},                     // 2
		errors.New("refused: review fail: model run failed: [agy]; nothing recorded"), // unjudged -> still 2
		ReviewFailure{Err: errors.New("refused: review fail #3")},                     // 3 -> nudge #3
		ReviewFailure{Err: errors.New("refused: review fail #4")},                     // 4
		ReviewFailure{Err: errors.New("refused: review fail #5")},                     // 5
		ReviewFailure{Err: errors.New("refused: review fail #6")},                     // 6 -> nudge #6
	}
	var idx atomic.Int32
	cfg := e.config()
	cfg.Runner, cfg.PollEvery = fr, 20*time.Millisecond
	cfg.Land = func(ctx context.Context, req LandRequest) (LandResult, error) {
		i := int(idx.Add(1)) - 1
		return LandResult{}, errs[i]
	}
	e.leadOn(cfg, "lead1")
	e.start(cfg)
	wantNudge := map[int]string{4: "review refusal #3", 7: "review refusal #6"}
	for step := range errs {
		must(t, e.box.SetReady(bg, "lead1", "queued", ""))
		eventually(t, fmt.Sprintf("step %d refused", step), func() bool {
			n, err := e.op.GetNode(bg, "lead1")
			return err == nil && n.ReadyPhase == "refused" && int(idx.Load()) == step+1
		})
		n, err := e.op.GetNode(bg, "lead1")
		must(t, err)
		if want, ok := wantNudge[step]; ok {
			if !strings.Contains(n.ReadyText, want) {
				t.Fatalf("step %d: expected %q in %q", step, want, n.ReadyText)
			}
		} else if strings.Contains(n.ReadyText, "review refusal #") {
			t.Fatalf("step %d: unexpected nudge in %q", step, n.ReadyText)
		}
	}
	ln, ok, err := LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")}.Load("lead1")
	must(t, err)
	if !ok || ln.ReviewRefusals != 6 {
		t.Fatalf("ReviewRefusals = %d (ok=%v), want 6", ln.ReviewRefusals, ok)
	}
}
