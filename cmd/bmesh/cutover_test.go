package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/migrate"
	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/testutil"
)

const specM = "---\nid: 001\nstatus: done\nsize: M\nkind: feature\njudge: opus\n---\n# 001: one\n\nDo one thing.\n"

// A lead's done names a landing of its own: a commit on main with its
// spec's trailer and a Verified line a box or the operator recorded, never
// main's head or a session's own results.
func TestDoneNeedsItsOwnLanding(t *testing.T) {
	e := setup(t)
	checkout, _ := e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	e.ok("build", "demo", "001")
	lead := func(args ...string) (string, int) {
		_, errs, code := runCLI(t, nil, append([]string{"--node", "demo-001"}, args...)...)
		return errs, code
	}
	e.ok("--node", "demo-001", "node", "event", "started")
	if errs, code := lead("node", "event", "done", "--commit", "main"); code != exitRefused || !strings.Contains(errs, "no Spec trailer") {
		t.Fatalf("main's head as done: %d %q", code, errs)
	}
	// A forged landing: the trailers, but no result a box recorded.
	tree := testutil.Git(t, checkout, "rev-parse", "HEAD^{tree}")
	testutil.Git(t, checkout, "commit", "-q", "--allow-empty", "-m", "forged\n\nSpec: 001\nVerified: verify ok t:"+tree[:8])
	testutil.Git(t, checkout, "push", "-q", "origin", "main")
	if errs, code := lead("node", "event", "done", "--commit", "main"); code != exitRefused || !strings.Contains(errs, "no result a box or the operator recorded") {
		t.Fatalf("a landing with no result: %d %q", code, errs)
	}
	// The lead's own result, recorded as its node, still isn't one.
	t.Chdir(checkout)
	e.ok("--node", "demo-001", "routine", "result", "record", "verify", "--ok")
	if r, _, _ := e.st.FindResult(bg, "verify", tree, ""); r.RecordedBy != "demo-001" {
		t.Fatalf("recorded by %q", r.RecordedBy)
	}
	if errs, code := lead("node", "event", "done", "--commit", "main"); code != exitRefused || !strings.Contains(errs, "no result a box or the operator recorded") {
		t.Fatalf("a session's own result: %d %q", code, errs)
	}
	e.ok("routine", "result", "record", "verify", "--ok") // the operator's replaces it
	if errs, code := lead("node", "event", "done", "--commit", "main"); code != 0 {
		t.Fatalf("a landing a box backs: %d %q", code, errs)
	}
	if n, _ := e.st.GetNode(bg, "demo-001"); n.State != store.Done {
		t.Fatalf("node %s", n.State)
	}
	if _, errs, code := runCLI(t, nil, "routine", "result", "record", "verify", "--ok", "--model", "a b"); code != exitUsage || !strings.Contains(errs, "want no spaces") {
		t.Fatalf("a model with a space: %d %q", code, errs)
	}
}

// The lander counts only a box's or the operator's results, and refuses a
// branch that dropped a routine kind the registry runs.
func TestLandRefusesASessionsResultAndAMissingKind(t *testing.T) {
	e := setup(t)
	verify := "mode = \"inline\"\ndeterministic = true\ncommand = \"test ! -f broken.txt\"\n"
	_, _ = e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne, ".bmesh/routines/verify.toml": verify})
	e.ok("build", "demo", "001")
	ln, _, _ := localNodes().Load("demo-001")
	testutil.CommitFiles(t, ln.Worktree, map[string]string{"broken.txt": "x\n",
		"docs/proposals/001-one.md": strings.Replace(specOne, "status: proposed", "status: done", 1)})
	t.Chdir(ln.Worktree)
	// The lead says its verify passed; the tree's verify fails.
	e.ok("--node", "demo-001", "routine", "result", "record", "verify", "--ok")
	_, errs, code := runCLI(t, nil, "land", "--sync", "--spec", "001")
	if code != exitRefused || !strings.Contains(errs, "verify fails at t:") {
		t.Fatalf("a session's ok counted: %d %q", code, errs)
	}
	// Size M wants the review the registry runs; the branch has no kind for it.
	os.WriteFile(filepath.Join(ln.Worktree, "docs/proposals/001-one.md"), []byte(specM), 0o644)
	os.Remove(filepath.Join(ln.Worktree, "broken.txt"))
	testutil.Git(t, ln.Worktree, "add", "-A")
	testutil.Git(t, ln.Worktree, "commit", "-q", "-m", "fixed")
	_, errs, code = runCLI(t, nil, "land", "--sync", "--spec", "001")
	if code != exitRefused || !strings.Contains(errs, "no .bmesh/routines/review.toml") {
		t.Fatalf("a dropped review kind: %d %q", code, errs)
	}
}

// land --sync records its push for the leveler, as the daemon's lander
// does.
func TestLandSyncRecordsItsPush(t *testing.T) {
	e := setup(t)
	verify := "mode = \"inline\"\ndeterministic = true\ncommand = \"true\"\n"
	_, bare := e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne, ".bmesh/routines/verify.toml": verify})
	e.ok("build", "demo", "001")
	ln, _, _ := localNodes().Load("demo-001")
	testutil.CommitFiles(t, ln.Worktree, map[string]string{"docs/proposals/001-one.md": strings.Replace(specOne, "status: proposed", "status: done", 1)})
	t.Chdir(ln.Worktree)
	e.ok("land", "--sync", "--spec", "001")
	b, err := os.ReadFile(filepath.Join(stateDir(), "local-pushes.json"))
	if err != nil || !strings.Contains(string(b), testutil.Git(t, bare, "rev-parse", "main")) {
		t.Fatalf("local pushes %s %v", b, err)
	}
}

// A session speaks as its node: never as the box, never as another node,
// and the runner carries its node and token into every turn.
func TestASessionNeverSpeaksAsTheBox(t *testing.T) {
	e := setup(t)
	e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	out := e.ok("build", "demo", "001")
	var got buildStarted
	must(t, json.Unmarshal([]byte(out), &got))
	cache, _ := os.LookupEnv("BMESH_CACHE_DIR")
	env, err := os.ReadFile(filepath.Join(cache, "bmesh", "claude", got.Thread, "env"))
	if err != nil || !strings.Contains(string(env), "BMESH_NODE=demo-001\n") || !strings.Contains(string(env), "BMESH_TOKEN=bmt2.") ||
		!strings.Contains(string(env), "BMESH_CONFIG="+filepath.Join(e.config, "config.toml")) {
		t.Fatalf("the session's env %q %v", env, err)
	}
	e.ok("--node", "demo-001", "node", "executor", "new", "--name", "api")
	t.Setenv("BMESH_NODE", "demo-001")
	if _, errs, code := runCLI(t, nil, "build", "demo", "001"); code != exitRefused || !strings.Contains(errs, "may not queue box commands") {
		t.Fatalf("build from a lead session: %d %q", code, errs)
	}
	if _, errs, code := runCLI(t, nil, "land", "--sync", "--spec", "001"); code != exitRefused || !strings.Contains(errs, "runs as the box") {
		t.Fatalf("land --sync from a session: %d %q", code, errs)
	}
	if _, errs, code := runCLI(t, nil, "repo", "add", "x", "--path", "~/repos/x"); code != exitRefused || !strings.Contains(errs, "may not manage repos") {
		t.Fatalf("repo add from a session: %d %q", code, errs)
	}
	if _, errs, code := runCLI(t, nil, "box", "invite", "x"); code != exitRefused || !strings.Contains(errs, "may not manage boxes") {
		t.Fatalf("box invite from a session: %d %q", code, errs)
	}
	os.WriteFile(filepath.Join(e.config, "approval.pub"), []byte(strings.Repeat("ab", 32)+"\n"), 0o600)
	if _, errs, code := runCLI(t, nil, "box", "invite", "x"); code != exitRefused || !strings.Contains(errs, "runs as the box") {
		t.Fatalf("the approval key from a session: %d %q", code, errs)
	}
	os.Remove(filepath.Join(e.config, "approval.pub"))
	if _, errs, code := runCLI(t, nil, "--node", "other-001", "node", "whoami"); code != exitRefused || !strings.Contains(errs, "may not act as node other-001") {
		t.Fatalf("another node: %d %q", code, errs)
	}
	if out := e.ok("--node", "demo-001.api", "node", "event", "started"); !strings.Contains(out, "demo-001.api") {
		t.Fatalf("its executor: %q", out)
	}
	if out := e.ok("node", "event", "progress", "--text", "halfway"); !strings.Contains(out, "progress demo-001") {
		t.Fatalf("as its node: %q", out)
	}
	t.Setenv("BMESH_NODE", "gone-001")
	if _, errs, code := runCLI(t, nil, "status"); code != exitRefused || !strings.Contains(errs, "no session this box started") {
		t.Fatalf("an unknown node falls back: %d %q", code, errs)
	}
	t.Setenv("BMESH_NODE", "")
	t.Setenv("BMESH_TOKEN", "garbage-token")
	if _, errs, code := runCLI(t, nil, "--node", "demo-001", "node", "whoami"); code != exitRefused || !strings.Contains(errs, "BMESH_TOKEN is invalid") {
		t.Fatalf("garbage token: %d %q", code, errs)
	}
}

// node forget leaves an idle node alone: its session may be starting.
func TestNodeForgetRefusesIdle(t *testing.T) {
	e := setup(t)
	e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	e.ok("build", "demo", "001")
	if _, errs, code := runCLI(t, nil, "node", "forget", "demo-001"); code != exitRefused || !strings.Contains(errs, "is idle") {
		t.Fatalf("%d %q", code, errs)
	}
	if _, ok, _ := localNodes().Load("demo-001"); !ok {
		t.Fatal("forgot it")
	}
}

// Plain init (one box, the admin) makes the approval key the hub reads as
// the human's; a worker gets none.
func TestInitMakesAnApprovalKey(t *testing.T) {
	setup(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.toml")
	if out := e2(t, "--config", cfg, "init", "--name", "solo", "--runner", "claude", "--no-repo"); !strings.Contains(out, "approval key: made") {
		t.Fatalf("init %q", out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "approval.pub")); err != nil || len(strings.TrimSpace(string(b))) != 64 {
		t.Fatalf("approval.pub %q %v", b, err)
	}
	wdir := t.TempDir()
	if out := e2(t, "--config", filepath.Join(wdir, "config.toml"), "init", "--name", "solo", "--role", "worker", "--runner", "claude", "--no-repo"); strings.Contains(out, "approval key") {
		t.Fatalf("a worker's init %q", out)
	}
	if _, err := os.Stat(filepath.Join(wdir, "approval.pub")); err == nil {
		t.Fatal("a worker has an approval key")
	}
}

func e2(t *testing.T, args ...string) string {
	t.Helper()
	out, errs, code := runCLI(t, nil, args...)
	if code != 0 {
		t.Fatalf("bmesh %s: %d\n%s\n%s", strings.Join(args, " "), code, out, errs)
	}
	return out
}

// A box joins with its invite's role: a secure invite refuses a join with
// no approval key and stays good; a role the config got wrong is rewritten.
func TestJoinTakesTheInvitesRole(t *testing.T) {
	e := newEnv(t, true)
	out := e.ok("box", "invite", "lap", "--role", "secure", "--json")
	var inv struct{ Code string }
	must(t, json.Unmarshal([]byte(out), &inv))
	cfg := filepath.Join(e.root, "lap", "config.toml")
	join := func(role string) (string, string, int) {
		args := []string{"--config", cfg, "init", "--hub", e.ts.URL, "--invite", inv.Code, "--name", "lap", "--runner", "claude", "--no-repo", "--force"}
		if role != "" {
			args = append(args, "--role", role)
		}
		return runCLI(t, nil, args...)
	}
	if _, errs, code := join(""); code != exitRefused || !strings.Contains(errs, "needs an approval key") || !strings.Contains(errs, "still good") {
		t.Fatalf("a secure invite joined as a worker: %d %q", code, errs)
	}
	if out, errs, code := join("secure"); code != 0 || !strings.Contains(out, "joined") {
		t.Fatalf("the same invite again: %d %q %q", code, out, errs)
	}
	if b, err := e.st.GetBox(bg, "lap"); err != nil || b.Role != "secure" || len(b.ApprovalPubkey) == 0 {
		t.Fatalf("lap %+v %v", b, err)
	}
	// A worker's invite taken with --role admin: the config says worker.
	out = e.ok("box", "invite", "pi", "--role", "worker", "--json")
	must(t, json.Unmarshal([]byte(out), &inv))
	cfg = filepath.Join(e.root, "pi", "config.toml")
	out = e.ok("--config", cfg, "init", "--hub", e.ts.URL, "--invite", inv.Code, "--name", "pi", "--role", "admin", "--runner", "claude", "--no-repo")
	if b, _ := os.ReadFile(cfg); !strings.Contains(out, "role worker, as the invite says") || !strings.Contains(string(b), `role = "worker"`) {
		t.Fatalf("init %q\nconfig %s", out, b)
	}
}

// serve returns an error that comes after it started its goroutines,
// rather than waiting on them forever.
func TestServeReturnsOnAStartupError(t *testing.T) {
	e := setup(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer busy.Close()
	a := &app{stdout: &syncBuffer{}, stderr: &syncBuffer{}, configPath: filepath.Join(e.config, "config.toml")}
	done := make(chan error, 1)
	go func() { done <- a.serve(bg, serveOpts{listen: "127.0.0.1:0", console: busy.Addr().String()}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "console") {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve hung on a console port in use")
	}
}

// One serve per state dir.
func TestServeRefusesASecond(t *testing.T) {
	e := setup(t)
	unlock, ok, err := selfupdate.TryLock(filepath.Join(stateDir(), "serve"))
	if err != nil || !ok {
		t.Fatalf("lock %v %v", ok, err)
	}
	defer unlock()
	a := &app{stdout: &syncBuffer{}, stderr: &syncBuffer{}, configPath: filepath.Join(e.config, "config.toml")}
	if err := a.serve(bg, serveOpts{listen: "127.0.0.1:0", console: "localhost:0"}); err == nil || !strings.Contains(err.Error(), "another bmesh serve") {
		t.Fatalf("serve: %v", err)
	}
}

// A loopback hub whose store holds other boxes (an imported mesh) serves
// as the mesh's: no local token for the CLI to send and be refused.
func TestServeWithOtherBoxesDropsTheLocalToken(t *testing.T) {
	e := setup(t)
	st, err := store.Open(filepath.Join(stateDir(), "hub.db"))
	must(t, err)
	must(t, st.UpsertBox(bg, store.Box{Name: "mac", Pubkey: make([]byte, 32), Role: "worker", ReposJSON: "{}"}))
	st.Close()
	os.WriteFile(migrate.Marker(stateDir()), []byte("v2\n"), 0o600)
	a := &app{stdout: &syncBuffer{}, stderr: &syncBuffer{}, configPath: filepath.Join(e.config, "config.toml")}
	ctx, cancel := context.WithCancel(bg)
	ready := make(chan [2]string, 1)
	done := make(chan error, 1)
	go func() { done <- a.serve(ctx, serveOpts{listen: "127.0.0.1:0", console: "localhost:0", ready: ready}) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serve: %v\n%s", err, a.stderr)
	case <-time.After(20 * time.Second):
		t.Fatal("serve never became ready")
	}
	if _, err := os.Stat(localTokenPath()); err == nil {
		t.Fatal("a hub of two boxes kept the local token")
	}
	cancel()
	<-done
}

// A lease run whose lease is lost stops its command.
func TestLeaseRunStopsWhenItsLeaseIsLost(t *testing.T) {
	e := setup(t)
	done := make(chan [2]string, 1)
	go func() {
		_, errs, code := runCLI(t, nil, "lease", "run", "slot.demo.x", "--ttl", "900ms", "--", "sleep", "20")
		done <- [2]string{errs, string(rune('0' + code))}
	}()
	testutil.Until(t, "the lease held", func() bool { _, ok, _ := e.st.GetLease(bg, "slot.demo.x"); return ok })
	if _, err := e.st.ForceReleaseLease(bg, "slot.demo.x"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.AcquireLease(bg, "slot.demo.x", "box:other", time.Minute); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if !strings.Contains(got[0], "lease lost") {
			t.Fatalf("%q", got)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the command ran on without its lease")
	}
}

// status shows a node's recent events, open operator steps of landed
// specs, and scaffold drift; box notes reads any box's from the hub.
func TestStatusStepsDriftEventsAndNotes(t *testing.T) {
	e := setup(t)
	done := strings.Replace(specOne, "status: proposed", "status: done", 1) + "\n## Needs from the operator\n\n- [k16] restart the daemon\n"
	e.repo("demo", map[string]string{"docs/proposals/001-one.md": done, "docs/proposals/002-two.md": strings.ReplaceAll(specOne, "001", "002")})
	os.WriteFile(filepath.Join(stateDir(), "boxd-scaffold.json"), []byte(`{"demo":{"key":"k","customized":true}}`), 0o600)
	out := e.ok("status")
	if !strings.Contains(out, "steps: demo 001 one: 1 open (bmesh spec steps 001 --repo demo)") {
		t.Fatalf("no open step:\n%s", out)
	}
	if !strings.Contains(out, "drift: demo's rules block is hand-customized") {
		t.Fatalf("no scaffold drift:\n%s", out)
	}
	e.ok("build", "demo", "002")
	e.ok("--node", "demo-002", "node", "event", "started", "--text", "reading the spec")
	if out := e.ok("status", "demo-002"); !strings.Contains(out, "events:") || !strings.Contains(out, "started by demo-002: reading the spec") {
		t.Fatalf("no events:\n%s", out)
	}
}

// box notes reads another box's notes as its heartbeat left them on the
// hub, or one box's.
func TestBoxNotesFromTheHub(t *testing.T) {
	e := newEnv(t, true)
	must(t, e.st.UpsertBox(bg, store.Box{Name: "mac", Pubkey: make([]byte, 32), Role: "worker", ReposJSON: "{}"}))
	if out := e.ok("box", "notes", "mac"); out != "notes: none for mac\n" {
		t.Fatalf("no notes %q", out)
	}
	notes := "the laptop sleeps at night"
	must(t, e.st.HeartbeatBox(bg, store.Heartbeat{Box: "mac", Notes: &notes}))
	if out := e.ok("box", "notes", "mac"); out != "## mac\n\nthe laptop sleeps at night\n\n" {
		t.Fatalf("mac's notes %q", out)
	}
	if _, _, code := runCLI(t, nil, "box", "notes", "nope"); code != exitUsage {
		t.Fatalf("an unknown box: %d", code)
	}
}

// A unit's paths and values survive spaces and markup.
func TestServiceFilesQuote(t *testing.T) {
	if got := systemdQuote("/opt/my apps/bmesh"); got != `"/opt/my apps/bmesh"` {
		t.Fatalf("ExecStart %s", got)
	}
	if got := systemdQuote("PATH=/a b\x00BMESH_CONFIG=/c%d"); got != `"PATH=/a b" "BMESH_CONFIG=/c%%d"` {
		t.Fatalf("Environment %s", got)
	}
	if got := plistEnv("PATH=/a&b<c>"); !strings.Contains(got, "<string>/a&amp;b&lt;c&gt;</string>") {
		t.Fatalf("plist %s", got)
	}
}

// The lander loads routine kind files from main, never from the lead's
// branch: a branch that weakens verify.toml to "true" still runs main's.
func TestLandLoadsKindFromMainNotBranch(t *testing.T) {
	e := setup(t)
	e.repo("demo", map[string]string{
		"docs/proposals/001-one.md":   specOne,
		"keep.txt":                    "ok\n",
		".bmesh/routines/verify.toml": "mode = \"inline\"\ndeterministic = true\ncommand = \"grep -q ok keep.txt\"\n",
	})
	e.ok("build", "demo", "001")
	ln, ok, err := localNodes().Load("demo-001")
	if err != nil || !ok {
		t.Fatalf("local node: %v %v", ok, err)
	}
	testutil.CommitFiles(t, ln.Worktree, map[string]string{
		"docs/proposals/001-one.md":   strings.Replace(specOne, "status: proposed", "status: done", 1),
		"keep.txt":                    "bad\n",
		".bmesh/routines/verify.toml": "mode = \"inline\"\ndeterministic = true\ncommand = \"true\"\n",
	})
	t.Chdir(ln.Worktree)
	if _, errs, code := runCLI(t, nil, "land", "--sync", "--spec", "001"); code != exitRefused || !strings.Contains(errs, "verify fails at t:") {
		t.Fatalf("land passed using branch's weakened verify.toml: %d %q", code, errs)
	}
}

// A queued review job carries the embedded review brief (base: <sha>,
// spec: <path>) and the effort sized to the spec (medium for M, high for L).
func TestLandQueuesReviewWithBaseBriefAndEffort(t *testing.T) {
	e := setup(t)
	reviewKindTOML := "mode = \"fresh\"\nmodels = [\"claude-opus-5-5\"]\nprompt = \"Review\"\n"
	checkout, _ := e.repo("demo", map[string]string{
		"docs/proposals/001-one.md":   strings.Replace(specM, "status: done", "status: proposed", 1),
		".bmesh/routines/verify.toml": "mode = \"inline\"\ndeterministic = true\ncommand = \"true\"\n",
		".bmesh/routines/review.toml": reviewKindTOML,
	})
	baseSHA := testutil.Git(t, checkout, "rev-parse", "main")
	e.ok("build", "demo", "001")
	ln, _, _ := localNodes().Load("demo-001")
	testutil.CommitFiles(t, ln.Worktree, map[string]string{
		"docs/proposals/001-one.md": specM,
		"feat.txt":                  "hi\n",
	})
	t.Chdir(ln.Worktree)
	// Wait briefly so land enqueues the review job and times out cleanly.
	_, _, _ = runCLI(t, nil, "land", "--sync", "--spec", "001", "--wait", "200ms")
	jobs, err := e.st.ListJobs(bg, store.JobFilter{Queue: "routine.review", Repo: "demo"})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("review jobs: %+v %v", jobs, err)
	}
	var p struct {
		Model, Effort, Text string
	}
	must(t, json.Unmarshal([]byte(jobs[0].PayloadJSON), &p))
	if p.Model != "claude-opus-5-5" || p.Effort != "medium" {
		t.Fatalf("payload model=%q effort=%q", p.Model, p.Effort)
	}
	if !strings.Contains(p.Text, "base: "+baseSHA) || !strings.Contains(p.Text, "spec: docs/proposals/001-one.md") {
		t.Fatalf("review brief missing base/spec:\n%s", p.Text)
	}
}
