package boxd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/runner"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

var bg = context.Background()

// TestMain points every harness command at a fake that lists nothing, so
// no test reaches the box's real claude, codex or agy, and gives git a
// clean, fixed identity.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "boxd-harness-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fake := func(name, reply string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho '"+reply+"'\n"), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return p
	}
	gitcfg := filepath.Join(dir, "gitconfig")
	os.WriteFile(gitcfg, []byte("[init]\n\tdefaultBranch = main\n"), 0o644)
	for k, v := range map[string]string{
		"BMESH_CLAUDE_COMMAND": fake("claude", "[]"), "BMESH_AGY_COMMAND": fake("agy-model", "[]"), "BMESH_CODEX_COMMAND": fake("codex", `{"installed":[]}`),
		"BMESH_ANTIGRAVITY_COMMAND":    fake("agy", "[]"),
		"BMESH_ANTIGRAVITY_CONFIG_DIR": filepath.Join(dir, "agy"),
		"GIT_CONFIG_GLOBAL":            gitcfg, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com",
	} {
		os.Setenv(k, v)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

const localSecret = "local-secret"

// env is a hub on an in-memory store behind httptest, one joined box and
// the operator acting on it by the loopback secret (single-box mode).
type env struct {
	t        *testing.T
	st       *store.Store
	ts       *httptest.Server
	op       *hubclient.Client
	box      *hubclient.Client
	approval *hubclient.Client // the box's approval (Keychain) key; nil unless joined with one
	name     string
	role     string
	priv     ed25519.PrivateKey
	appPub   ed25519.PublicKey
	appPriv  ed25519.PrivateKey
	root     string

	flakeMu sync.Mutex
	flaky   func(r *http.Request) bool // a request it says yes to gets a 503
}

// flake has the hub answer 503 to each request f says yes to, until reset
// with nil.
func (e *env) flake(f func(r *http.Request) bool) {
	e.flakeMu.Lock()
	e.flaky = f
	e.flakeMu.Unlock()
}

func newEnv(t *testing.T, role string) *env {
	t.Helper()
	t.Parallel()
	st, err := store.OpenMemory()
	must(t, err)
	t.Cleanup(func() { st.Close() })
	hubPub, _, _ := ed25519.GenerateKey(rand.Reader)
	e := &env{t: t, st: st, name: "k16", role: role, root: t.TempDir()}
	srv, err := hub.New(hub.Config{Store: st, HubKey: hubPub, LocalToken: localSecret, LocalBox: e.name,
		KeepAlive: 50 * time.Millisecond, Logf: t.Logf})
	must(t, err)
	h := srv.Handler()
	e.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.flakeMu.Lock()
		f := e.flaky
		e.flakeMu.Unlock()
		if f != nil && f(r) {
			http.Error(w, "flaky hub", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(e.ts.Close)
	e.op = e.client(hubclient.LocalTokenAuth(localSecret))
	return e
}

func (e *env) client(a hubclient.Auth) *hubclient.Client {
	c := hubclient.New(e.ts.URL, a)
	c.MinBackoff, c.MaxBackoff = 5*time.Millisecond, 50*time.Millisecond
	return c
}

// join adds the box to the mesh, with an approval key when withApproval:
// after that the operator's edits that need the human's say-so wait.
func (e *env) join(withApproval bool) {
	e.t.Helper()
	inv, err := e.op.Invite(bg, e.name, e.role, 0)
	must(e.t, err)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	if withApproval {
		e.appPub, e.appPriv, _ = ed25519.GenerateKey(rand.Reader)
	}
	_, err = e.client(nil).JoinWithApprovalKey(bg, inv.Code, e.name, pub, e.appPub)
	must(e.t, err)
	e.priv = priv
	e.box = e.client(hubclient.BoxAuth(e.name, priv))
	if withApproval {
		e.approval = e.client(hubclient.ApprovalAuth(e.name, e.appPriv))
	}
}

func (e *env) home() string { return filepath.Join(e.root, "home") }

// config is a daemon config for the box with every timer long, so only
// what a test does moves it, and the plugin hooks faked.
func (e *env) config() Config {
	return Config{
		Hub: e.box, BoxName: e.name, BoxRole: e.role,
		StateDir: filepath.Join(e.root, "state"), WorktreesRoot: filepath.Join(e.root, "wt"), Home: e.home(),
		VersionLabel: "test", HeartbeatEvery: time.Hour, ReconcileEvery: time.Hour, PollEvery: time.Hour,
		PruneEvery: time.Hour, UpdateEvery: time.Hour, JobEvery: time.Hour, JobHeartbeat: 50 * time.Millisecond,
		Logger:          slog.New(slog.NewTextHandler(tlog{e.t}, &slog.HandlerOptions{Level: slog.LevelInfo})),
		EnsurePlugin:    func(context.Context) ([]string, error) { return nil, nil },
		SyncRepoPlugins: func(context.Context, plugin.SyncOptions) ([]string, error) { return nil, nil },
	}
}

// start runs a daemon on cfg until the test ends; the returned channel
// carries Run's error.
func (e *env) start(cfg Config) (*Daemon, <-chan error) {
	e.t.Helper()
	d, err := New(cfg)
	must(e.t, err)
	ctx, cancel := context.WithCancel(bg)
	result := make(chan error, 1)
	finished := make(chan struct{})
	go func() { result <- d.Run(ctx); close(finished) }()
	e.t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			e.t.Error("daemon did not stop")
		}
	})
	return d, result
}

type tlog struct{ t *testing.T }

func (w tlog) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// run runs git in dir, failing the test on error.
func run(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// origin makes a bare origin for name with one commit on main and a dev
// clone the test commits from; it returns both.
func (e *env) origin(name string) (bare, dev string) {
	e.t.Helper()
	bare = filepath.Join(e.root, "remotes", name+".git")
	dev = filepath.Join(e.root, "dev", name)
	must(e.t, os.MkdirAll(bare, 0o755))
	run(e.t, bare, "init", "--quiet", "--bare", "--initial-branch=main")
	must(e.t, os.MkdirAll(filepath.Dir(dev), 0o755))
	run(e.t, filepath.Dir(dev), "clone", "--quiet", bare, dev)
	commit(e.t, dev, "README.md", "# "+name+"\n", "first")
	run(e.t, dev, "push", "--quiet", "origin", "HEAD:main")
	return bare, dev
}

// clone clones bare to the box's checkout of name, under home/repos.
func (e *env) clone(bare, name string) string {
	e.t.Helper()
	dir := filepath.Join(e.home(), "repos", name)
	must(e.t, os.MkdirAll(filepath.Dir(dir), 0o755))
	run(e.t, filepath.Dir(dir), "clone", "--quiet", bare, dir)
	return dir
}

// commit writes file in dir and commits it; it returns the commit.
func commit(t testing.TB, dir, file, content, msg string) string {
	t.Helper()
	p := filepath.Join(dir, file)
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(content), 0o644))
	run(t, dir, "add", "--", file)
	run(t, dir, "commit", "--quiet", "-m", msg)
	return run(t, dir, "rev-parse", "HEAD")
}

func (e *env) putRepo(r store.Repo) {
	e.t.Helper()
	_, err := e.op.PutRepo(bg, r)
	must(e.t, err)
}

// fakeRunner records every call by thread; a keyed send is noted as a
// send, its key kept apart.
type fakeRunner struct {
	mu      sync.Mutex
	calls   []string
	keys    []string        // "<thread> <key>" per keyed send
	running map[string]bool // threads whose turn is running
}

func (f *fakeRunner) setRunning(thread string, on bool) {
	f.mu.Lock()
	if f.running == nil {
		f.running = map[string]bool{}
	}
	f.running[thread] = on
	f.mu.Unlock()
}

func (f *fakeRunner) note(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeRunner) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeRunner) has(prefix string) bool {
	for _, c := range f.Calls() {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func (f *fakeRunner) Start(context.Context, runner.StartSpec) (runner.Started, error) {
	return runner.Started{}, errors.New("fake runner starts nothing")
}

func (f *fakeRunner) Status(_ context.Context, thread string) (runner.Status, error) {
	f.note("status " + thread)
	f.mu.Lock()
	defer f.mu.Unlock()
	return runner.Status{Known: true, Running: f.running[thread]}, nil
}

func (f *fakeRunner) Send(_ context.Context, thread, text string) error {
	f.note("send " + thread + " " + text)
	return nil
}

func (f *fakeRunner) SendWithKey(_ context.Context, thread, text, key string) error {
	f.mu.Lock()
	f.keys = append(f.keys, thread+" "+key)
	f.mu.Unlock()
	f.note("send " + thread + " " + text)
	return nil
}

func (f *fakeRunner) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.keys...)
}

func (f *fakeRunner) Forget(thread string) { f.note("forget " + thread) }

func (f *fakeRunner) Interrupt(_ context.Context, thread string) error {
	f.note("interrupt " + thread)
	return nil
}
