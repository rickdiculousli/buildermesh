package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/testutil"
)

var bg = context.Background()

func TestHelpVersionAndUsage(t *testing.T) {
	setup(t)
	out, _, code := runCLI(t, nil, "help")
	for _, cmd := range []string{"init", "serve", "status", "ideate", "spec", "build", "land", "hold", "release", "repo", "box", "node", "routine", "lease", "update", "t3", "fix"} {
		if code != 0 || !strings.Contains(out, "\n  "+cmd+" ") && !strings.Contains(out, "\n  "+cmd+"\n") {
			t.Errorf("help lacks %s", cmd)
		}
	}
	if out, _, code := runCLI(t, nil, "help", "node"); code != 0 || !strings.Contains(out, "node executor new") {
		t.Fatalf("help node: %d %q", code, out)
	}
	for _, args := range [][]string{{"repo", "--help"}, {"repo", "-h"}, {"repo", "help"}, {"node", "executor", "--help"}} {
		if out, errs, code := runCLI(t, nil, args...); code != 0 || out == "" || errs != "" {
			t.Fatalf("%v: %d out=%q err=%q", args, code, out, errs)
		}
	}
	if out, _, code := runCLI(t, nil, "node", "executor", "--help"); code != 0 || !strings.Contains(out, "node executor new") || strings.Contains(out, "node feedback") {
		t.Fatalf("node executor --help: %d %q", code, out)
	}
	if _, errs, code := runCLI(t, nil, "mesh-status"); code != exitUsage || !strings.Contains(errs, `unknown command "mesh-status"`) {
		t.Fatalf("a v1 command: %d %q", code, errs)
	}
	if out, _, code := runCLI(t, nil, "--version"); code != 0 || !strings.HasPrefix(out, "bmesh ") {
		t.Fatalf("--version: %d %q", code, out)
	}
	if _, _, code := runCLI(t, nil, "node", "nope"); code != exitUsage {
		t.Fatalf("node nope: %d", code)
	}
}

func TestNotSetUpIsRefused(t *testing.T) {
	setup(t)
	t.Setenv("BMESH_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	if _, errs, code := runCLI(t, nil, "status"); code != exitRefused || !strings.Contains(errs, "run bmesh init") {
		t.Fatalf("%d %q", code, errs)
	}
	// The session hook's commands and help never refuse.
	if _, _, code := runCLI(t, nil, "box", "here"); code != 0 {
		t.Fatalf("box here: %d", code)
	}
	if out, _, code := runCLI(t, nil, "repo", "--help"); code != 0 || !strings.Contains(out, "repo list") {
		t.Fatalf("repo --help before init: %d %q", code, out)
	}
}

func TestServeCheck(t *testing.T) {
	e := setup(t)
	if out, _, code := runCLI(t, nil, "serve", "--check"); code != 0 || !strings.HasPrefix(out, "config ok: ") {
		t.Fatalf("%d %q", code, out)
	}
	e.appendConfig("[box]\nrole = \"leaf\"\n")
	e.writeConfig("[box]\nrole = \"leaf\"\n")
	if _, errs, code := runCLI(t, nil, "serve", "--check"); code != exitConfig || !strings.Contains(errs, `[box] role "leaf"`) {
		t.Fatalf("%d %q", code, errs)
	}
}

func TestRepoRegistry(t *testing.T) {
	e := setup(t)
	e.ok("repo", "add", "app", "--path", "~/repos/app", "--remote", "me/app", "--verify", "go test ./...,go vet ./...", "--host", testHost)
	if out := e.ok("repo", "list"); !strings.Contains(out, "app\tship\thost k16\tme/app\troutines verify,review") {
		t.Fatalf("list %q", out)
	}
	e.ok("repo", "edit", "app", "--mode", "companion", "--plugins", "*", "--auto-clone")
	r, err := e.st.GetRepo(bg, "app")
	if err != nil || r.Mode != "companion" || r.PluginsJSON != `["*"]` || !r.AutoClone || r.VerifyJSON != `["go test ./...","go vet ./..."]` {
		t.Fatalf("%+v %v", r, err)
	}
	out := e.ok("repo", "export")
	if !strings.Contains(out, "[repos.app]") || !strings.Contains(out, `"go vet ./..."`) {
		t.Fatalf("export %q", out)
	}
	if _, _, code := runCLI(t, nil, "repo", "add", "app", "--path", "x"); code != exitRefused {
		t.Fatalf("add twice: %d", code)
	}
	e.ok("repo", "remove", "app")
	if _, err := e.st.GetRepo(bg, "app"); err == nil {
		t.Fatal("still there")
	}
	toml := filepath.Join(e.root, "repos.toml")
	os.WriteFile(toml, []byte(out), 0o600)
	e.ok("repo", "import", toml)
	if r, err := e.st.GetRepo(bg, "app"); err != nil || r.Remote != "me/app" {
		t.Fatalf("import %+v %v", r, err)
	}
	if out := e.ok("repo", "show", "app", "--json"); !strings.Contains(out, `"Name":"app"`) {
		t.Fatalf("show %q", out)
	}
}

const specOne = "---\nid: 001\nstatus: proposed\nsize: S\nkind: feature\njudge: opus\n---\n# 001: one\n\nDo one thing.\n"

// build starts a lead on this box through the runner: its node on the
// hub, its session in local-nodes and its token; the lead then reports,
// reads mail, is held and released, gives feedback and queues its
// landing, all as its node.
func TestBuildAndTheLeadsPlumbing(t *testing.T) {
	e := setup(t)
	checkout, _ := e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	out := e.ok("build", "demo", "001")
	var got buildStarted
	must(t, json.Unmarshal([]byte(out), &got))
	if got.Path != "demo-001" || !uuidRE.MatchString(got.Thread) || got.Family != "demo-build-1" || got.Model != spec.Judges["opus"] {
		t.Fatalf("%+v", got)
	}
	n, err := e.st.GetNode(bg, "demo-001")
	if err != nil || n.Role != "lead" || n.SpecID != 1 || n.Host != testHost || n.RunnerThread != got.Thread || n.Branch != got.Thread || n.State != store.Idle {
		t.Fatalf("node %+v %v", n, err)
	}
	ln, ok, err := localNodes().Load("demo-001")
	if err != nil || !ok || ln.Worktree != got.Worktree || ln.RepoPath != checkout {
		t.Fatalf("local %+v %v %v", ln, ok, err)
	}
	if b, err := os.ReadFile(ln.TokenPath); err != nil || !strings.HasPrefix(string(b), "bmt2.") {
		t.Fatalf("token %q %v", b, err)
	}
	// Building it again is refused while the lead lives.
	if _, errs, code := runCLI(t, nil, "build", "demo", "001"); code != exitRefused || !strings.Contains(errs, "is building") {
		t.Fatalf("again: %d %q", code, errs)
	}

	lead := func(args ...string) string { return e.ok(append([]string{"--node", "demo-001"}, args...)...) }
	if out := lead("node", "whoami"); out != "demo-001\n" {
		t.Fatalf("whoami %q", out)
	}
	lead("node", "event", "started", "--text", "reading the spec")
	if n, _ := e.st.GetNode(bg, "demo-001"); n.State != store.Working {
		t.Fatalf("started: %s", n.State)
	}
	// The node token is the node's: it may not hold itself or speak for another.
	tok, _ := os.ReadFile(ln.TokenPath)
	t.Setenv("BMESH_TOKEN", strings.TrimSpace(string(tok)))
	if _, errs, code := runCLI(t, nil, "hold", "demo-001", "--text", "x"); code != exitRefused || !strings.Contains(errs, "forbidden") {
		t.Fatalf("a lead held itself: %d %q", code, errs)
	}
	if out := e.ok("node", "whoami"); out != "demo-001\n" {
		t.Fatalf("whoami by token %q", out)
	}
	t.Setenv("BMESH_TOKEN", "")
	e.ok("node", "send", "demo-001", "please also update the docs")
	if out := lead("node", "inbox"); !strings.Contains(out, "from operator") || !strings.Contains(out, "please also update the docs") {
		t.Fatalf("inbox %q", out)
	}
	if out := lead("node", "inbox"); out != "inbox: empty\n" {
		t.Fatalf("inbox again %q", out)
	}
	e.ok("hold", "demo-001", "--text", "wait for the review")
	if n, _ := e.st.GetNode(bg, "demo-001"); n.HoldGate != "land" || n.HoldText != "wait for the review" {
		t.Fatalf("hold %+v", n)
	}
	e.ok("release", "demo-001", "--text", "go")
	if n, _ := e.st.GetNode(bg, "demo-001"); n.HoldGate != "" {
		t.Fatalf("release %+v", n)
	}
	lead("node", "feedback", "add", "the brief named a dropped flag", "--where", "build.md")
	if out := e.ok("node", "feedback", "list", "demo-build-1"); !strings.Contains(out, "the brief named a dropped flag") {
		t.Fatalf("feedback %q", out)
	}
	lead("land", "--text", "one thing done")
	if n, _ := e.st.GetNode(bg, "demo-001"); n.ReadyPhase != "queued" || n.ReadyText != "one thing done" {
		t.Fatalf("land %+v", n)
	}
	lead("land", "--cancel")
	if n, _ := e.st.GetNode(bg, "demo-001"); n.ReadyPhase != "cancelled" {
		t.Fatalf("cancel %+v", n)
	}
	if out := e.ok("status"); !strings.Contains(out, "demo-001 working on k16") {
		t.Fatalf("status %q", out)
	}
	if out := e.ok("status", "demo-001"); !strings.Contains(out, "demo-001: working (lead") {
		t.Fatalf("status path %q", out)
	}
	// Another family's lead still running holds a new family's build.
	os.WriteFile(filepath.Join(checkout, "docs/proposals/002-two.md"), []byte(strings.ReplaceAll(specOne, "001", "002")), 0o644)
	testutil.Git(t, checkout, "add", ".")
	testutil.Git(t, checkout, "commit", "-q", "-m", "two")
	testutil.Git(t, checkout, "push", "-q", "origin", "main")
	if _, errs, code := runCLI(t, nil, "build", "demo", "002"); code != exitRefused || !strings.Contains(errs, "family demo-build-1 still runs demo-001") {
		t.Fatalf("gate: %d %q", code, errs)
	}
}

// An executor is a lead's piece: its worktree, node and token come from
// the lead's own.
func TestExecutor(t *testing.T) {
	e := setup(t)
	e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	e.ok("build", "demo", "001")
	lead := func(args ...string) string { return e.ok(append([]string{"--node", "demo-001"}, args...)...) }
	out := lead("node", "executor", "new", "--name", "api", "--json")
	var x map[string]string
	must(t, json.Unmarshal([]byte(out), &x))
	if x["path"] != "demo-001.api" {
		t.Fatalf("%q", out)
	}
	if n, err := e.st.GetNode(bg, "demo-001.api"); err != nil || n.Role != "executor" || n.Parent != "demo-001" || n.Family != "demo-build-1" {
		t.Fatalf("%+v %v", n, err)
	}
	e.ok("--node", "demo-001.api", "node", "event", "started")
	if out := lead("node", "executor", "list"); !strings.Contains(out, "demo-001.api\tworking") {
		t.Fatalf("list %q", out)
	}
	lead("node", "executor", "remove", "api")
	if _, ok, _ := localNodes().Load("demo-001.api"); ok {
		t.Fatal("still recorded")
	}
}

// land --sync rebases the lead's branch onto main, runs the inline verify,
// rewords HEAD with the trailers and pushes; done follows.
func TestLandSync(t *testing.T) {
	e := setup(t)
	verify := "mode = \"inline\"\ndeterministic = true\ncommand = \"test ! -f broken.txt\"\n"
	checkout, bare := e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne, ".bmesh/routines/verify.toml": verify})
	e.ok("build", "demo", "001")
	ln, _, _ := localNodes().Load("demo-001")
	testutil.CommitFiles(t, ln.Worktree, map[string]string{"feature.txt": "x\n",
		"docs/proposals/001-one.md": strings.Replace(specOne, "status: proposed", "status: done", 1)})
	// main moves meanwhile: the landing rebases onto it.
	testutil.CommitFiles(t, checkout, map[string]string{"other.txt": "y\n"})
	testutil.Git(t, checkout, "push", "-q", "origin", "main")
	e.ok("--node", "demo-001", "node", "event", "started")
	t.Chdir(ln.Worktree)
	out := e.ok("--node", "demo-001", "land", "--sync", "--text", "one done")
	if !strings.Contains(out, "rebase onto") || !strings.Contains(out, "verify ok t:") || !strings.Contains(out, "landed ") {
		t.Fatalf("%s", out)
	}
	head := testutil.Git(t, bare, "rev-parse", "main")
	l, err := spec.ReadLanded(bg, bare, head)
	if err != nil || l.Spec != "001" || !strings.HasPrefix(l.Verified, "verify ok t:") {
		t.Fatalf("landed %+v %v", l, err)
	}
	if n, _ := e.st.GetNode(bg, "demo-001"); n.State != store.Done || n.ReadyPhase != "landed" {
		t.Fatalf("node %+v", n)
	}
}

func TestLandSyncRefusesASpecNotDone(t *testing.T) {
	e := setup(t)
	e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	e.ok("build", "demo", "001")
	ln, _, _ := localNodes().Load("demo-001")
	testutil.CommitFiles(t, ln.Worktree, map[string]string{"feature.txt": "x\n"})
	t.Chdir(ln.Worktree)
	if _, errs, code := runCLI(t, nil, "--node", "demo-001", "land", "--sync"); code != exitRefused || !strings.Contains(errs, "spec 001 reads proposed") {
		t.Fatalf("%d %q", code, errs)
	}
}

// The daemon's lander lands a queued lead as the box.
func TestLandFunc(t *testing.T) {
	e := setup(t)
	verify := "mode = \"inline\"\ndeterministic = true\ncommand = \"true\"\n"
	checkout, bare := e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne, ".bmesh/routines/verify.toml": verify})
	e.ok("build", "demo", "001")
	ln, _, _ := localNodes().Load("demo-001")
	testutil.CommitFiles(t, ln.Worktree, map[string]string{"docs/proposals/001-one.md": strings.Replace(specOne, "status: proposed", "status: done", 1)})
	a := &app{stdout: os.Stdout, stderr: os.Stderr}
	must(t, a.loadConfig())
	r, _ := e.st.GetRepo(bg, "demo")
	res, err := a.landFunc(bg, boxd.LandRequest{Node: ln, Repo: r, RepoPath: checkout, BeforePush: func(context.Context) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA != testutil.Git(t, bare, "rev-parse", "main") || res.Base == "" || res.Base == res.SHA {
		t.Fatalf("%+v", res)
	}
}

func TestLandFuncRefusalOutputAndReviewFailure(t *testing.T) {
	e := setup(t)
	verify := "mode = \"inline\"\ndeterministic = true\ncommand = \"echo VERBOSE_PYTEST_NOISE\"\n"
	review := "mode = \"fresh\"\nmodels = [\"gemini-4-neon\"]\nprompt = \"review\"\n"
	specM := strings.Replace(specOne, "size: S", "size: M", 1)
	if specM == specOne {
		specM = strings.Replace(specOne, "status: proposed", "status: proposed\nsize: M", 1)
	}
	checkout, _ := e.repo("demo", map[string]string{
		"docs/proposals/001-one.md":   specM,
		".bmesh/routines/verify.toml": verify,
		".bmesh/routines/review.toml": review,
	})
	r, _ := e.st.GetRepo(bg, "demo")
	r.RoutinesJSON = `["verify","review"]`
	e.ok("build", "demo", "001")
	ln, _, _ := localNodes().Load("demo-001")
	testutil.CommitFiles(t, ln.Worktree, map[string]string{
		"docs/proposals/001-one.md": strings.Replace(specM, "status: proposed", "status: done", 1),
	})
	a := &app{stdout: os.Stdout, stderr: os.Stderr}
	must(t, a.loadConfig())

	completeNextReview := func(out, resultKey string) {
		t.Helper()
		go func() {
			for range 200 {
				if j, ok, err := e.st.ClaimJob(bg, "routine.review", "box:k16", 0); err == nil && ok {
					_ = e.st.CompleteJob(bg, j.ID, "box:k16", store.JobFail, out, resultKey)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}

	// Judged review refusal: keeps top Must-fix findings, omits passing verify noise, wraps ReviewFailure.
	var reviewLines []string
	reviewLines = append(reviewLines, "### 1. Must fix: top finding that must not be cut off")
	for i := 2; i <= 50; i++ {
		reviewLines = append(reviewLines, fmt.Sprintf("detail line %d", i))
	}
	reviewLines = append(reviewLines, "VERDICT: fail")
	completeNextReview(strings.Join(reviewLines, "\n"), "review:tree1:")
	_, err := a.landFunc(bg, boxd.LandRequest{Node: ln, Repo: r, RepoPath: checkout, BeforePush: func(context.Context) error { return nil }})
	if err == nil {
		t.Fatal("expected refusal")
	}
	var rf boxd.ReviewFailure
	if !errors.As(err, &rf) {
		t.Fatalf("expected ReviewFailure, got %T: %v", err, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "### 1. Must fix: top finding that must not be cut off") {
		t.Fatalf("top finding truncated from refusal:\n%s", msg)
	}
	if strings.Contains(msg, "VERBOSE_PYTEST_NOISE") {
		t.Fatalf("passing inline verify stdout leaked into refusal:\n%s", msg)
	}
	if !strings.Contains(msg, "verify ok t:") {
		t.Fatalf("expected verify summary line in refusal:\n%s", msg)
	}

	// Unjudged review failure (empty ResultKey): does NOT wrap ReviewFailure.
	completeNextReview("model run failed: [agy denied tool: command (Bash)]; nothing recorded", "")
	_, err = a.landFunc(bg, boxd.LandRequest{Node: ln, Repo: r, RepoPath: checkout, BeforePush: func(context.Context) error { return nil }})
	if err == nil {
		t.Fatal("expected refusal for unjudged review")
	}
	if errors.As(err, &rf) {
		t.Fatalf("unjudged review failure should not wrap ReviewFailure: %v", err)
	}

	// Failing inline verify still includes its failure output in the refusal.
	r.RoutinesJSON = `["verify"]`
	failVerify := "mode = \"inline\"\ndeterministic = true\ncommand = \"echo VERIFY_BROKEN_LINE; exit 1\"\n"
	testutil.CommitFiles(t, checkout, map[string]string{".bmesh/routines/verify.toml": failVerify})
	testutil.Git(t, checkout, "push", "origin", "main")
	_, err = a.landFunc(bg, boxd.LandRequest{Node: ln, Repo: r, RepoPath: checkout, BeforePush: func(context.Context) error { return nil }})
	if err == nil || !strings.Contains(err.Error(), "VERIFY_BROKEN_LINE") {
		t.Fatalf("failing inline verify should include its failure output, got: %v", err)
	}
}

func TestJobFailureOutput(t *testing.T) {
	modelKind := kind.Kind{Name: "review", Models: []string{"gemini-4-neon"}}
	cmdKind := kind.Kind{Name: "soak", Command: "true"}

	// Model output over 24 KiB keeps the top and names `bmesh routine wait`.
	big := "### 1. Must fix: first line\n" + strings.Repeat("x\n", 15000)
	got := jobFailureOutput(modelKind, store.Job{ID: "job-123", Output: big})
	if !strings.HasPrefix(got, "### 1. Must fix: first line\n") {
		t.Fatalf("lost top of model output: %q", got[:min(80, len(got))])
	}
	if !strings.Contains(got, "bmesh routine wait job-123") {
		t.Fatalf("expected wait hint when truncated, got tail %q", got[max(0, len(got)-80):])
	}

	// Command output keeps the last 30 lines.
	var cmdLines []string
	for i := 1; i <= 50; i++ {
		cmdLines = append(cmdLines, fmt.Sprintf("line %d", i))
	}
	gotCmd := jobFailureOutput(cmdKind, store.Job{ID: "job-456", Output: strings.Join(cmdLines, "\n")})
	if strings.Contains(gotCmd, "line 1\n") || !strings.Contains(gotCmd, "line 50") {
		t.Fatalf("command output should keep tail, got:\n%s", gotCmd)
	}
}

func TestRoutineRunAndResults(t *testing.T) {
	e := setup(t)
	checkout, _ := e.repo("demo", map[string]string{".bmesh/routines/verify.toml": "mode = \"inline\"\ndeterministic = true\ncommand = \"echo checked\"\n"})
	t.Chdir(checkout)
	if out := e.ok("routine", "run", "verify"); !strings.Contains(out, "checked") || !strings.Contains(out, "verify ok t:") {
		t.Fatalf("run %q", out)
	}
	if out := e.ok("routine", "run", "verify"); !strings.Contains(out, "recorded by operator") {
		t.Fatalf("again %q", out)
	}
	if out := e.ok("routine", "result", "find", "verify"); !strings.HasPrefix(out, "verify ok t:") {
		t.Fatalf("find %q", out)
	}
	if out := e.ok("spec", "verified"); !strings.HasPrefix(out, "verified: verify ok t:") {
		t.Fatalf("verified %q", out)
	}
	e.ok("routine", "result", "record", "lint", "--fail")
	if _, _, code := runCLI(t, nil, "routine", "result", "find", "nope"); code != exitRefused {
		t.Fatalf("find nope: %d", code)
	}
}

func TestSpecCommands(t *testing.T) {
	e := setup(t)
	checkout, _ := e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	t.Chdir(checkout)
	if out := e.ok("spec", "list"); !strings.Contains(out, "001") {
		t.Fatalf("list %q", out)
	}
	if out := e.ok("spec", "next-id"); out != "002\n" {
		t.Fatalf("next-id %q", out)
	}
	if out := e.ok("spec", "next-id", "--count", "2"); out != "003-004\n" {
		t.Fatalf("next-id again %q", out)
	}
	e.ok("spec", "set", "--id", "001", "--status", "later")
	if s, _ := spec.Scan(checkout, "docs/proposals/{id}-*.md"); s[0].Status() != "later" {
		t.Fatalf("set %s", s[0].Status())
	}
	if out := e.ok("spec", "template"); !strings.Contains(out, "status:") {
		t.Fatalf("template %q", out)
	}
}

func TestLease(t *testing.T) {
	e := setup(t)
	e.ok("lease", "acquire", "slot.demo.gpu")
	if _, _, code := runCLI(t, nil, "--node", "", "lease", "acquire", "slot.demo.gpu"); code != 0 {
		t.Fatalf("re-acquire by the holder: %d", code)
	}
	e.ok("lease", "release", "slot.demo.gpu")
	out := e.ok("lease", "run", "slot.demo.gpu", "--", "sh", "-c", "echo held")
	if out != "held\n" {
		t.Fatalf("run %q", out)
	}
	if _, _, code := runCLI(t, nil, "lease", "run", "slot.demo.gpu", "--", "sh", "-c", "exit 4"); code != 4 {
		t.Fatalf("run's exit: %d", code)
	}
	e.ok("lease", "force-release", "slot.demo.gpu")
}

// On a multi-box hub the operator speaks as the box; an invite joins
// another box, which then lists the mesh with its own key.
func TestInviteAndJoin(t *testing.T) {
	e := newEnv(t, true)
	// The admin box has an approval key, so its approvals show a dialog.
	ks, err := hosts.NewStore("file", e.config, nil, func(string, bool) ([]byte, error) { return []byte("test passphrase"), nil })
	must(t, err)
	appPub, appPriv, _ := ed25519.GenerateKey(rand.Reader)
	must(t, ks.Put(hosts.KeyApprove, appPriv))
	must(t, os.WriteFile(filepath.Join(e.config, "approval.pub"), []byte(hosts.KeyHex(appPub)+"\n"), 0o600))
	must(t, e.st.UpsertBox(bg, store.Box{Name: testHost, Pubkey: e.key.Public().(ed25519.PublicKey), ApprovalPubkey: appPub, Role: "admin", ReposJSON: "{}"}))
	out := e.ok("box", "invite", "mac", "--role", "worker", "--json")
	var inv struct{ Code string }
	must(t, json.Unmarshal([]byte(out), &inv))
	other := filepath.Join(e.root, "mac")
	os.MkdirAll(other, 0o700)
	cfg := filepath.Join(other, "config.toml")
	out = e.ok("--config", cfg, "init", "--hub", e.ts.URL, "--invite", inv.Code, "--name", "mac", "--runner", "claude", "--no-repo")
	if !strings.Contains(out, "joined "+e.ts.URL+" as mac (worker)") {
		t.Fatalf("init %q", out)
	}
	b, err := e.st.GetBox(bg, "mac")
	if err != nil || b.Role != "worker" {
		t.Fatalf("%+v %v", b, err)
	}
	// Only the admin box invites or revokes, refused before any key prompt.
	for _, args := range [][]string{{"box", "invite", "pi"}, {"box", "revoke", "k16"}} {
		if _, errs, code := runCLI(t, nil, append([]string{"--config", cfg}, args...)...); code != exitRefused || !strings.Contains(errs, "only the admin box may") || strings.Contains(errs, "signs ") {
			t.Fatalf("a worker's %v: %d %q", args, code, errs)
		}
	}
	if b, err = e.st.GetBox(bg, "mac"); err != nil {
		t.Fatalf("%+v %v", b, err)
	}
	if out := e.ok("--config", cfg, "box", "list"); !strings.Contains(out, "k16\tadmin") || !strings.Contains(out, "mac\tworker") {
		t.Fatalf("list %q", out)
	}
	// A worker's registry edit is proposed to the admin box.
	if out := e.ok("--config", cfg, "repo", "add", "app", "--path", "~/repos/app"); !strings.Contains(out, "proposed: approval ") || strings.Contains(out, "added") {
		t.Fatalf("propose %q", out)
	}
	// The dialog names what the proposed row has every box run, one structured line per field.
	if out, errs, code := runCLI(t, nil, "box", "approve"); code != 0 || !strings.Contains(errs, "auto_clone: false") || !strings.Contains(errs, "routines: verify, review") {
		t.Fatalf("approve: %d %q %q", code, out, errs)
	}
	if _, err := e.st.GetRepo(bg, "app"); err != nil {
		t.Fatal(err)
	}
	if out := e.ok("--config", cfg, "repo", "edit", "app", "--verify", "go test ./..."); !strings.Contains(out, "proposed: approval ") || strings.Contains(out, "edited") {
		t.Fatalf("propose an edit %q", out)
	}
	if _, errs, code := runCLI(t, nil, "--config", cfg, "repo", "edit", "app", "--setup-timeout", "5m"); code != exitUsage || !strings.Contains(errs, "--setup-timeout needs --setup") {
		t.Fatalf("a setup timeout with no setup: %d %q", code, errs)
	}
	if out, errs, code := runCLI(t, nil, "box", "approve"); code != 0 || !strings.Contains(errs, "verify (changed): go test ./...") {
		t.Fatalf("approve edit: %d %q %q", code, out, errs)
	}
	e.ok("box", "revoke", "mac")
	if _, _, code := runCLI(t, nil, "--config", cfg, "box", "list"); code == 0 {
		t.Fatal("a revoked box still reads the hub")
	}
}

// A build for a repo hosted on another box goes to that box's queue.
func TestBuildOnAnotherBoxQueuesABoxCommand(t *testing.T) {
	e := setup(t)
	e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	r, _ := e.st.GetRepo(bg, "demo")
	r.Host = "mac"
	must(t, e.st.UpsertRepo(bg, r))
	_, errs, code := runCLI(t, nil, "build", "demo", "001", "--wait", "200ms")
	if code != exitTimeout || !strings.Contains(errs, "build on mac: job ") {
		t.Fatalf("%d %q", code, errs)
	}
	jobs, _ := e.st.ListJobs(bg, store.JobFilter{Queue: "box.mac"})
	if len(jobs) != 1 || !strings.Contains(jobs[0].PayloadJSON, `"Op":"build"`) {
		t.Fatalf("%+v", jobs)
	}
	var req boxd.RPCRequest
	must(t, json.Unmarshal([]byte(jobs[0].PayloadJSON), &req))
	args, err := rpcArgs(req)
	if err != nil || !slices.Equal(args, []string{"build", "demo", "1", "--here"}) {
		t.Fatalf("%q %v", args, err)
	}
}

func TestRPCArgsAreFlags(t *testing.T) {
	b, _ := json.Marshal(rpcArgsT{IDs: []int{3}, Model: "m", Context: "--force; rm -rf /", Force: true})
	args, err := rpcArgs(boxd.RPCRequest{Op: "build", Repo: "demo", Args: b})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "--context=--force; rm -rf /") || !slices.Contains(args, "--model=m") || args[len(args)-1] != "--force" {
		t.Fatalf("%q", args)
	}
	if _, err := rpcArgs(boxd.RPCRequest{Op: "build", Repo: "../x"}); err == nil {
		t.Fatal("a bad repo name passed")
	}
}

// serve on a v1 single box imports it, then runs the hub, the console and
// the daemon until stopped.
func TestServeImportsV1AndServes(t *testing.T) {
	e := setup(t)
	os.Remove(filepath.Join(e.state, "bmesh", "local-token"))
	e.writeConfig("[mesh]\nlisten = \"127.0.0.1:4222\"\n[host]\nname = \"k16\"\n[runner]\nkind = \"claude\"\n")
	os.WriteFile(filepath.Join(e.config, "repos.toml"), []byte("[repos.app]\npath = \"~/repos/app\"\n"), 0o600)
	a := &app{stdout: &syncBuffer{}, stderr: &syncBuffer{}, configPath: filepath.Join(e.config, "config.toml")}
	ctx, cancel := context.WithCancel(bg)
	ready := make(chan [2]string, 1)
	done := make(chan error, 1)
	go func() { done <- a.serve(ctx, serveOpts{listen: "127.0.0.1:0", console: "localhost:0", ready: ready}) }()
	var addrs [2]string
	select {
	case addrs = <-ready:
	case err := <-done:
		t.Fatalf("serve: %v\n%s", err, a.stderr)
	case <-time.After(20 * time.Second):
		t.Fatal("serve never became ready")
	}
	tok, _ := os.ReadFile(filepath.Join(e.state, "bmesh", "local-token"))
	if len(tok) == 0 {
		t.Fatal("no local token")
	}
	b, _ := os.ReadFile(filepath.Join(e.config, "config.toml"))
	if !strings.Contains(string(b), "[box]") || strings.Contains(string(b), "[mesh]") {
		t.Fatalf("config %s", b)
	}
	e.appendConfig("[hub]\nlisten = \"" + addrs[0] + "\"\n")
	if out := e.ok("repo", "list"); !strings.Contains(out, "app\tship") {
		t.Fatalf("the imported repo: %q", out)
	}
	if addrs[1] == addrs[0] {
		t.Fatalf("console on the hub's listener: %v", addrs)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not stop")
	}
}

// A fixer's M fix builds past the pending feedback of the family it clears
// (drained only at its end), while a build of any other family is still
// held by it, and a fixer builds only accepted specs.
func TestFixerBuildsPastItsOwnFamilysFeedback(t *testing.T) {
	e := setup(t)
	accepted := strings.Replace(strings.ReplaceAll(specOne, "001", "003"), "status: proposed", "status: accepted", 1)
	e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne, "docs/proposals/002-two.md": strings.ReplaceAll(specOne, "001", "002"),
		"docs/proposals/003-three.md": accepted})
	for _, n := range []store.Node{
		{Path: "demo-001", Role: "lead", Repo: "demo", Family: "demo-build-1", Host: testHost, State: store.Done},
		{Path: "demo-fix-1", Role: "fixer", Repo: "demo", Family: "demo-build-1", Host: testHost, State: store.Working},
	} {
		_, err := e.st.CreateNode(bg, n)
		must(t, err)
	}
	_, err := e.st.AddFeedback(bg, store.Feedback{Family: "demo-build-1", Repo: "demo", FromNode: "demo-001", Text: "a flag is gone"})
	must(t, err)
	if _, errs, code := runCLI(t, nil, "build", "demo", "003"); code != exitRefused || !strings.Contains(errs, "family demo-build-1 has 1 feedback pending") {
		t.Fatalf("another family past the feedback: %d %q", code, errs)
	}
	if _, errs, code := runCLI(t, nil, "build", "demo", "002", "--family", "demo-fix-1"); code != exitRefused || !strings.Contains(errs, "a fixer builds only accepted specs") {
		t.Fatalf("a fixer's unaccepted spec: %d %q", code, errs)
	}
	if out := e.ok("build", "demo", "003", "--family", "demo-fix-1"); !strings.Contains(out, "demo-003") {
		t.Fatalf("a fixer's M fix: %q", out)
	}
	waitTurn(t, e.root) // the lead's detached first turn, before TempDir's cleanup
}

// waitTurn waits for a detached session turn under root to write its output.
func waitTurn(t *testing.T, root string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		done := false
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Name() == "turn-1.json" {
				if fi, err := d.Info(); err == nil && fi.Size() > 0 {
					done = true
				}
			}
			return nil
		})
		if done {
			return
		}
	}
	t.Fatal("no session turn finished")
}

// bmesh fix with no --family clears the repo's one family with feedback
// pending, so its node's family is that docket, and refuses with none.
func TestFixPicksThePendingFamily(t *testing.T) {
	e := setup(t)
	e.repo("demo", map[string]string{"docs/proposals/001-one.md": specOne})
	if _, errs, code := runCLI(t, nil, "fix", "--repo", "demo"); code != exitRefused || !strings.Contains(errs, "no build family of demo has feedback pending") {
		t.Fatalf("no docket: %d %q", code, errs)
	}
	_, err := e.st.CreateNode(bg, store.Node{Path: "demo-001", Role: "lead", Repo: "demo", Family: "demo-build-1", Host: testHost, State: store.Done})
	must(t, err)
	_, err = e.st.AddFeedback(bg, store.Feedback{Family: "demo-build-1", Repo: "demo", FromNode: "demo-001", Text: "a flag is gone"})
	must(t, err)
	e.ok("fix", "--repo", "demo")
	if n, err := e.st.GetNode(bg, "demo-fix-1"); err != nil || n.Role != "fixer" || n.Family != "demo-build-1" {
		t.Fatalf("fixer %+v %v", n, err)
	}
	waitTurn(t, e.root)
}

// bmesh build past the 3-lead repo cap queues the remaining specs on
// build.<box>, is idempotent on repeat, surfaces queued and failed builds
// in status, holds another family, and cancels cleanly with --cancel.
func TestBuildQueuesPastSlotsStatusAndCancel(t *testing.T) {
	e := setup(t)
	mk := func(id, body string) string {
		return "---\nid: " + id + "\ntitle: Spec " + id + "\nkind: feature\nsize: M\njudge: neon\nstatus: accepted\nlens: eng\n---\n\n" + body + "\n"
	}
	e.repo("demo", map[string]string{
		"docs/proposals/001-one.md":   mk("001", "First"),
		"docs/proposals/002-two.md":   mk("002", "Second"),
		"docs/proposals/003-three.md": mk("003", "Third"),
		"docs/proposals/004-four.md":  mk("004", "Fourth"),
		"docs/proposals/005-five.md":  mk("005", "Depends on 001"),
	})

	out := e.ok("build", "demo", "001", "002", "003", "004", "005")
	for _, want := range []string{"started 001 ", "started 002 ", "started 003 ", "queued 004 ", "queued 005 ", "waits on 3 leads working on demo", "waits on 001 (accepted)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("build output missing %q:\n%s", want, out)
		}
	}
	waitTurn(t, e.root)

	// Repeat build of 004 in the same family is idempotent.
	dup := e.ok("build", "demo", "004", "--family", "demo-build-1")
	if !strings.Contains(dup, "already queued") {
		t.Fatalf("repeat queue output: %q", dup)
	}
	jobs, err := e.st.ListJobs(bg, store.JobFilter{Queue: boxd.BuildQueue(testHost), Repo: "demo", Statuses: []store.JobStatus{store.JobQueued}})
	must(t, err)
	if len(jobs) != 2 {
		t.Fatalf("queued build count = %d, want 2: %+v", len(jobs), jobs)
	}

	// status prints queued builds under leads:.
	st := e.ok("status")
	for _, want := range []string{"demo-004 queued on " + testHost, "demo-005 queued on " + testHost, "family demo-build-1"} {
		if !strings.Contains(st, want) {
			t.Fatalf("status missing %q:\n%s", want, st)
		}
	}

	// Mark leads 001-003 done: familyGate still holds a new family while 004/005 remain queued.
	for _, p := range []string{"demo-001", "demo-002", "demo-003"} {
		_, _, err := e.st.TransitionNode(bg, store.Transition{Path: p, To: store.Done, Kind: "done", Actor: "box:" + testHost, Text: "done"})
		must(t, err)
	}
	if _, errs, code := runCLI(t, nil, "build", "demo", "004"); code != exitRefused || !strings.Contains(errs, "family demo-build-1 has 2 queued build(s)") {
		t.Fatalf("familyGate with queued builds: %d %q", code, errs)
	}

	// Cancel refuses non-build jobs, cancels queued build jobs cleanly, and
	// status surfaces failed queued builds under needs you:.
	rj, err := e.st.EnqueueJob(bg, store.Job{Queue: "routine.verify", Repo: "demo", Requester: "box:" + testHost})
	must(t, err)
	if _, errs, code := runCLI(t, nil, "build", "--cancel", rj.ID); code != exitRefused || !strings.Contains(errs, "not a queued build") {
		t.Fatalf("cancel non-build job: %d %q", code, errs)
	}
	e.ok("build", "--cancel", jobs[0].ID)
	if j, err := e.st.GetJob(bg, jobs[0].ID); err != nil || j.Status != store.JobCancelled {
		t.Fatalf("cancelled job = %+v %v", j, err)
	}
	claimed, ok, err := e.st.ClaimJobID(bg, boxd.BuildQueue(testHost), jobs[1].ID, "box:"+testHost, 0)
	must(t, err)
	if !ok {
		t.Fatalf("ClaimJobID %s returned false", jobs[1].ID)
	}
	must(t, e.st.CompleteJob(bg, claimed.ID, "box:"+testHost, store.JobFail, "main is red", ""))
	stFail := e.ok("status")
	if !strings.Contains(stFail, "needs you:") || !strings.Contains(stFail, "queued build demo-") || !strings.Contains(stFail, "main is red") {
		t.Fatalf("status missing failed queued build under needs you:\n%s", stFail)
	}
}

func TestRepoDetailsFormat(t *testing.T) {
	prev := store.Repo{
		Name:         "tools",
		VerifyJSON:   `["python3 a.py"]`,
		SetupCmd:     "",
		RoutinesJSON: `["verify","review"]`,
		PluginsJSON:  `[]`,
		AutoClone:    false,
	}
	next := prev
	next.VerifyJSON = `["python3 a.py","python3 b.py --flag \"val\""]`

	got := strings.Join(repoDetails(&prev, next), "\n")
	want := strings.Join([]string{
		"verify (changed):",
		"  - python3 a.py",
		`  - python3 b.py --flag "val"`,
		"setup: none",
		"routines: verify, review",
		"plugins: none",
		"auto_clone: false",
	}, "\n")
	if got != want {
		t.Fatalf("repoDetails:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
