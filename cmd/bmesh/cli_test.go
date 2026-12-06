package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/testutil"
)

const testHost = "k16"

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestMain points every harness and git at fakes and a fixed identity, so
// no test reaches this box's claude, codex, agy, Keychain or git config.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "bmesh-cli-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fake := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755)
		return p
	}
	gitcfg := filepath.Join(dir, "gitconfig")
	os.WriteFile(gitcfg, []byte("[init]\n\tdefaultBranch = main\n[user]\n\tname = t\n\temail = t@t\n[commit]\n\tgpgsign = false\n"), 0o644)
	claude, _ := filepath.Abs("../../testdata/fake-claude.sh")
	agyModel, _ := filepath.Abs("../../testdata/fake-agy-model.sh")
	for k, v := range map[string]string{
		"BMESH_CLAUDE_COMMAND": "sh " + claude, "BMESH_AGY_COMMAND": "sh " + agyModel, "BMESH_CODEX_COMMAND": fake("codex", `echo '{"installed":[]}'`),
		"BMESH_ANTIGRAVITY_COMMAND": fake("agy", "echo '[]'"), "BMESH_ANTIGRAVITY_CONFIG_DIR": filepath.Join(dir, "agy"),
		"BMESH_KEY_STORE": "file", "BMESH_KEY_PASSPHRASE": "test passphrase", "BMESH_OSASCRIPT_COMMAND": "false",
		"GIT_CONFIG_GLOBAL": gitcfg, "GIT_CONFIG_NOSYSTEM": "1", "BMESH_TOKEN": "", "BMESH_NODE": "",
		"CLAUDE_CODE_SESSION_ID": "", "ANTIGRAVITY_CONVERSATION_ID": "", "ANTIGRAVITY_APP_DATA_DIR": "",
		"CODEX_THREAD_ID": "", "CODEX_HOME": "", "T3CODE_THREAD_ID": "", "T3_ACP_MCP_ENDPOINT": "",
		"T3_ACP_MCP_AUTHORIZATION": "", "BMESH_T3_COMMAND": "",
	} {
		os.Setenv(k, v)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// env is one box set up against a hub on an in-memory store: its own
// home, state and config dirs, the box registered with its key, and the
// operator speaking by the loopback secret (single box) unless multi.
type env struct {
	t                         *testing.T
	root, home, state, config string
	st                        *store.Store
	srv                       *hub.Server
	ts                        *httptest.Server
	key                       ed25519.PrivateKey
}

const localSecret = "local-secret"

func setup(t *testing.T) *env { return newEnv(t, false) }

func newEnv(t *testing.T, multi bool) *env {
	t.Helper()
	root := t.TempDir()
	e := &env{t: t, root: root, home: filepath.Join(root, "home"), state: filepath.Join(root, "state"), config: filepath.Join(root, "config")}
	for _, d := range []string{e.home, e.state, e.config} {
		os.MkdirAll(d, 0o700)
	}
	t.Setenv("HOME", e.home)
	t.Setenv("XDG_STATE_HOME", e.state)
	t.Setenv("BMESH_CACHE_DIR", filepath.Join(root, "cache"))
	t.Setenv("BMESH_CONFIG", filepath.Join(e.config, "config.toml"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	t.Setenv("FAKE_LOG", filepath.Join(root, "claude.log"))
	st, err := store.OpenMemory()
	must(t, err)
	t.Cleanup(func() { st.Close() })
	e.st = st
	cfg := hub.Config{Store: st, Logf: t.Logf, MultiBox: multi}
	if !multi {
		cfg.LocalToken, cfg.LocalBox = localSecret, testHost
	}
	e.srv, err = hub.New(cfg)
	must(t, err)
	e.ts = httptest.NewServer(e.srv.Handler())
	t.Cleanup(e.ts.Close)
	e.key, _, err = hosts.EnsureHostKey(filepath.Join(e.config, "host.key"))
	must(t, err)
	must(t, st.UpsertBox(context.Background(), store.Box{Name: testHost, Pubkey: e.key.Public().(ed25519.PublicKey), Role: "admin", ReposJSON: "{}"}))
	listen := strings.TrimPrefix(e.ts.URL, "http://")
	e.writeConfig("[box]\nname = \"" + testHost + "\"\nrole = \"admin\"\n[hub]\nlisten = \"" + listen + "\"\n[runner]\nkind = \"claude\"\nworktrees = \"" +
		filepath.Join(root, "wt") + "\"\ncheckouts = \"" + filepath.Join(root, "co") + "\"\n")
	if !multi {
		os.MkdirAll(filepath.Join(e.state, "bmesh"), 0o700)
		must(t, os.WriteFile(filepath.Join(e.state, "bmesh", "local-token"), []byte(localSecret+"\n"), 0o600))
	}
	return e
}

func (e *env) writeConfig(body string) {
	e.t.Helper()
	must(e.t, os.WriteFile(filepath.Join(e.config, "config.toml"), []byte(body), 0o600))
}

func (e *env) appendConfig(body string) {
	e.t.Helper()
	f, err := os.OpenFile(filepath.Join(e.config, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	must(e.t, err)
	f.WriteString(body)
	f.Close()
}

// runCLI runs bmesh with args and stdin (nil: none).
func runCLI(t *testing.T, stdin io.Reader, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	var out, errb bytes.Buffer
	code = run(args, stdin, &out, &errb)
	return out.String(), errb.String(), code
}

// ok runs bmesh and fails the test unless it exits 0; it returns stdout.
func (e *env) ok(args ...string) string {
	e.t.Helper()
	out, errs, code := runCLI(e.t, nil, args...)
	if code != 0 {
		e.t.Fatalf("bmesh %s: exit %d\nstdout %s\nstderr %s", strings.Join(args, " "), code, out, errs)
	}
	return out
}

// repo makes a bare origin with one commit on main and its checkout at
// ~/repos/<name>, and registers it (host this box); files are committed
// first.
func (e *env) repo(name string, files map[string]string) (checkout, bare string) {
	e.t.Helper()
	bare = filepath.Join(e.root, "remotes", name+".git")
	os.MkdirAll(bare, 0o755)
	testutil.Git(e.t, bare, "init", "-q", "--bare", "-b", "main")
	checkout = filepath.Join(e.home, "repos", name)
	os.MkdirAll(filepath.Dir(checkout), 0o755)
	testutil.Git(e.t, filepath.Dir(checkout), "clone", "-q", bare, checkout)
	testutil.Git(e.t, checkout, "checkout", "-q", "-b", "main")
	files["README.md"] = "# " + name + "\n"
	testutil.CommitFiles(e.t, checkout, files)
	testutil.Git(e.t, checkout, "push", "-q", "origin", "main")
	testutil.Git(e.t, checkout, "branch", "-q", "--set-upstream-to=origin/main")
	must(e.t, e.st.UpsertRepo(context.Background(), store.Repo{Name: name, Path: "~/repos/" + name, Mode: "ship", Host: testHost, Remote: bare}.Defaults()))
	return checkout, bare
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// syncBuffer is a bytes.Buffer safe to write from goroutines while read.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
