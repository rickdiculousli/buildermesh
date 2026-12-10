package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rickdiculousli/buildermesh/addons"
	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/boxd"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/migrate"
	"github.com/rickdiculousli/buildermesh/internal/runner"
	"github.com/rickdiculousli/buildermesh/internal/selfupdate"
	"github.com/rickdiculousli/buildermesh/internal/session"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/usage"
	"github.com/rickdiculousli/buildermesh/internal/webv2"
)

const serveUsage = "usage: bmesh serve [--hub] [--listen ADDR] [--console-listen ADDR] [--check] [--restart [--detach]]"

// errReexec is serve's return once the daemon drained for a newer binary:
// the caller re-execs it.
var errReexec = errors.New("serve: re-exec onto the new binary")

// httpClient is every hub client's; tests may swap it.
var httpClient = &http.Client{}

func (a *app) cmdServe(args []string) error {
	fs := a.flags("serve")
	hubFlag := fs.Bool("hub", false, "run the mesh's hub here, on [hub] listen, for every box")
	listen := fs.String("listen", "", "the hub's address (default [hub] listen)")
	consoleListen := fs.String("console-listen", "", "the console's loopback address (default [serve] console_listen)")
	check := fs.Bool("check", false, "validate the config and exit: 0 ok, 78 refused")
	restart := fs.Bool("restart", false, "run serve as a child and start it again whenever it exits")
	detachF := fs.Bool("detach", false, "with --restart, on Windows: start the supervisor with no console window and return")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *detachF && !*restart {
		return fail(exitUsage, serveUsage)
	}
	if *check {
		if err := a.loadServiceConfig(); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "config ok: %s\n", a.configFile())
		return nil
	}
	exe, err := executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if *restart {
		if err != nil {
			return fmt.Errorf("serve --restart: no binary path to start: %w", err)
		}
		return a.superviseServe(exe, args, *detachF)
	}
	if err != nil {
		fmt.Fprintf(a.stderr, "bmesh serve: no binary path, so no self-update: %v\n", err)
		exe = ""
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	err = a.serve(ctx, serveOpts{hub: *hubFlag, listen: *listen, console: *consoleListen, exe: exe})
	if errors.Is(err, errReexec) {
		if ctx.Err() != nil {
			return nil
		}
		stop()
		fmt.Fprintf(a.stderr, "bmesh serve: restarting as %s\n", exe)
		return reexec(exe)
	}
	return err
}

// loadServiceConfig is loadConfig for serve, which a service starts: a
// refusal exits exitConfig, which the units init --service writes don't
// restart on.
func (a *app) loadServiceConfig() error {
	if err := a.loadConfig(); err != nil {
		return fail(exitConfig, "config check failed: %v", err)
	}
	return nil
}

// superviseServe is serve --restart: the supervisor, with serve's own
// arguments for the child. With detach (Windows) it starts itself again
// with no console window and returns. On Windows the supervisor and the
// child write to serve.log in the state dir, there being no journal there.
func (a *app) superviseServe(exe string, args []string, detachIt bool) error {
	logPath := filepath.Join(stateDir(), "serve.log")
	if detachIt {
		pid, err := detach(exe, append([]string{"serve", "--restart"}, childArgs(a.configPath, args)[1:]...))
		if err != nil {
			return fail(exitUsage, "serve --detach: %v", err)
		}
		fmt.Fprintf(a.stderr, "bmesh serve: supervisor started with no window (pid %d); log in %s\n", pid, logPath)
		return nil
	}
	var out io.Writer = a.stderr
	if runtime.GOOS == "windows" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			return err
		}
		l, err := openRotLog(logPath, serveLogMax)
		if err != nil {
			return err
		}
		defer l.Close()
		fmt.Fprintf(a.stderr, "bmesh serve --restart: log in %s\n", logPath)
		out = l
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return newSupervisor(exe, childArgs(a.configPath, args), out).run(ctx)
}

// serveOpts are serve's flags; ready, when set, gets the hub's and the
// console's bound addresses (tests listen on port 0).
type serveOpts struct {
	hub                  bool
	listen, console, exe string
	ready                chan<- [2]string
}

// serve runs this box until ctx ends: the v1 import on a first start, the
// hub and the console when this box is the hub (a single box, or --hub),
// the daemon, the usage pass and the add-ons.
func (a *app) serve(ctx context.Context, o serveOpts) error {
	// One serve per state dir: a second would run every controller twice.
	unlock, ok, err := selfupdate.TryLock(filepath.Join(stateDir(), "serve"))
	if err != nil {
		return err
	}
	if !ok {
		return fail(exitConfig, "refused: another bmesh serve runs in %s (it holds serve.lock); stop it first", stateDir())
	}
	defer unlock()
	if err := a.importV1(ctx); err != nil {
		return err
	}
	if err := a.loadServiceConfig(); err != nil {
		return err
	}
	cfg := a.cfg
	box := cfg.BoxName()
	if !auth.ValidBoxName(box) {
		return fail(exitConfig, "config check failed: box name %q: set [box] name", box)
	}
	log := slog.New(slog.NewTextHandler(a.stderr, nil))
	key, created, err := hosts.EnsureHostKey(a.boxKeyPath())
	if err != nil {
		return err
	}
	if created {
		log.Info("serve: made this box's key", "path", a.boxKeyPath())
	}
	approvalPub := a.approvalPub()
	listen := cmpOr(o.listen, cfg.Hub.Listen)
	hubHere := !cfg.Member()
	multi := o.hub || hubHere && !loopbackAddr(listen)
	// Every goroutine serve starts is done before it returns; the deferred
	// cancel runs first (defers run last-in first), so a return on an
	// error after they started never waits on them forever.
	var wg sync.WaitGroup
	defer wg.Wait()
	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	spawn := func(f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
	errc := make(chan error, 4)
	hubURL := cfg.HubURL()
	var st *store.Store
	if hubHere {
		if st, err = store.Open(filepath.Join(stateDir(), "hub.db")); err != nil {
			return err
		}
		defer st.Close()
		if err := a.registerSelf(ctx, st, key, approvalPub); err != nil {
			return err
		}
		// A hub holding other boxes (an imported v1 mesh's) serves them, so
		// it is the mesh's; the hub refuses the local token there, which
		// the CLI would otherwise send.
		boxes, err := st.ListBoxes(ctx)
		if err != nil {
			return err
		}
		multi = multi || len(boxes) > 1
		localToken := ""
		if multi {
			os.Remove(localTokenPath())
		} else if localToken, err = ensureLocalToken(); err != nil {
			return err
		}
		retention := store.DefaultRetention
		if cfg.Routines.KeepResults > 0 {
			retention.Results = cfg.Routines.KeepResults
		}
		srv, err := hub.New(hub.Config{Store: st, HubKey: key.Public().(ed25519.PublicKey), LocalToken: localToken, LocalBox: box,
			MultiBox: multi, Listen: listen, TLSCert: cfg.Expand(cfg.Hub.TLSCert), TLSKey: cfg.Expand(cfg.Hub.TLSKey),
			AllowedHosts: cfg.Hub.AllowedHosts, Retention: &retention, Logf: func(f string, v ...any) { log.Info(fmt.Sprintf(f, v...)) }})
		if err != nil {
			return err
		}
		consoleAddr := cmpOr(o.console, cfg.Serve.ConsoleListen)
		if !loopbackAddr(consoleAddr) {
			return fail(exitConfig, "config check failed: the console listens on loopback only, not %s", consoleAddr)
		}
		console := webv2.Handler(st, webv2.Options{AllowedHosts: cfg.Hub.AllowedHosts, ThreadURL: a.threadURL})
		hubAddr, conAddr, err := a.listenHub(ctx, srv, listen, consoleAddr, console, errc, spawn)
		if err != nil {
			return err
		}
		hubURL = hubScheme(cfg) + "://" + dialAddr(hubAddr)
		mode := "single box"
		if multi {
			mode = "hub for the mesh"
		}
		log.Info("serve: hub", "mode", mode, "listen", hubAddr, "console", "http://"+conAddr, "box", box)
		if o.ready != nil {
			o.ready <- [2]string{hubAddr, conAddr}
		}
	} else {
		log.Info("serve: member", "hub", hubURL, "box", box)
	}
	c := hubclient.New(hubURL, hubclient.BoxAuth(box, key))
	c.HTTP = httpClient
	d, err := a.daemon(c, key, approvalPub, o.exe, log)
	if err != nil {
		return err
	}
	spawn(func() { a.usageLoop(ctx, c, log) })
	spawn(func() { a.hereLoop(ctx, c) })
	for _, name := range cfg.Addons.Enable {
		if run, ok := addons.Registry[name]; ok {
			dir := filepath.Join(stateDir(), "addons", name)
			spawn(func() { run(ctx, addons.Env{Cfg: cfg, Host: box, StateDir: dir, Hub: c, Log: log.With("addon", name)}) })
		}
	}
	spawn(func() {
		if err := d.Run(ctx); err != nil || ctx.Err() == nil {
			errc <- err
		} else {
			errc <- nil
		}
	})
	err = <-errc
	cancel()
	if errors.Is(err, boxd.ErrRestart) {
		if parent.Err() != nil {
			return nil
		}
		return errReexec
	}
	return err
}

// importV1 runs the one-shot v1 import before the config is read: a hub
// box's import goes into its store.
func (a *app) importV1(ctx context.Context) error {
	if _, err := os.Stat(migrate.Marker(stateDir())); err == nil {
		return nil
	}
	var st *store.Store
	member, err := migrate.Member(a.configFile())
	if err != nil {
		return fail(exitConfig, "config check failed: %v", err)
	}
	if !member {
		if st, err = store.Open(filepath.Join(stateDir(), "hub.db")); err != nil {
			return err
		}
		defer st.Close()
	}
	cache, _ := config.CacheDir()
	_, err = migrate.AutoImport(ctx, migrate.Options{ConfigPath: a.configFile(), StateDir: stateDir(), CacheDir: cache, Store: st,
		Logf: func(f string, v ...any) { fmt.Fprintf(a.stderr, "bmesh serve: "+f+"\n", v...) }})
	return err
}

// approvalPub is this box's approval key's public half (approval.pub,
// written at init or by the import); nil when it has none.
func (a *app) approvalPub() ed25519.PublicKey {
	b, err := os.ReadFile(filepath.Join(a.cfg.ConfigDir(), "approval.pub"))
	if err != nil {
		return nil
	}
	k, err := hosts.ParseKey(strings.TrimSpace(string(b)))
	if err != nil {
		return nil
	}
	return k
}

// registerSelf puts this box on its own hub with its key, keeping what the
// hub knows of it.
func (a *app) registerSelf(ctx context.Context, st *store.Store, key ed25519.PrivateKey, approvalPub ed25519.PublicKey) error {
	name := a.cfg.BoxName()
	b, err := st.GetBox(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	pub := key.Public().(ed25519.PublicKey)
	if err == nil && bytes.Equal(b.Pubkey, pub) && b.Role == a.cfg.Box.Role && bytes.Equal(b.ApprovalPubkey, approvalPub) {
		return nil
	}
	b.Name, b.Pubkey, b.Role, b.ApprovalPubkey = name, pub, a.cfg.Box.Role, approvalPub
	if b.OS == "" {
		b.OS = runtime.GOOS
	}
	if b.ReposJSON == "" {
		b.ReposJSON = "{}"
	}
	return st.UpsertBox(ctx, b)
}

// ensureLocalToken is the single-box loopback secret, made once (0600).
func ensureLocalToken() (string, error) {
	if b, err := os.ReadFile(localTokenPath()); err == nil && len(bytes.TrimSpace(b)) > 0 {
		return string(bytes.TrimSpace(b)), nil
	}
	tok, err := auth.NewLocalToken()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return "", err
	}
	return tok, os.WriteFile(localTokenPath(), []byte(tok+"\n"), 0o600)
}

// listenHub serves the hub on listen and the console on consoleAddr, one
// listener when they are the same address (the hub's API at /v1 and
// /metrics beside the console's page); it returns the bound addresses.
func (a *app) listenHub(ctx context.Context, srv *hub.Server, listen, consoleAddr string, console http.Handler, errc chan<- error, spawn func(func())) (string, string, error) {
	tls := a.cfg.Hub.TLSCert != ""
	if err := auth.ValidateBindAddr(listen, tls); err != nil {
		return "", "", fail(exitConfig, "config check failed: [hub] listen: %v", err)
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return "", "", err
	}
	spawn(func() { srv.Run(ctx) })
	h := srv.Handler()
	same := consoleAddr == listen
	if same {
		mux := http.NewServeMux()
		mux.Handle("/v1/", h)
		mux.Handle("/metrics", h)
		mux.Handle("/", console)
		h = mux
	}
	serveOn(ctx, ln, h, tls, a.cfg, errc, spawn)
	conAddr := ln.Addr().String()
	if !same {
		cl, err := net.Listen("tcp", consoleAddr)
		if err != nil {
			ln.Close()
			return "", "", fmt.Errorf("console: %w", err)
		}
		serveOn(ctx, cl, console, false, a.cfg, errc, spawn)
		conAddr = cl.Addr().String()
	}
	return ln.Addr().String(), conAddr, nil
}

func serveOn(ctx context.Context, ln net.Listener, h http.Handler, tls bool, cfg *config.Config, errc chan<- error, spawn func(func())) {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	spawn(func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		if srv.Shutdown(sctx) != nil {
			srv.Close()
		}
	})
	spawn(func() {
		var err error
		if tls {
			err = srv.ServeTLS(ln, cfg.Expand(cfg.Hub.TLSCert), cfg.Expand(cfg.Hub.TLSKey))
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case errc <- fmt.Errorf("http %s: %w", ln.Addr(), err):
			default:
			}
		}
	})
}

func hubScheme(cfg *config.Config) string {
	if cfg.Hub.TLSCert != "" {
		return "https"
	}
	return "http"
}

// dialAddr is a bound address as a client dials it.
func dialAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// loopbackAddr is whether addr's host is loopback.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// threadURL is a node's T3 console link from [console].
func (a *app) threadURL(n store.Node) string {
	tmpl := a.cfg.Console.ThreadURL
	if n.Host != a.cfg.BoxName() {
		tmpl = a.cfg.Console.Hosts[n.Host]
	}
	if tmpl == "" || n.RunnerThread == "" {
		return ""
	}
	return config.ThreadLink(tmpl, n.RunnerThread)
}

// daemon is this box's boxd, wired to the runner, the lander, the box RPC
// and the self-update the config names.
func (a *app) daemon(c *hubclient.Client, key ed25519.PrivateKey, approvalPub ed25519.PublicKey, exe string, log *slog.Logger) (*boxd.Daemon, error) {
	cfg := a.cfg
	r, err := runner.New(cfg)
	if err != nil {
		return nil, err
	}
	t3Token := ""
	if cfg.Runner.Kind == "t3" {
		t3Token = cfg.T3TokenPath()
	}
	v := buildVersion()
	dc := boxd.Config{
		Hub: c, BoxName: cfg.BoxName(), BoxRole: cfg.Box.Role, ApprovalPubKey: approvalPub,
		StateDir: stateDir(), WorktreesRoot: cfg.Expand(cfg.Runner.Worktrees), CheckoutsRoot: cfg.Expand(cfg.Runner.Checkouts),
		ExePath: exe, VersionLabel: v.String(), Revision: v.Revision, T3TokenPath: t3Token, ConfigDir: cfg.ConfigDir(),
		Runner: r, RoutinesEnabled: cfg.RoutinesOn(), AutoCloneBox: cfg.Box.AutoClone,
		MaxLeads: cfg.Runner.MaxLeads, SpecGlob: cfg.Spec.Glob,
		Grace: cfg.Liveness.Grace, PollEvery: cfg.Liveness.PollEvery, PruneAfter: cfg.Prune.After,
		UpdateEvery: cfg.Update.CheckEvery, Context: cfg.Context, Logger: log, ClaudeBin: claudeCommand(cfg), AgyBin: agyCommand(cfg),
		Land: a.landFunc, RPC: boxd.RPCFunc(a.execRPC),
	}
	if cfg.Update.Repo != "" && exe != "" {
		if u, err := a.repoUpdater(c, exe); err == nil {
			dc.Updater, dc.AutoUpdate = u, true
		} else {
			log.Warn("serve: no self-update", "err", err)
		}
	}
	return boxd.New(dc)
}

// repoUpdater follows [update] repo's checkout on this box.
func (a *app) repoUpdater(c *hubclient.Client, exe string) (boxd.Updater, error) {
	ctx, cancel := cmdCtx()
	defer cancel()
	r, err := c.GetRepo(ctx, a.cfg.Update.Repo)
	if err != nil {
		return nil, fmt.Errorf("[update] repo %s: %w", a.cfg.Update.Repo, err)
	}
	clones := ""
	if cache, err := userCacheDir(); err == nil {
		clones = filepath.Join(cache, "bmesh", "update")
	}
	return boxd.RepoUpdater{RepoPath: repoDir(r), Checkouts: a.cfg.Expand(a.cfg.Runner.Checkouts), Clones: clones, Exe: exe,
		Own: buildVersion().Own(), Track: a.cfg.Update.Track, Code: codePaths(r, a.cfg.Spec.Glob)}, nil
}

func claudeCommand(cfg *config.Config) string {
	if c := strings.TrimSpace(os.Getenv("BMESH_CLAUDE_COMMAND")); c != "" {
		return c
	}
	return cfg.Runner.Claude
}

func agyCommand(cfg *config.Config) string {
	for _, env := range []string{"BMESH_AGY_COMMAND", "BMESH_ANTIGRAVITY_COMMAND"} {
		if c := strings.TrimSpace(os.Getenv(env)); c != "" {
			return c
		}
	}
	return cfg.Runner.Agy
}

// usageLoop adds this box's sessions' token use to the hub every minute.
func (a *app) usageLoop(ctx context.Context, c *hubclient.Client, log *slog.Logger) {
	claudeDir, _ := session.ClaudeDir(os.Getenv)
	codexDir, _ := session.CodexDir(os.Getenv)
	home, _ := os.UserHomeDir()
	var agyRoots []string
	if home != "" {
		agyRoots = []string{
			filepath.Join(home, ".t3", "userdata", "providers", "antigravity"),
			filepath.Join(home, ".gemini", "antigravity-cli"),
			filepath.Join(home, ".gemini", "antigravity"),
		}
	}
	if claudeDir == "" && len(agyRoots) == 0 && codexDir == "" {
		return
	}
	nodes := func(context.Context) ([]usage.Node, error) {
		ls, err := localNodes().List()
		var out []usage.Node
		for _, l := range ls {
			out = append(out, usage.Node{Path: l.Path, Role: l.Role, Repo: l.Repo, Worktree: l.Worktree, Session: l.Session, StartedAt: l.CreatedAt})
		}
		return out, err
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		repos := map[string]string{}
		if rs, err := c.ListRepos(ctx); err == nil {
			for _, r := range rs {
				repos[r.Name] = repoDir(r)
			}
		}
		if err := usage.Pass(ctx, usage.Env{Hub: c, Nodes: nodes, Host: a.cfg.BoxName(), Claude: claudeDir, Antigravity: agyRoots, Codex: codexDir, StateDir: stateDir(),
			Checkouts: a.cfg.Expand(a.cfg.Runner.Checkouts), Repos: repos}); err != nil && ctx.Err() == nil {
			log.Warn("usage: pass", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// hereLoop writes this-box.txt, the session hook's line, every minute.
func (a *app) hereLoop(ctx context.Context, c *hubclient.Client) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if line, err := a.hereLine(ctx, c); err == nil {
			hosts.WriteHere(stateDir(), line)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *app) hereLine(ctx context.Context, c *hubclient.Client) (string, error) {
	boxes, err := c.ListBoxes(ctx)
	if err != nil {
		return "", err
	}
	pending, err := c.ListApprovals(ctx, a.cfg.BoxName(), store.ApprovalPending)
	if err != nil {
		return "", err
	}
	return hosts.HereLine(a.cfg.BoxName(), boxes, pending, time.Now()), nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// nodeRoles are the roles a box RPC may start.
var rpcOps = []string{"build", "ideate", "fix"}

// execRPC runs a box command the hub sent this box (or the daemon's own
// fixer start) as this binary's own command, in-process, with the args
// the request carries as flags: no shell, no SSH.
func (a *app) execRPC(ctx context.Context, req boxd.RPCRequest) (string, error) {
	if !slices.Contains(rpcOps, req.Op) {
		return "", fmt.Errorf("box command %q: want one of %s", req.Op, strings.Join(rpcOps, ", "))
	}
	args, err := rpcArgs(req)
	if err != nil {
		return "", err
	}
	if a.configPath != "" {
		args = append([]string{"--config", a.configPath}, args...)
	}
	var out, errb bytes.Buffer
	code := runCtx(ctx, args, strings.NewReader(""), &out, &errb)
	text := strings.TrimSpace(out.String() + "\n" + errb.String())
	if code != exitOK {
		return text, fmt.Errorf("bmesh %s exited %d", req.Op, code)
	}
	return text, nil
}
