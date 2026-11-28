package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// configFile is --config, else $BMESH_CONFIG, else the default.
func (a *app) configFile() string {
	if a.configPath != "" {
		return a.configPath
	}
	return config.Path()
}

func (a *app) loadConfig() error {
	if a.cfg != nil {
		return nil
	}
	cfg, err := config.Load(a.configFile())
	if err != nil {
		return err
	}
	for _, l := range cfg.Ignored() {
		fmt.Fprintln(a.stderr, l)
	}
	a.cfg = cfg
	return nil
}

func stateDir() string { return config.StateDir() }

// localTokenPath is the single-box loopback secret serve writes (0600).
func localTokenPath() string { return filepath.Join(stateDir(), "local-token") }

// tokenDir is where each session's BMESH_TOKEN file lives.
func tokenDir() string { return filepath.Join(stateDir(), "tokens") }

func localNodes() boxd.LocalNodes {
	return boxd.LocalNodes{Dir: filepath.Join(stateDir(), "local-nodes")}
}

func (a *app) boxKeyPath() string { return hosts.HostKeyPath(a.cfg.ConfigDir()) }

// boxKey is this box's Ed25519 key (host.key beside the config).
func (a *app) boxKey() (ed25519.PrivateKey, error) {
	k, err := hosts.LoadHostKey(a.boxKeyPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, fail(exitRefused, "this box has no key (%s): run bmesh init", a.boxKeyPath())
	}
	return k, err
}

// client is a hub client for this box's hub with credentials ah.
func (a *app) client(ah hubclient.Auth) *hubclient.Client {
	c := hubclient.New(a.cfg.HubURL(), ah)
	c.HTTP = httpClient
	return c
}

// sessionNode is the node this process's environment makes it a session
// of: BMESH_TOKEN's node, else BMESH_NODE; "" outside a session. A
// session never speaks as the box.
func sessionNode() string {
	if p, _, ok := tokenNode(os.Getenv("BMESH_TOKEN")); ok {
		return p
	}
	return os.Getenv("BMESH_NODE")
}

// inSession is whether BMESH_TOKEN or BMESH_NODE is set.
func inSession() bool { return os.Getenv("BMESH_TOKEN") != "" || os.Getenv("BMESH_NODE") != "" }

// refuseInSession refuses what only the box (or the operator at its
// terminal) runs, from a node's session.
func refuseInSession(what string) error {
	if !inSession() {
		return nil
	}
	return fail(exitRefused, "refused: %s runs as the box, and this is node %s's session (BMESH_NODE or BMESH_TOKEN is set); run it from a terminal on the box",
		what, cmpOr(sessionNode(), "?"))
}

// boxAuth is how this box's own commands speak to the hub: as the
// operator by the loopback secret on a single box, else signed with the
// box key; never from a node's session.
func (a *app) boxAuth() (hubclient.Auth, error) {
	if err := refuseInSession("this command"); err != nil {
		return nil, err
	}
	if err := a.loadConfig(); err != nil {
		return nil, err
	}
	if !a.cfg.Member() {
		if b, err := os.ReadFile(localTokenPath()); err == nil && strings.TrimSpace(string(b)) != "" {
			return hubclient.LocalTokenAuth(strings.TrimSpace(string(b))), nil
		}
	}
	k, err := a.boxKey()
	if err != nil {
		return nil, err
	}
	return hubclient.BoxAuth(a.cfg.BoxName(), k), nil
}

// boxHub is the hub as this box (boxAuth), whatever session runs the
// command: dispatch starts sessions, which only the box may.
func (a *app) boxHub() (*hubclient.Client, error) {
	ah, err := a.boxAuth()
	if err != nil {
		return nil, err
	}
	return a.client(ah), nil
}

// hub is the hub as this command's node when one resolves (nodeHub: the
// session's, --node's, or the local node whose worktree holds this
// directory), else as this box. A session (BMESH_NODE or BMESH_TOKEN set)
// is always its node, never the box.
// shortcut: the t3 runner passes no env to its threads yet, so a T3
// session outside its worktree and without --node speaks as the box; pass
// env through T3 when it can.
func (a *app) hub() (*hubclient.Client, error) {
	if a.hc != nil {
		return a.hc, nil
	}
	c, _, err := a.nodeHub()
	if errors.Is(err, errNoNode) && !inSession() {
		c, err = a.boxHub()
	}
	if err != nil {
		return nil, err
	}
	a.hc = c
	return c, nil
}

// approvalHub is the hub signed with this box's approval key, read from
// the Keychain (or the sealed file) behind a bmesh dialog naming title and
// details.
func (a *app) approvalHub(title string, details ...string) (*hubclient.Client, ed25519.PrivateKey, error) {
	if err := refuseInSession("the approval key"); err != nil {
		return nil, nil, err
	}
	k, err := a.approvalKey(title, details...)
	if err != nil {
		return nil, nil, err
	}
	return a.client(hubclient.ApprovalAuth(a.cfg.BoxName(), k)), k, nil
}

func (a *app) keyStore() (hosts.Store, error) {
	return hosts.NewStore(a.cfg.KeyStoreKind(), a.cfg.ConfigDir(), a.stderr, a.passphrase)
}

// approvalKey reads this box's approval key: approve, else an earlier
// bmesh's admin key.
func (a *app) approvalKey(title string, details ...string) (ed25519.PrivateKey, error) {
	ks, err := a.keyStore()
	if err != nil {
		return nil, err
	}
	name := hosts.KeyApprove
	if ok, err := ks.Exists(name); err == nil && !ok {
		if ok, _ := ks.Exists(hosts.KeyAdmin); ok {
			name = hosts.KeyAdmin
		}
	}
	return ks.Get(name, hosts.Request{Title: title, Details: details})
}

// passphrase asks on the terminal for the file key store's passphrase.
func (a *app) passphrase(prompt string, confirm bool) ([]byte, error) {
	if v := os.Getenv("BMESH_KEY_PASSPHRASE"); v != "" { // tests, and boxes with no terminal
		return []byte(v), nil
	}
	f, ok := a.stdin.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return nil, fail(exitRefused, "the approval key's passphrase needs a terminal")
	}
	fmt.Fprint(a.stderr, prompt+": ")
	p, err := term.ReadPassword(int(f.Fd()))
	fmt.Fprintln(a.stderr)
	if err != nil {
		return nil, err
	}
	if confirm {
		fmt.Fprint(a.stderr, "again: ")
		q, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(a.stderr)
		if err != nil {
			return nil, err
		}
		if string(p) != string(q) || len(p) == 0 {
			return nil, fail(exitRefused, "the passphrases differ, or are empty")
		}
	}
	return p, nil
}

// errNoNode is identity's error when no node resolves.
var errNoNode = fail(exitUsage, "no node for this directory; pass --node or set BMESH_NODE")

// givenNode is the node path --node, else BMESH_NODE, names; "" for none.
func (a *app) givenNode() string { return cmp.Or(a.node, os.Getenv("BMESH_NODE")) }

// localNode is the session this box started that this command runs as:
// --node or BMESH_NODE, else the one whose worktree holds this directory.
// In a session it may be the session's node or one under it on this box
// (a lead's executor shares its lead's env), never another.
func (a *app) localNode() (boxd.LocalNode, bool, error) {
	if inSession() && sessionNode() == "" {
		return boxd.LocalNode{}, false, fail(exitRefused, "refused: BMESH_TOKEN is invalid and BMESH_NODE is unset")
	}
	ln, ok, err := a.resolveNode()
	if s := sessionNode(); err == nil && s != "" && ln.Path != "" && ln.Path != s && !strings.HasPrefix(ln.Path, s+".") {
		return ln, false, fail(exitRefused, "refused: this is node %s's session; it may not act as node %s", s, ln.Path)
	}
	return ln, ok, err
}

func (a *app) resolveNode() (boxd.LocalNode, bool, error) {
	if p := a.givenNode(); p != "" {
		if !auth.ValidNodePath(p) {
			return boxd.LocalNode{}, false, fail(exitUsage, "node %q is not a node path", p)
		}
		ln, ok, err := localNodes().Load(p)
		if !ok && err == nil {
			ln = boxd.LocalNode{Path: p}
		}
		return ln, ok, err
	}
	if p, role, ok := tokenNode(os.Getenv("BMESH_TOKEN")); ok {
		ln, found, err := localNodes().Load(p)
		if !found && err == nil {
			ln = boxd.LocalNode{Path: p, Role: role}
		}
		return ln, found, err
	}
	top, err := gitOut(context.Background(), ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return boxd.LocalNode{}, false, nil
	}
	all, _ := localNodes().List()
	want := resolved(top)
	for _, ln := range all {
		if ln.Worktree != "" && resolved(ln.Worktree) == want {
			return ln, true, nil
		}
	}
	return boxd.LocalNode{}, false, nil
}

// nodeHub is the hub as this command's node, and the node: BMESH_TOKEN
// when it is that node's, else the node's token file, minted again from
// the box key when it is missing or near its end.
func (a *app) nodeHub() (*hubclient.Client, boxd.LocalNode, error) {
	if err := a.loadConfig(); err != nil {
		return nil, boxd.LocalNode{}, err
	}
	ln, ok, err := a.localNode()
	if err != nil {
		return nil, ln, err
	}
	if ln.Path == "" {
		return nil, ln, errNoNode
	}
	a.self = ln.Path
	// The session's token, until its last hour: a session on this box
	// then reads its token file, minted afresh.
	if tok := os.Getenv("BMESH_TOKEN"); tok != "" {
		if p, _, exp, _ := tokenClaims(tok); p == ln.Path && (!ok || time.Until(exp) > time.Hour) {
			return a.client(hubclient.NodeTokenAuth(tok)), ln, nil
		}
	}
	if !ok {
		return nil, ln, fail(exitRefused, "node %s is no session this box started; run it on its own box", ln.Path)
	}
	tok, err := a.nodeToken(ln)
	if err != nil {
		return nil, ln, err
	}
	return a.client(hubclient.NodeTokenAuth(tok)), ln, nil
}

// tokenLife is a node token's life: the most auth takes.
const tokenLife = auth.MaxTokenTTL

// nodeToken is ln's token from its file, minted afresh from the box key
// when missing or within an hour of its end.
// shortcut: the box key is readable by every session of this user, so a
// fresh token is minted locally; a token the daemon refreshes would keep
// the key from sessions, once the runner can pass env to them.
func (a *app) nodeToken(ln boxd.LocalNode) (string, error) {
	path := cmp.Or(ln.TokenPath, filepath.Join(tokenDir(), ln.Path+".token"))
	if b, err := os.ReadFile(path); err == nil {
		tok := strings.TrimSpace(string(b))
		if exp, ok := tokenExpiry(tok); ok && time.Until(exp) > time.Hour {
			return tok, nil
		}
	}
	return a.mintToken(ln.Path, ln.Role, path)
}

// mintToken signs a token for node path in role with the box key and
// writes it to file (0600).
func (a *app) mintToken(path, role, file string) (string, error) {
	k, err := a.boxKey()
	if err != nil {
		return "", err
	}
	now := time.Now()
	tok, err := auth.MintNodeToken(k, auth.Claims{Box: a.cfg.BoxName(), NodePath: path, Role: role, IssuedAt: now, ExpiresAt: now.Add(tokenLife)})
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", err
	}
	return tok, os.WriteFile(file, []byte(tok+"\n"), 0o600)
}

// tokenClaims reads a node token's claims without checking them (the hub
// does): its node, role and end.
func tokenClaims(tok string) (node, role string, exp time.Time, ok bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", "", time.Time{}, false
	}
	b, err := decodeB64(parts[1])
	if err != nil {
		return "", "", time.Time{}, false
	}
	var c struct {
		Node string `json:"node"`
		Role string `json:"role"`
		Exp  int64  `json:"exp"`
	}
	if json.Unmarshal(b, &c) != nil || c.Exp == 0 || !auth.ValidNodePath(c.Node) {
		return "", "", time.Time{}, false
	}
	return c.Node, c.Role, time.Unix(c.Exp, 0), true
}

func tokenExpiry(tok string) (time.Time, bool) {
	_, _, exp, ok := tokenClaims(tok)
	return exp, ok
}

// tokenNode is the node BMESH_TOKEN speaks for.
func tokenNode(tok string) (node, role string, ok bool) {
	node, role, _, ok = tokenClaims(tok)
	return node, role, ok
}

// Repos

// repos is the hub's registry.
func (a *app) repos(ctx context.Context) ([]store.Repo, error) {
	c, err := a.hub()
	if err != nil {
		return nil, err
	}
	return c.ListRepos(ctx)
}

// repo is a registry row by name.
func (a *app) repo(ctx context.Context, name string) (store.Repo, error) {
	c, err := a.hub()
	if err != nil {
		return store.Repo{}, err
	}
	r, err := c.GetRepo(ctx, name)
	if errors.Is(err, hubclient.ErrNotFound) {
		return r, fail(exitUsage, "%s is not in the registry (bmesh repo list)", name)
	}
	return r.Defaults(), err
}

// repoDir is r's checkout on this box.
func repoDir(r store.Repo) string {
	home, _ := os.UserHomeDir()
	return r.Dir(home)
}

// repoAt is the registry row whose checkout holds dir (a worktree counts
// as its repo's).
func (a *app) repoAt(ctx context.Context, dir string) (store.Repo, error) {
	rs, err := a.repos(ctx)
	if err != nil {
		return store.Repo{}, err
	}
	at := dir
	if common, err := gitOut(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
		at = filepath.Dir(common)
	}
	at = resolved(at)
	for _, r := range rs {
		if p := repoDir(r); p != "" && resolved(p) == at {
			return r.Defaults(), nil
		}
	}
	return store.Repo{}, fail(exitUsage, "%s is no registry repo's checkout; pass --repo", dir)
}

// repoFlag is the row --repo names, else the one this directory is in.
func (a *app) repoFlag(ctx context.Context, name string) (store.Repo, error) {
	if name != "" {
		return a.repo(ctx, name)
	}
	return a.repoAt(ctx, ".")
}

// configRepo is r as the briefs and scaffold read a row.
func configRepo(r store.Repo) config.Repo {
	r = r.Defaults()
	if r.SetupCmd == "" {
		r.SetupTimeout, r.SetupInputsJSON = "", "[]"
	}
	return config.Repo{Name: r.Name, Path: r.Path, Mode: r.Mode, Remote: r.Remote, Host: r.Host, UXHost: r.UXHost,
		Verify: jsonList(r.VerifyJSON), Surfaces: jsonList(r.SurfacesJSON), Pin: r.Pin, Routines: jsonList(r.RoutinesJSON),
		Code: jsonList(r.CodeJSON), Setup: r.SetupCmd, SetupInputs: jsonList(r.SetupInputsJSON), SetupTimeout: r.SetupTimeout}
}

// storeRepo is a repos.toml row as the hub keeps it; plugins and
// auto_clone are the hub's own, kept from was.
func storeRepo(c config.Repo, was store.Repo) store.Repo {
	r := was
	r.Name, r.Path, r.Mode, r.Remote, r.Host, r.UXHost, r.Pin = c.Name, c.Path, c.Mode, c.Remote, c.Host, c.UXHost, c.Pin
	r.VerifyJSON, r.SurfacesJSON, r.RoutinesJSON, r.CodeJSON = mustJSON(nonNil(c.Verify)), mustJSON(nonNil(c.Surfaces)), mustJSON(nonNil(c.Routines)), mustJSON(nonNil(c.Code))
	r.SetupCmd, r.SetupInputsJSON, r.SetupTimeout = c.Setup, mustJSON(nonNil(c.SetupInputs)), c.SetupTimeout
	return r.Defaults()
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

func jsonList(s string) []string {
	var out []string
	if json.Unmarshal([]byte(s), &out) != nil {
		return nil
	}
	return out
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Helpers

// cmdCtx bounds a one-shot command.
func cmdCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Minute)
}

// gitOut runs git in dir and returns its trimmed stdout; a failure
// carries git's stderr.
func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		msg := err.Error()
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			msg = strings.TrimSpace(string(ee.Stderr))
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(string(out)), nil
}

// resolved is p absolute with symlinks resolved, or cleaned when that fails.
func resolved(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// uuid4 returns a random RFC 4122 version 4 UUID.
func uuid4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
