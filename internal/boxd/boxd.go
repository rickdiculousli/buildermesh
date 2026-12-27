// Package boxd is the v2 box daemon behind `bmesh serve`: one live cache of
// the hub's registry, nodes, boxes and approvals, fed by one SSE stream, and
// six controllers that each bring one part of this box to what that state
// asks: presence, the leveler, plugins and self-update, the scaffolder,
// sessions (poll, wake, land, box RPC, prune) and the routine worker.
//
// It never trusts a path or thread id from the hub: every dangerous local
// action loads them from the sessions this box started itself
// (<state dir>/local-nodes, LocalNodes).
package boxd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/level"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/runner"
	"github.com/rickdiculousli/buildermesh/internal/session"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/sysmetrics"
)

// ErrRestart is Run's error when the daemon stopped to run a newer binary
// and Config.Reexec is nil: the caller (serve --restart) starts it.
var ErrRestart = errors.New("boxd: restart onto the new binary")

// Config is a daemon's settings. Hub, BoxName, BoxRole and StateDir are
// required; a zero duration takes its default, a nil hook its real
// implementation.
type Config struct {
	Hub     *hubclient.Client // signed as this box
	BoxName string
	BoxRole string // admin | worker | secure
	// ApprovalPubKey is this box's own approval key, pinned here: a secure
	// box moves a plugin-bearing checkout only on a level approval this key
	// signed, whatever the hub says (nil: never).
	ApprovalPubKey ed25519.PublicKey

	StateDir      string
	WorktreesRoot string // session worktrees; auto-prune removes only inside it
	CheckoutsRoot string // routine jobs' fresh worktrees; default <StateDir>/checkouts
	Home          string // what ~ and relative repo paths resolve against; default the user's home

	ExePath      string
	VersionLabel string // stamped into the embedded plugin and the heartbeat
	Revision     string // the commit this binary was built from ("" unknown)
	OS           string // default runtime.GOOS
	T3TokenPath  string // the T3 token whose expiry the heartbeat reports ("" none)
	ConfigDir    string // where the box's notes.md the heartbeat carries lives ("" none)

	Runner  runner.Runner       // nil: sessions are not polled
	Sampler *sysmetrics.Sampler // default one for StateDir's filesystem

	RoutinesEnabled bool
	AutoCloneBox    bool // clone every absent ship repo with a remote
	AutoUpdate      bool
	MaxLeads        int    // max live leads across all repos on this box (0 = unlimited)
	SpecGlob        string // spec ledger glob; default docs/proposals/[0-9][0-9][0-9]-*.md

	HeartbeatEvery  time.Duration        // presence; default 30 s
	ReconcileEvery  time.Duration        // the leveler's and scaffolder's gentle tick; default 15 min
	PollEvery       time.Duration        // sessions and the lander; default 15 s
	Grace           time.Duration        // a working node with no turn this long is silent; default 10 min
	PruneEvery      time.Duration        // default 1 h
	PruneAfter      time.Duration        // a done node's worktree is kept this long; default 7 days
	UpdateEvery     time.Duration        // default 10 min
	JobEvery        time.Duration        // the queues' fallback claim tick; default 1 min
	JobHeartbeat    time.Duration        // default 30 s
	LeaseTTL        time.Duration        // land.* and ready.* leases, renewed while held; default 5 min
	VerifyTimeout   time.Duration        // the scaffolder's verify run; default 20 min
	Context         config.ContextConfig // [context] thresholds for between-turn daemon nudges (NudgeFrom 0 = off)
	ContextEvery    time.Duration        // how often to check each idle working session's transcript; default 15 min
	WaiterExitGrace time.Duration        // grace after a waiter lock releases before fallback wake or settle; default 15 s

	Now    func() time.Time
	Logger *slog.Logger

	// Hooks, each defaulting to the real thing.
	Level           func(ctx context.Context, req level.Request) level.Outcome
	LoadsPlugins    func(ctx context.Context, dir string) bool
	SyncRepoPlugins func(ctx context.Context, o plugin.SyncOptions) ([]string, error)
	// EnsurePlugin writes the embedded bmesh plugin and wires every
	// detected harness to it (ensureEmbedded).
	EnsurePlugin func(ctx context.Context) ([]string, error)
	// RemoveWorktree removes a done node's worktree and branch, refusing
	// anything outside root or allowedRepos (removeWorktree).
	RemoveWorktree func(ctx context.Context, n LocalNode, all []LocalNode, root string, allowedRepos []string) ([]string, error)
	// InstalledRevision is what the binary at exe reports
	// (selfupdate.Installed), for swap-in detection.
	InstalledRevision func(ctx context.Context, exe string) string
	// MeasureSession reads a recorded session's transcript when its FileSig
	// changed from prev (default session.MeasureSession).
	MeasureSession func(harness, id string, prev session.FileSig) (session.Reading, session.FileSig, bool)

	Updater   Updater      // nil: only swap-in detection
	CheckArgs []string     // the gate a new binary passes before its swap; default serve --check
	Reexec    func() error // nil: Run returns ErrRestart
	Land      LandFunc     // nil: the lander is off
	RPC       RPCExecutor  // build, ideate and fix; nil refuses them
	ClaudeBin string       // Claude model routine kinds; default claude
	AgyBin    string       // Gemini model routine kinds; default agy
}

// Daemon is one box's daemon. Make one with New.
type Daemon struct {
	cfg   Config
	hub   *hubclient.Client
	cache *StateCache
	local LocalNodes
	log   *slog.Logger

	// busy is held shared by each unit of work and whole by a restart, so
	// a restart waits for the work in flight and no new work starts.
	busy sync.RWMutex
	wg   sync.WaitGroup

	presenceT, levelT, scaffoldT, sessionT, landT, rpcT, routineT, pruneT *trigger

	routineW workers
	spool    metricsSpool

	// exeStamp is the binary as New found it, so a swap before the update
	// loop first looks is still a swap.
	exeStamp fileStamp

	mu         sync.Mutex
	woken      map[string]int64              // node -> newest inbox id it was woken for
	waiters    map[string]waiterTrack        // node -> local `bmesh node wait` tracking
	landCancel map[string]context.CancelFunc // node -> cancel for an in-flight landing
	ctxAt      map[string]time.Time          // node -> last context transcript check
	ctxSig     map[string]session.FileSig    // node -> transcript signature last checked
	families   map[string]bool               // feedback families to check for a fixer
	fixing     map[string]bool               // families a fixer was started for
	synced     map[string]string             // repo -> the HEAD its plugins were synced at
	fileMu     sync.Mutex                    // the daemon's own state files
	sendMu     sync.Mutex                    // serializes tell and pollNode session sends
	restartC   chan struct{}
	restartOn  sync.Once
	draining   atomic.Bool
	restarted  atomic.Bool
}

// New checks cfg and fills its defaults.
func New(cfg Config) (*Daemon, error) {
	switch {
	case cfg.Hub == nil:
		return nil, errors.New("boxd: no hub client")
	case !auth.ValidBoxName(cfg.BoxName):
		return nil, fmt.Errorf("boxd: box name %q", cfg.BoxName)
	case cfg.BoxRole != auth.BoxAdmin && cfg.BoxRole != auth.BoxWorker && cfg.BoxRole != auth.BoxSecure:
		return nil, fmt.Errorf("boxd: box role %q, want admin, worker or secure", cfg.BoxRole)
	case cfg.StateDir == "":
		return nil, errors.New("boxd: no state dir")
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&cfg.HeartbeatEvery, 30*time.Second)
	def(&cfg.ReconcileEvery, 15*time.Minute)
	def(&cfg.PollEvery, 15*time.Second)
	def(&cfg.Grace, 10*time.Minute)
	def(&cfg.PruneEvery, time.Hour)
	def(&cfg.PruneAfter, 7*24*time.Hour)
	def(&cfg.UpdateEvery, 10*time.Minute)
	def(&cfg.JobEvery, time.Minute)
	def(&cfg.JobHeartbeat, 30*time.Second)
	def(&cfg.LeaseTTL, 5*time.Minute)
	def(&cfg.VerifyTimeout, 20*time.Minute)
	def(&cfg.ContextEvery, 15*time.Minute)
	def(&cfg.WaiterExitGrace, 15*time.Second)
	if cfg.CheckoutsRoot == "" {
		cfg.CheckoutsRoot = filepath.Join(cfg.StateDir, "checkouts")
	}
	if cfg.SpecGlob == "" {
		cfg.SpecGlob = "docs/proposals/[0-9][0-9][0-9]-*.md"
	}
	if cfg.Home == "" {
		cfg.Home, _ = os.UserHomeDir()
	}
	if cfg.OS == "" {
		cfg.OS = runtime.GOOS
	}
	if cfg.Sampler == nil {
		cfg.Sampler = sysmetrics.NewSampler(cfg.StateDir)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Level == nil {
		cfg.Level = level.Level
	}
	if cfg.LoadsPlugins == nil {
		cfg.LoadsPlugins = level.LoadsPlugins
	}
	if cfg.SyncRepoPlugins == nil {
		cfg.SyncRepoPlugins = plugin.SyncRepoPlugins
	}
	if cfg.InstalledRevision == nil {
		cfg.InstalledRevision = installedRevision
	}
	if cfg.MeasureSession == nil {
		cfg.MeasureSession = func(harness, id string, prev session.FileSig) (session.Reading, session.FileSig, bool) {
			return session.MeasureSession(os.Getenv, harness, id, prev)
		}
	}
	if cfg.CheckArgs == nil {
		cfg.CheckArgs = []string{"serve", "--check"}
	}
	if cfg.ClaudeBin == "" {
		cfg.ClaudeBin = "claude"
	}
	if cfg.AgyBin == "" {
		cfg.AgyBin = "agy"
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	d := &Daemon{
		cfg: cfg, hub: cfg.Hub, cache: newStateCache(), local: LocalNodes{Dir: filepath.Join(cfg.StateDir, "local-nodes")},
		log:        cfg.Logger.With("box", cfg.BoxName),
		spool:      metricsSpool{path: filepath.Join(cfg.StateDir, "metrics-spool.jsonl")},
		woken:      map[string]int64{},
		waiters:    map[string]waiterTrack{},
		landCancel: map[string]context.CancelFunc{},
		ctxAt:      map[string]time.Time{},
		ctxSig:     map[string]session.FileSig{},
		families:   map[string]bool{}, fixing: map[string]bool{}, synced: map[string]string{},
		restartC: make(chan struct{}),
		exeStamp: stampOf(cfg.ExePath),
	}
	if cfg.EnsurePlugin == nil {
		d.cfg.EnsurePlugin = d.ensureEmbedded
	}
	if cfg.RemoveWorktree == nil {
		d.cfg.RemoveWorktree = d.removeWorktree
	}
	for _, t := range []**trigger{&d.presenceT, &d.levelT, &d.scaffoldT, &d.sessionT, &d.landT, &d.rpcT, &d.routineT, &d.pruneT} {
		*t = newTrigger()
	}
	return d, nil
}

// Cache is the daemon's live view of the hub.
func (d *Daemon) Cache() *StateCache { return d.cache }

// LocalNodes is the store of the sessions this box started.
func (d *Daemon) LocalNodes() LocalNodes { return d.local }

// Run runs every controller until parent ends (nil) or a restart onto a new
// binary stops them (ErrRestart, when Config.Reexec is nil).
func (d *Daemon) Run(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if err := d.cache.hydrate(ctx, d.hub, d.cfg.BoxName); err != nil {
		d.log.Warn("boxd: first hub read failed; controllers start empty until the stream connects", "err", err)
	}
	d.noteFamiliesFromCache()
	c := d.cfg
	loops := []func(context.Context){
		d.follow,
		d.pluginsAtStart,
		d.updateLoop,
		// Presence stays off busy so heartbeats keep flowing while a restart drains.
		func(ctx context.Context) { d.tickLoop(ctx, d.presenceT, c.HeartbeatEvery, d.presencePass) },
		func(ctx context.Context) { d.loop(ctx, d.levelT, c.ReconcileEvery, d.levelPass) },
		func(ctx context.Context) { d.loop(ctx, d.scaffoldT, c.ReconcileEvery, d.scaffoldPass) },
		func(ctx context.Context) { d.loop(ctx, d.sessionT, c.PollEvery, d.sessionPass) },
		func(ctx context.Context) { d.loop(ctx, d.landT, c.PollEvery, d.landPass) },
		func(ctx context.Context) { d.loop(ctx, d.rpcT, c.JobEvery, d.rpcPass) },
		func(ctx context.Context) { d.loop(ctx, d.pruneT, c.PruneEvery, d.prunePass) },
	}
	if c.RoutinesEnabled {
		loops = append(loops, func(ctx context.Context) { d.loop(ctx, d.routineT, c.JobEvery, d.routinePass) })
	}
	for _, f := range loops {
		d.wg.Add(1)
		go func() { defer d.wg.Done(); f(ctx) }()
	}
	select {
	case <-parent.Done():
	case <-d.restartC:
	}
	cancel()
	d.wg.Wait()
	if d.restarted.Load() && parent.Err() == nil {
		return ErrRestart
	}
	return nil
}

// stopping reports whether the daemon is shutting down or draining for a restart.
func (d *Daemon) stopping(ctx context.Context) bool {
	return ctx.Err() != nil || d.draining.Load()
}

// loop runs pass as one busy unit of work at start, when t fires and every `every`.
func (d *Daemon) loop(ctx context.Context, t *trigger, every time.Duration, pass func(ctx context.Context, all bool, names []string)) {
	d.tickLoop(ctx, t, every, func(ctx context.Context, all bool, names []string) {
		if !d.busy.TryRLock() { // draining for a restart
			return
		}
		defer d.busy.RUnlock()
		pass(ctx, all, names)
	})
}

// tickLoop runs pass at start, when t fires and every `every`, until ctx ends.
// A pass sees all = true for a full sweep, else the names t was fired with.
func (d *Daemon) tickLoop(ctx context.Context, t *trigger, every time.Duration, pass func(ctx context.Context, all bool, names []string)) {
	tk := time.NewTicker(every)
	defer tk.Stop()
	t.fire("")
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			t.fire("")
		case <-t.c:
		}
		all, names := t.take()
		if !all && len(names) == 0 {
			continue
		}
		pass(ctx, all, names)
	}
}

// trigger is a controller's wake: a full sweep, or a set of names.
type trigger struct {
	mu    sync.Mutex
	all   bool
	names map[string]bool
	c     chan struct{}
}

func newTrigger() *trigger { return &trigger{names: map[string]bool{}, c: make(chan struct{}, 1)} }

// fire asks for a pass over name, or over everything when name is "".
func (t *trigger) fire(name string) {
	t.mu.Lock()
	if name == "" {
		t.all = true
	} else {
		t.names[name] = true
	}
	t.mu.Unlock()
	select {
	case t.c <- struct{}{}:
	default:
	}
}

func (t *trigger) take() (bool, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	all, names := t.all, make([]string, 0, len(t.names))
	for n := range t.names {
		names = append(names, n)
	}
	t.all, t.names = false, map[string]bool{}
	return all, names
}

// workers runs one drain per key at a time, running it again when kicked
// mid-run, so a job queued as a drain ends is never left for the tick.
type workers struct {
	mu    sync.Mutex
	state map[string]int // 1 running, 2 running and kicked again
}

func (d *Daemon) kick(ctx context.Context, w *workers, key string, drain func(ctx context.Context)) {
	w.mu.Lock()
	if w.state == nil {
		w.state = map[string]int{}
	}
	if w.state[key] > 0 {
		w.state[key] = 2
		w.mu.Unlock()
		return
	}
	w.state[key] = 1
	w.mu.Unlock()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			if d.busy.TryRLock() {
				drain(ctx)
				d.busy.RUnlock()
			}
			w.mu.Lock()
			if w.state[key] == 2 && !d.stopping(ctx) {
				w.state[key] = 1
				w.mu.Unlock()
				continue
			}
			delete(w.state, key)
			w.mu.Unlock()
			return
		}
	}()
}

// restart drains the controllers and runs the new binary: Reexec, else Run
// returns ErrRestart. Shutdown (ctx cancelled while draining) stops cleanly
// without restarting; a Reexec that fails is logged, work resumes and it
// returns false.
func (d *Daemon) restart(ctx context.Context, why string) bool {
	d.draining.Store(true)
	if !d.busy.TryLock() {
		d.log.Info("boxd: draining for restart", "why", why)
		d.busy.Lock()
	}
	if ctx.Err() != nil {
		d.draining.Store(false)
		d.busy.Unlock()
		return false
	}
	d.log.Info("boxd: restarting", "why", why)
	if d.cfg.Reexec != nil {
		if err := d.cfg.Reexec(); err != nil {
			d.log.Warn("boxd: restart failed; keeping this binary", "err", err)
			d.draining.Store(false)
			d.busy.Unlock()
			return false
		}
	}
	d.restartOn.Do(func() { d.restarted.Store(true); close(d.restartC) })
	return true
}

// repoPath is r's checkout on this box: ~ and a relative path resolve
// against Home.
func (d *Daemon) repoPath(r store.Repo) string {
	return r.Dir(d.cfg.Home)
}

// repoPaths is every registry repo's checkout path here, for containment.
func (d *Daemon) repoPaths() []string {
	var out []string
	for _, r := range d.cache.Repos() {
		if p := d.repoPath(r); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// pick is the cached repos a pass covers: all, or those named.
func (d *Daemon) pick(all bool, names []string) []store.Repo {
	if all {
		return d.cache.Repos()
	}
	var out []store.Repo
	for _, n := range names {
		if r, ok := d.cache.Repo(n); ok {
			out = append(out, r)
		}
	}
	return out
}

func (d *Daemon) actor() string { return "box:" + d.cfg.BoxName }

const gitTimeout = 2 * time.Minute

// git runs git in dir and returns its trimmed output; a failure carries git's output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, cut(s, 300))
	}
	return s, nil
}

// isCheckout reports whether dir is the top of a git checkout.
func isCheckout(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return dir != "" && err == nil
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// tail is s's last n bytes, marked when cut.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// shortHash is a short hex digest of s, for a key that must change with it.
func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// jsonList is a JSON string array, nil for empty or malformed.
func jsonList(s string) []string {
	var out []string
	if json.Unmarshal([]byte(s), &out) != nil {
		return nil
	}
	return out
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v) // maps and structs of strings always marshal
	return string(b)
}

// readJSON reads the daemon's state file name into v; a missing file leaves v.
func (d *Daemon) readJSON(name string, v any) error {
	b, err := os.ReadFile(filepath.Join(d.cfg.StateDir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writeJSON writes v to the daemon's state file name whole.
func (d *Daemon) writeJSON(name string, v any) error {
	return writeFileAtomic(filepath.Join(d.cfg.StateDir, name), []byte(mustJSON(v)+"\n"))
}

// updateJSON reads name into a fresh *T, applies change and writes it back,
// one writer at a time.
func updateJSON[T any](d *Daemon, name string, change func(v *T)) error {
	d.fileMu.Lock()
	defer d.fileMu.Unlock()
	var v T
	if err := d.readJSON(name, &v); err != nil {
		d.log.Warn("boxd: state file unreadable; starting it afresh", "file", name, "err", err)
	}
	change(&v)
	return d.writeJSON(name, v)
}

// writeFileAtomic writes b to p through a temporary file and a rename,
// owner-only, so a reader never sees half of it.
func writeFileAtomic(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}
