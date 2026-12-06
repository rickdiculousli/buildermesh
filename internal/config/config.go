// Package config reads bmesh's config.toml: schema, discovery and defaults.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// BoxConfig is this box: its name on the mesh (default the short host
// name), its role (admin, worker or secure), whether its daemon clones
// every absent ship repo, and where its approval key lives (keychain or
// file; "" = keychain on macOS, file elsewhere).
type BoxConfig struct {
	Name      string
	Role      string
	AutoClone bool   `toml:"auto_clone"`
	KeyStore  string `toml:"key_store"`
}

// BoxRoles are [box] role's values.
var BoxRoles = []string{"admin", "worker", "secure"}

// HubConfig is the hub: Listen is where serve runs it on this box (a
// single box, or `serve --hub`), URL the hub a member box dials (set by
// `init --hub`); TLSCert and TLSKey serve it over TLS off loopback and the
// tailnet; AllowedHosts are Host headers it accepts besides its own.
type HubConfig struct {
	Listen       string
	URL          string
	TLSCert      string   `toml:"tls_cert"`
	TLSKey       string   `toml:"tls_key"`
	AllowedHosts []string `toml:"allowed_hosts"`
}

// ServeConfig is the console's listener: loopback only.
type ServeConfig struct {
	ConsoleListen string `toml:"console_listen"`
}

type RunnerConfig struct {
	Kind      string
	T3Server  string `toml:"t3_server"`       // this box's T3 0.1.0
	T3Runtime string `toml:"t3_runtime_mode"` // auto | full-access
	Worktrees string
	Checkouts string // routine jobs' checkouts
	Claude    string // the claude command, split on spaces when run
	Agy       string // the agy command, split on spaces when run
	MaxLeads  int    `toml:"max_leads"` // leads at once on this box; 0 = no cap
}

// NotifyConfig is where a push goes: an ntfy URL with its topic, or a
// command.
type NotifyConfig struct {
	Ntfy    string
	Command string
}

// LivenessConfig is the daemon's session poll: a working node with no turn
// for Grace is silent; PollEvery is the poll.
type LivenessConfig struct {
	Grace     time.Duration
	PollEvery time.Duration
}

type SpecConfig struct{ Glob string }

type ModelsConfig struct {
	Lead           string // a lead's model when neither --model nor the spec's judge names one
	LeadEffort     string `toml:"lead_effort"` // a lead's effort
	Proposer       string // a proposal round's threads
	ProposerEffort string `toml:"proposer_effort"` // a proposal round's effort
}

// Efforts are the effort levels a thread can be started at.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// CheckEffort is nil for "" (the runner's default) and a level of Efforts.
func CheckEffort(e string) error {
	if e == "" || slices.Contains(Efforts, e) {
		return nil
	}
	return fmt.Errorf("effort %q: want one of %s", e, strings.Join(Efforts, ", "))
}

// RoutinesConfig: Enabled runs the routine worker on this box (off by
// default on a secure box); KeepResults is how long results are kept.
type RoutinesConfig struct {
	Enabled     *bool // nil: on unless the box is secure
	KeepResults time.Duration
}

// RoutinesOn is whether this box runs routine jobs.
func (c *Config) RoutinesOn() bool {
	if c.Routines.Enabled != nil {
		return *c.Routines.Enabled
	}
	return c.Box.Role != "secure"
}

// PruneConfig: a done node's worktree is kept After before auto-prune
// removes it.
type PruneConfig struct{ After time.Duration }

// ConsoleConfig holds the thread link templates of the console, {thread}
// being replaced by a lead's runner thread: ThreadURL for leads on this
// box, Hosts by box name for leads on other boxes.
type ConsoleConfig struct {
	ThreadURL string `toml:"thread_url"`
	Hosts     map[string]string
}

// ThreadLink is a thread link template with {thread} replaced by thread,
// path-escaped (a T3 V2 id's colon too: mcp:x is mcp%3Ax).
func ThreadLink(tmpl, thread string) string {
	return strings.ReplaceAll(tmpl, "{thread}", strings.ReplaceAll(url.PathEscape(thread), ":", "%3A"))
}

// UpdateConfig is the daemon's self-update: Repo names the registry row
// whose main it builds itself from ("" = off: every CheckEvery it writes
// the notice when behind the module's main; Upstream also installs it).
// Track is what they and `bmesh update` follow on main: the newest release
// tag (release, the default) or the code head (latest).
type UpdateConfig struct {
	Repo       string
	CheckEvery time.Duration
	Upstream   bool
	Track      string
}

// Tracks are [update] track's values.
var Tracks = []string{"release", "latest"}

// AddonsConfig is the optional parts compiled into bmesh that serve runs
// on this box: Enable names them (empty = none), one of AddonNames each,
// and each add-on's settings are its [addons.<name>] table.
type AddonsConfig struct {
	Enable []string
	T3Done T3DoneConfig `toml:"t3-done"`
}

// AddonNames are the add-ons [addons] enable may name.
var AddonNames = []string{"t3-done"}

// T3DoneConfig is [addons.t3-done]: Ntfy is the ntfy URL with its topic it
// posts to (required when enabled), Every how often it looks at T3's
// database, MinBusy how long a thread must have been busy for its done to
// post (0 = every done).
type T3DoneConfig struct {
	Ntfy    string
	Every   time.Duration
	MinBusy time.Duration
}

// ContextConfig is [context]: the context a session hears about at the end
// of a bmesh command. NudgeFrom is the first nudge (0 = off), then one
// every NudgeEvery (0 = none between); from CompactFrom the advice is to
// compact at a milestone, from CompactSoon at the next safe point (0 =
// never). In tokens.
type ContextConfig struct {
	NudgeFrom   int `toml:"nudge_from"`
	NudgeEvery  int `toml:"nudge_every"`
	CompactFrom int `toml:"compact_from"`
	CompactSoon int `toml:"compact_soon"`
}

// Config is the parsed config.toml. Path-valued fields are stored as
// written; callers pass them through Expand.
type Config struct {
	Box      BoxConfig
	Hub      HubConfig
	Serve    ServeConfig
	Runner   RunnerConfig
	Notify   NotifyConfig
	Liveness LivenessConfig
	Spec     SpecConfig
	Models   ModelsConfig
	Console  ConsoleConfig
	Routines RoutinesConfig
	Prune    PruneConfig
	Update   UpdateConfig
	Addons   AddonsConfig
	Context  ContextConfig

	dir     string   // directory of the config file; "" when none was read
	path    string   // the config file's path as given to Load
	ignored []string // the lines Ignored returns
}

// duration decodes strings like "20m" or "30d" from TOML.
type duration time.Duration

func (d *duration) UnmarshalText(b []byte) error {
	v, err := ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = duration(v)
	return nil
}

// ParseDuration is time.ParseDuration plus whole days, "30d".
func ParseDuration(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days < 0 {
			return 0, fmt.Errorf("time: invalid duration %q", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

// FormatDuration writes d the way config.toml takes it: "30d" for whole days
// past one, else time.Duration's form without zero minutes and seconds
// ("24h", "1h30m").
func FormatDuration(d time.Duration) string {
	day := 24 * time.Hour
	if d > day && d%day == 0 {
		return strconv.Itoa(int(d/day)) + "d"
	}
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// file mirrors the TOML layout; durations use the text-decoding type.
type file struct {
	Box      BoxConfig
	Hub      HubConfig
	Serve    ServeConfig
	Runner   RunnerConfig
	Notify   NotifyConfig
	Liveness struct {
		Grace     duration
		PollEvery duration `toml:"poll_every"`
	}
	Spec     SpecConfig
	Models   ModelsConfig
	Console  ConsoleConfig
	Routines struct {
		Enabled     *bool
		KeepResults duration `toml:"keep_results"`
	}
	Prune  struct{ After duration }
	Update struct {
		Repo       string
		CheckEvery duration `toml:"check_every"`
		Upstream   bool
		Track      string
	}
	Context ContextConfig
	Addons  struct {
		Enable []string
		T3Done struct {
			Ntfy    string
			Every   duration
			MinBusy duration `toml:"min_busy"`
		} `toml:"t3-done"`
	}
}

// DefaultListen is the hub's (and a single box's console's) address.
const DefaultListen = "127.0.0.1:3774"

func defaults() *Config {
	return &Config{
		Box:   BoxConfig{Role: "admin"},
		Hub:   HubConfig{Listen: DefaultListen},
		Serve: ServeConfig{ConsoleListen: DefaultListen},
		Runner: RunnerConfig{Kind: "t3", T3Server: "http://127.0.0.1:3773", T3Runtime: "full-access",
			Worktrees: "~/.bmesh/worktrees", Checkouts: "~/.bmesh/checkouts", Claude: "claude", Agy: "agy"},
		Liveness: LivenessConfig{Grace: 20 * time.Minute, PollEvery: 15 * time.Second},
		Spec:     SpecConfig{Glob: "docs/proposals/{id}-*.md"},
		Models: ModelsConfig{Lead: "gemini-4-neon", LeadEffort: "high", Proposer: "gemini-4-neon",
			ProposerEffort: "xhigh"},
		Console:  ConsoleConfig{Hosts: map[string]string{}},
		Routines: RoutinesConfig{KeepResults: 30 * 24 * time.Hour},
		Prune:    PruneConfig{After: 7 * 24 * time.Hour},
		Update:   UpdateConfig{CheckEvery: 6 * time.Hour, Track: "release"},
		Addons:   AddonsConfig{T3Done: T3DoneConfig{Every: 5 * time.Second, MinBusy: 5 * time.Minute}},
		Context:  ContextConfig{NudgeFrom: 250000, NudgeEvery: 50000, CompactFrom: 300000, CompactSoon: 400000},
	}
}

// file is c in the TOML layout, the defaults a file is decoded over.
func (c *Config) file() file {
	f := file{Box: c.Box, Hub: c.Hub, Serve: c.Serve, Runner: c.Runner, Notify: c.Notify, Spec: c.Spec, Models: c.Models,
		Console: c.Console, Context: c.Context}
	f.Liveness.Grace, f.Liveness.PollEvery = duration(c.Liveness.Grace), duration(c.Liveness.PollEvery)
	f.Routines.Enabled, f.Routines.KeepResults = c.Routines.Enabled, duration(c.Routines.KeepResults)
	f.Prune.After = duration(c.Prune.After)
	f.Update.Repo, f.Update.CheckEvery, f.Update.Upstream, f.Update.Track = c.Update.Repo, duration(c.Update.CheckEvery), c.Update.Upstream, c.Update.Track
	f.Addons.Enable = c.Addons.Enable
	f.Addons.T3Done.Ntfy, f.Addons.T3Done.Every, f.Addons.T3Done.MinBusy = c.Addons.T3Done.Ntfy, duration(c.Addons.T3Done.Every), duration(c.Addons.T3Done.MinBusy)
	return f
}

// Dir is the config directory: ~/.config/bmesh when it exists (where an
// earlier bmesh kept it on every OS), else the user's config dir
// (os.UserConfigDir: ~/.config on Linux, ~/Library/Application Support on
// macOS, %AppData% on Windows) plus bmesh. The home directory stands in
// when the OS names none.
func Dir() string {
	if home, err := os.UserHomeDir(); err == nil {
		if old := filepath.Join(home, ".config", "bmesh"); dirExists(old) {
			return old
		}
	}
	d, err := os.UserConfigDir()
	if err != nil {
		d, _ = os.UserHomeDir()
		d = filepath.Join(d, ".config")
	}
	return filepath.Join(d, "bmesh")
}

// CacheDir is where bmesh keeps what it writes for reading later (briefs,
// prompts, a claude session's files): os.UserCacheDir, or
// $BMESH_CACHE_DIR when it is an absolute path. Tests set it to keep out of
// the box's own cache, which on macOS os.UserCacheDir always is (it ignores
// XDG_CACHE_HOME there, and a box's CLI and daemon rely on agreeing).
func CacheDir() (string, error) {
	if d := os.Getenv("BMESH_CACHE_DIR"); filepath.IsAbs(d) {
		return d, nil
	}
	return os.UserCacheDir()
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// Path is $BMESH_CONFIG, else <Dir>/config.toml.
func Path() string {
	if p := os.Getenv("BMESH_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(Dir(), "config.toml")
}

// SetupFlag is the file bmesh init writes last, beside the config file: its
// presence means the box has been set up.
func SetupFlag(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), ".setup-complete")
}

// Load reads path over the defaults. A missing file yields the defaults;
// keys this binary doesn't read (an earlier bmesh's) load too, each named
// by a line in Ignored.
func Load(path string) (*Config, error) {
	c := defaults()
	c.path = path
	if abs, err := filepath.Abs(path); err == nil {
		c.dir = filepath.Dir(abs)
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return c, nil
	}
	f := c.file()
	md, err := toml.DecodeFile(path, &f)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	for _, k := range md.Undecoded() {
		c.ignored = append(c.ignored, fmt.Sprintf("bmesh: %s is ignored by this bmesh; delete it from %s", keyName(k), path))
	}
	c.Box, c.Hub, c.Serve, c.Runner, c.Notify, c.Spec, c.Models, c.Console, c.Context =
		f.Box, f.Hub, f.Serve, f.Runner, f.Notify, f.Spec, f.Models, f.Console, f.Context
	c.Liveness = LivenessConfig{Grace: time.Duration(f.Liveness.Grace), PollEvery: time.Duration(f.Liveness.PollEvery)}
	c.Routines = RoutinesConfig{Enabled: f.Routines.Enabled, KeepResults: time.Duration(f.Routines.KeepResults)}
	c.Prune = PruneConfig{After: time.Duration(f.Prune.After)}
	c.Update = UpdateConfig{Repo: f.Update.Repo, CheckEvery: time.Duration(f.Update.CheckEvery), Upstream: f.Update.Upstream, Track: f.Update.Track}
	c.Addons = AddonsConfig{Enable: f.Addons.Enable,
		T3Done: T3DoneConfig{Ntfy: f.Addons.T3Done.Ntfy, Every: time.Duration(f.Addons.T3Done.Every), MinBusy: time.Duration(f.Addons.T3Done.MinBusy)}}
	if c.Console.Hosts == nil {
		c.Console.Hosts = map[string]string{}
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

// keyName is a TOML key as config.toml writes it: [section] key.
func keyName(k toml.Key) string {
	if len(k) < 2 {
		return "[" + k.String() + "]"
	}
	return "[" + strings.Join(k[:len(k)-1], ".") + "] " + k[len(k)-1]
}

// check refuses a config bmesh can't run with.
func (c *Config) check() error {
	if r := c.Box.Role; !slices.Contains(BoxRoles, r) {
		return fmt.Errorf("[box] role %q: want admin, worker or secure", r)
	}
	if k := c.Box.KeyStore; k != "" && k != "keychain" && k != "file" {
		return fmt.Errorf("[box] key_store %q: want keychain or file", k)
	}
	if (c.Hub.TLSCert == "") != (c.Hub.TLSKey == "") {
		return errors.New("[hub] tls_cert and tls_key go together")
	}
	if u := c.Hub.URL; u != "" {
		p, err := url.Parse(u)
		if err != nil || p.Scheme != "http" && p.Scheme != "https" || p.Host == "" {
			return fmt.Errorf("[hub] url %q: want http://<host>:<port> or https://...", u)
		}
	}
	for key, n := range map[string]int{"nudge_from": c.Context.NudgeFrom, "nudge_every": c.Context.NudgeEvery,
		"compact_from": c.Context.CompactFrom, "compact_soon": c.Context.CompactSoon} {
		if n < 0 {
			return fmt.Errorf("[context] %s: want 0 or more tokens", key)
		}
	}
	if !slices.Contains(Tracks, c.Update.Track) {
		return fmt.Errorf("[update] track %q: want release or latest", c.Update.Track)
	}
	for key, e := range map[string]string{"lead_effort": c.Models.LeadEffort, "proposer_effort": c.Models.ProposerEffort} {
		if err := CheckEffort(e); err != nil {
			return fmt.Errorf("[models] %s: %w", key, err)
		}
	}
	if c.Runner.Kind != "t3" && c.Runner.Kind != "claude" {
		return fmt.Errorf("[runner] kind %q: want t3 or claude", c.Runner.Kind)
	}
	if c.Runner.T3Server == "" {
		return errors.New("[runner] t3_server is empty: want this box's T3 0.1.0 (the default is http://127.0.0.1:3773)")
	}
	if m := c.Runner.T3Runtime; m != "auto" && m != "full-access" {
		return fmt.Errorf("[runner] t3_runtime_mode %q: want auto or full-access (approval-required and auto-accept-edits stall an unattended lead)", m)
	}
	for key, d := range map[string]time.Duration{"[routines] keep_results": c.Routines.KeepResults, "[update] check_every": c.Update.CheckEvery,
		"[prune] after": c.Prune.After, "[liveness] grace": c.Liveness.Grace, "[liveness] poll_every": c.Liveness.PollEvery} {
		if d < 0 {
			return fmt.Errorf("%s: negative duration", key)
		}
	}
	return c.Addons.check()
}

// check refuses an add-on Enable names that bmesh doesn't have or names
// twice, and an enabled add-on's settings it can't run with.
func (a AddonsConfig) check() error {
	for i, n := range a.Enable {
		if !slices.Contains(AddonNames, n) {
			return fmt.Errorf("[addons] enable: unknown add-on %q (want one of %s)", n, strings.Join(AddonNames, ", "))
		}
		if slices.Contains(a.Enable[:i], n) {
			return fmt.Errorf("[addons] enable: %q is listed twice", n)
		}
	}
	if slices.Contains(a.Enable, "t3-done") {
		switch {
		case a.T3Done.Ntfy == "":
			return errors.New("[addons.t3-done] ntfy is empty: t3-done needs the ntfy URL with its topic it posts to")
		case a.T3Done.Every <= 0:
			return errors.New("[addons.t3-done] every: want a positive duration")
		case a.T3Done.MinBusy < 0:
			return errors.New("[addons.t3-done] min_busy: want a duration of 0 or more")
		}
	}
	return nil
}

// Ignored is one line per key the config file sets that bmesh doesn't
// read, saying to delete it.
func (c *Config) Ignored() []string { return c.ignored }

// Path is the config file's path as loaded.
func (c *Config) Path() string { return c.path }

// ConfigDir is the directory of the config file, else Dir: where host.key
// and the file store's keys live.
func (c *Config) ConfigDir() string {
	if c.dir != "" {
		return c.dir
	}
	return Dir()
}

// T3TokenPath is the T3 sign-in `bmesh t3 login` writes: t3-token.json
// beside the config file.
func (c *Config) T3TokenPath() string { return filepath.Join(c.ConfigDir(), "t3-token.json") }

// goos is runtime.GOOS; tests set it.
var goos = runtime.GOOS

// StateDir is where the daemon keeps what must survive a restart:
// $XDG_STATE_HOME/bmesh on any OS, else ~/Library/Application
// Support/bmesh/state on macOS and ~/.local/state/bmesh elsewhere. Never the
// cache dir, which macOS purges.
func StateDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "bmesh")
	}
	home, _ := os.UserHomeDir()
	if goos == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "bmesh", "state")
	}
	return filepath.Join(home, ".local", "state", "bmesh")
}

// BoxName is [box] name, else the short host name, lowercased.
func (c *Config) BoxName() string {
	n := c.Box.Name
	if n == "" {
		n, _ = os.Hostname()
		n, _, _ = strings.Cut(n, ".")
	}
	return strings.ToLower(n)
}

// KeyStoreKind is [box] key_store, else $BMESH_KEY_STORE (tests set it, so
// no test reaches the real Keychain), else keychain on macOS and file
// elsewhere.
func (c *Config) KeyStoreKind() string {
	if c.Box.KeyStore != "" {
		return c.Box.KeyStore
	}
	if k := os.Getenv("BMESH_KEY_STORE"); k == "keychain" || k == "file" {
		return k
	}
	if goos == "darwin" {
		return "keychain"
	}
	return "file"
}

// Member is whether this box is a member of another box's hub.
func (c *Config) Member() bool { return c.Hub.URL != "" }

// HubURL is the hub this box's CLI and daemon talk to: [hub] url, else the
// hub serve runs here on [hub] listen, with an unspecified host (0.0.0.0,
// ::, "") dialled as 127.0.0.1.
func (c *Config) HubURL() string {
	if c.Hub.URL != "" {
		return strings.TrimSuffix(c.Hub.URL, "/")
	}
	addr := c.Hub.Listen
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
	}
	scheme := "http"
	if c.Hub.TLSCert != "" {
		scheme = "https"
	}
	return scheme + "://" + addr
}

// Expand replaces a leading ~ with the home directory.
func (c *Config) Expand(p string) string { return ExpandHome(p) }

// ExpandHome replaces a leading ~ with the home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}
