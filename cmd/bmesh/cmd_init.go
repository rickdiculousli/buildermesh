package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/config"
	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/hubclient"
	"github.com/rickdiculousli/buildermesh/internal/plugin"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

const initUsage = "usage: bmesh init [--hub URL --invite CODE] [--name N] [--role admin|worker|secure] [--runner t3|claude] [--service] [--force] [--no-repo]"

// cmdInit sets this box up: config.toml, its box key, and (unless
// --no-repo) the repo it runs in on the registry. With --hub it joins that
// hub with a one-time invite code; an admin or secure box joining gets an
// approval key, behind the Keychain on macOS, which the hub reads as the
// human's say-so. It writes the embedded plugin and wires every harness
// to it, and with --service the unit that runs bmesh serve.
func (a *app) cmdInit(args []string) error {
	fs := a.flags("init")
	hubURL := fs.String("hub", "", "join the hub at this URL (http://<hub-tailnet-ip>:3774)")
	invite := fs.String("invite", "", "the one-time invite code bmesh box invite printed on the admin box")
	role := fs.String("role", "", "this box's role: admin, worker or secure (default admin alone, worker joining)")
	runnerKind := fs.String("runner", "", "the session runner: t3 or claude (default t3 when this box runs T3)")
	service := fs.Bool("service", false, "write the unit that keeps bmesh serve running")
	force := fs.Bool("force", false, "rewrite config.toml and a differing service unit")
	noRepo := fs.Bool("no-repo", false, "register no repo")
	nameFlag := fs.String("name", "", "this box's name on the mesh (default the host name; the invite's when joining)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || (*hubURL == "") != (*invite == "") {
		return fail(exitUsage, initUsage)
	}
	if *role == "" {
		*role = auth.BoxAdmin
		if *hubURL != "" {
			*role = auth.BoxWorker
		}
	}
	if *role != auth.BoxAdmin && *role != auth.BoxWorker && *role != auth.BoxSecure {
		return fail(exitUsage, "--role %q: want admin, worker or secure", *role)
	}
	if *runnerKind == "" {
		*runnerKind = "claude"
		if _, err := exec.LookPath("t3"); err == nil {
			*runnerKind = "t3"
		}
	}
	if *runnerKind != "t3" && *runnerKind != "claude" {
		return fail(exitUsage, "--runner %q: want t3 or claude", *runnerKind)
	}
	cfgPath := a.configFile()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return err
	}
	name := cmpOr(*nameFlag, strings.ToLower(strings.SplitN(hostname(), ".", 2)[0]))
	if !auth.ValidBoxName(name) {
		return fail(exitUsage, "box name %q: pass --name", name)
	}
	_, statErr := os.Stat(cfgPath)
	fresh := errors.Is(statErr, os.ErrNotExist) // made by this run: a failed join takes it back
	if statErr == nil && !*force {
		fmt.Fprintf(a.stdout, "config: kept %s (--force rewrites it)\n", cfgPath)
	} else {
		body := fmt.Sprintf("# bmesh v2 config (bmesh init)\n[box]\nname = %q\nrole = %q\n\n[runner]\nkind = %q\n", name, *role, *runnerKind)
		if *hubURL != "" {
			body += fmt.Sprintf("\n[hub]\nurl = %q\n", strings.TrimSuffix(*hubURL, "/"))
		}
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "config: wrote %s\n", cfgPath)
	}
	if err := a.loadConfig(); err != nil {
		return err
	}
	cfg := a.cfg
	key, created, err := hosts.EnsureHostKey(a.boxKeyPath())
	if err != nil {
		return err
	}
	if created {
		fmt.Fprintf(a.stdout, "box key: made %s (%s)\n", a.boxKeyPath(), hosts.Fingerprint(key.Public().(ed25519.PublicKey)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// An admin or secure box always has an approval key: the hub reads a
	// box with none as one whose writes need no human say-so.
	approvalPub := a.approvalPub()
	if approvalPub == nil && cfg.Box.Role != auth.BoxWorker {
		if approvalPub, err = a.makeApprovalKey(); err != nil {
			return err
		}
	}
	if *hubURL != "" {
		jc := hubclient.New(*hubURL, nil)
		jc.HTTP = httpClient
		res, err := jc.JoinWithApprovalKey(ctx, strings.TrimSpace(*invite), cfg.BoxName(), key.Public().(ed25519.PublicKey), approvalPub)
		if err != nil {
			if fresh {
				os.Remove(cfgPath)
			}
			return fail(exitRefused, "join %s: %v", *hubURL, err)
		}
		os.WriteFile(filepath.Join(cfg.ConfigDir(), "hub.pub"), []byte(hosts.KeyHex(res.HubKey)+"\n"), 0o600)
		fmt.Fprintf(a.stdout, "joined %s as %s (%s)\n", *hubURL, res.Box, res.Role)
		if res.Role != cfg.Box.Role {
			// The invite's role is the box's: its daemon runs as the hub knows it.
			if err := setBoxRole(cfgPath, res.Role); err != nil {
				return fail(exitRefused, "joined as %s, but %s says role %q and could not be rewritten (%v): set [box] role = %q there", res.Role, cfgPath, cfg.Box.Role, err, res.Role)
			}
			a.cfg = nil
			if err := a.loadConfig(); err != nil {
				return err
			}
			if cfg = a.cfg; cfg.Box.Role != res.Role {
				return fail(exitRefused, "joined as %s, but %s still reads role %q: set [box] role = %q there", res.Role, cfgPath, cfg.Box.Role, res.Role)
			}
			fmt.Fprintf(a.stdout, "config: role %s, as the invite says\n", res.Role)
		}
	}
	if !*noRepo {
		if err := a.registerCwdRepo(ctx); err != nil {
			fmt.Fprintf(a.stderr, "bmesh: this repo is not registered: %v\n", err)
		}
	}
	lines, err := plugin.EnsureEmbedded(ctx, plugin.Dir(stateDir()), buildVersion().String())
	for _, l := range lines {
		fmt.Fprintf(a.stdout, "plugin: %s\n", l)
	}
	if err != nil {
		fmt.Fprintf(a.stderr, "bmesh: plugin: %v\n", err)
	}
	if *service {
		file, state, how, err := writeService(cfg.ConfigDir(), serveUnit, *force)
		if err != nil {
			return err
		}
		if file != "" {
			fmt.Fprintf(a.stdout, "service: %s %s\n", state, file)
		}
		for _, l := range how {
			fmt.Fprintf(a.stdout, "  %s\n", l)
		}
	}
	if err := os.WriteFile(config.SetupFlag(cfgPath), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return err
	}
	mode := "single box: bmesh serve runs the hub here on " + cfg.HubURL()
	if cfg.Member() {
		mode = "member of " + cfg.HubURL()
	}
	fmt.Fprintf(a.stdout, "box %s (%s), %s; runner %s\nnext: bmesh serve (or the service), then bmesh status\n", cfg.BoxName(), cfg.Box.Role, mode, cfg.Runner.Kind)
	return nil
}

// roleLineRE is [box] role's line as init writes it.
var roleLineRE = regexp.MustCompile(`(?m)^(\s*role\s*=\s*)"[^"\n]*"`)

// setBoxRole rewrites the config's [box] role line to role.
func setBoxRole(path, role string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	loc := roleLineRE.FindSubmatchIndex(b)
	if loc == nil {
		return errors.New("it has no role line")
	}
	out := append(append(append([]byte{}, b[:loc[3]]...), strconv.Quote(role)...), b[loc[1]:]...)
	return os.WriteFile(path, out, 0o600)
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

// makeApprovalKey makes this box's approval key in its key store and
// writes its public half to approval.pub.
func (a *app) makeApprovalKey() (ed25519.PublicKey, error) {
	ks, err := a.keyStore()
	if err != nil {
		return nil, err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := ks.Put(hosts.KeyApprove, priv); err != nil {
		return nil, fmt.Errorf("store the approval key (%s): %w", ks.Kind(), err)
	}
	if err := os.WriteFile(filepath.Join(a.cfg.ConfigDir(), "approval.pub"), []byte(hosts.KeyHex(pub)+"\n"), 0o600); err != nil {
		return nil, err
	}
	fmt.Fprintf(a.stdout, "approval key: made in the %s store (%s)\n", ks.Kind(), hosts.Fingerprint(pub))
	return pub, nil
}

// registerCwdRepo puts the checkout this runs in on the registry: into
// this box's hub store directly on a single box (serve need not run), else
// through the hub. A repo already there is left as it is.
func (a *app) registerCwdRepo(ctx context.Context) error {
	common, err := gitOut(ctx, ".", "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || filepath.Base(common) != ".git" {
		return errors.New("not in a git checkout (or --no-repo)")
	}
	root := filepath.Dir(common)
	if _, err := gitOut(ctx, root, "rev-parse", "--verify", "refs/heads/main"); err != nil {
		return fmt.Errorf("%s has no main branch", root)
	}
	name := filepath.Base(root)
	if !auth.ValidRepoName(name) {
		return fmt.Errorf("%q is no repo name", name)
	}
	path := root
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, root); err == nil && !strings.HasPrefix(rel, "..") {
			path = "~/" + filepath.ToSlash(rel)
		}
	}
	r := store.Repo{Name: name, Path: path, Mode: "ship", Host: a.cfg.BoxName()}
	if u, err := gitOut(ctx, root, "remote", "get-url", "origin"); err == nil {
		r.Remote = u
	}
	r = r.Defaults()
	if !a.cfg.Member() {
		st, err := store.Open(filepath.Join(stateDir(), "hub.db"))
		if err != nil {
			return err
		}
		defer st.Close()
		if _, err := st.GetRepo(ctx, name); err == nil {
			fmt.Fprintf(a.stdout, "repo: %s is registered\n", name)
			return nil
		}
		if err := st.UpsertRepo(ctx, r); err != nil {
			return err
		}
	} else {
		c, err := a.boxHub()
		if err != nil {
			return err
		}
		if _, err := c.GetRepo(ctx, name); err == nil {
			fmt.Fprintf(a.stdout, "repo: %s is registered\n", name)
			return nil
		}
		if pending, err := a.approved(ctx, "Register repo "+name, func(c *hubclient.Client) (string, error) { return c.PutRepo(ctx, r) }, c); err != nil || pending {
			return err
		}
	}
	fmt.Fprintf(a.stdout, "repo: registered %s (%s, host %s)\n", name, path, r.Host)
	return nil
}

// unit is a service init --service writes.
type unit struct {
	name, label, cmd, desc string
	killProcess            bool // KillMode=process: a restart leaves the claude turns serve started
}

var serveUnit = unit{name: "bmesh", label: "com.buildermesh.bmesh", cmd: "serve", desc: "buildermesh daemon (bmesh serve)", killProcess: true}

// What placeUnit did with a unit's file.
const (
	unitNone      = ""          // no file on this OS
	unitWrote     = "wrote"     // missing, or replaced under --force
	unitUnchanged = "unchanged" // already the same bytes
	unitKept      = "kept"      // differs: left as it is, the new body beside it as <file>.new
)

// writeService writes the unit that keeps u's command running: a systemd
// user unit on Linux, a launchd agent on macOS, each restarting always but
// on exitConfig, placed as placeUnit says; on Windows, with no file, the
// schtasks commands that set up a logon task for serve.
func writeService(configDir string, u unit, force bool) (string, string, []string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", nil, err
	}
	path := os.Getenv("PATH")
	if dir := filepath.Dir(exe); !strings.Contains(path, dir) {
		path = dir + string(os.PathListSeparator) + path
	}
	env := "PATH=" + path + "\nBMESH_CONFIG=" + filepath.Join(configDir, "config.toml")
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		if v := os.Getenv(k); v != "" {
			env += "\n" + k + "=" + v
		}
	}
	file, err := serviceFile(u)
	if err != nil {
		return "", "", nil, err
	}
	switch runtime.GOOS {
	case "linux":
		kill := ""
		if u.killProcess {
			kill = "KillMode=process\n"
		}
		body := "[Unit]\nDescription=" + u.desc + "\nAfter=network-online.target\n\n[Service]\n" +
			"ExecStart=" + systemdQuote(exe) + " " + u.cmd + "\nRestart=always\nRestartSec=5\n" +
			"RestartPreventExitStatus=" + strconv.Itoa(exitConfig) + "\n" + kill +
			"Environment=" + systemdQuote(strings.ReplaceAll(env, "\n", "\x00")) + "\n\n" +
			"[Install]\nWantedBy=default.target\n"
		state, err := placeUnit(file, body, force)
		if err != nil {
			return "", "", nil, err
		}
		return file, state, []string{"systemctl --user daemon-reload && systemctl --user enable --now " + u.name + "   # journalctl --user -u " + u.name + " -f for its log",
			"loginctl enable-linger $USER   # so it survives logout"}, nil
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", nil, err
		}
		log := filepath.Join(home, "Library", "Logs", u.name+".log")
		body := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + u.label + `</string>
	<key>ProgramArguments</key><array><string>` + xmlEscape(exe) + `</string><string>` + u.cmd + `</string></array>
	<key>EnvironmentVariables</key><dict>
` + plistEnv(env) + `	</dict>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ThrottleInterval</key><integer>300</integer>
	<key>StandardOutPath</key><string>` + xmlEscape(log) + `</string>
	<key>StandardErrorPath</key><string>` + xmlEscape(log) + `</string>
</dict>
</plist>
`
		state, err := placeUnit(file, body, force)
		if err != nil {
			return "", "", nil, err
		}
		return file, state, []string{"launchctl bootstrap gui/$(id -u) " + file + "   # log in ~/Library/Logs/" + u.name + ".log"}, nil
	case "windows":
		cfgPath, err := filepath.Abs(filepath.Join(configDir, "config.toml"))
		if err != nil {
			return "", "", nil, err
		}
		lines, err := schtasksLines(exe, cfgPath, filepath.Join(stateDir(), "serve.log"))
		return "", unitNone, lines, err
	}
	return "", unitNone, []string{"bmesh " + u.cmd + "   # no service file for " + runtime.GOOS + "; keep this running"}, nil
}

// placeUnit writes body to file when none is there, or under force; a file
// that differs is kept and body written beside it as file.new.
func placeUnit(file, body string, force bool) (string, error) {
	have, err := os.ReadFile(file)
	switch {
	case err == nil && string(have) == body:
		return unitUnchanged, nil
	case err == nil && !force:
		return unitKept, os.WriteFile(file+".new", []byte(body), 0o644)
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}
	return unitWrote, os.WriteFile(file, []byte(body), 0o644)
}

// schtasksMax is the longest command schtasks /TR takes.
const schtasksMax = 261

// schtasksLines are the commands that keep bmesh serve running on Windows,
// to run in cmd: a task at logon running `serve --restart --detach` (the
// config path as --config, since a task sets no environment), the task
// started now, and a rem line naming the log. A path holding a character
// cmd reads outside quotes is refused, as is a command longer than /TR
// takes.
func schtasksLines(exe, cfgPath, logPath string) ([]string, error) {
	for _, p := range []string{exe, cfgPath} {
		if strings.ContainsAny(p, "\"%&^|<>\r\n") {
			return nil, fmt.Errorf("init --service: %q cannot be passed through cmd (it holds one of \" %% & ^ | < >); move it and run init --service again", p)
		}
	}
	tr := `"` + exe + `" serve --restart --detach --config "` + cfgPath + `"`
	if len(tr) > schtasksMax {
		return nil, fmt.Errorf("init --service: the task's command is %d characters, more than the %d schtasks takes: %s", len(tr), schtasksMax, tr)
	}
	return []string{
		`schtasks /Create /TN buildermesh /SC ONLOGON /RL LIMITED /F /TR "` + strings.ReplaceAll(tr, `"`, `\"`) + `"`,
		"schtasks /Run /TN buildermesh",
		"rem in cmd: bmesh serve then starts at every logon with no window; its log is " + logPath,
	}, nil
}

// serviceFile is where init --service writes u's unit on this OS.
func serviceFile(u unit) (string, error) {
	switch runtime.GOOS {
	case "linux":
		ucd, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(ucd, "systemd", "user", u.name+".service"), nil
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "LaunchAgents", u.label+".plist"), nil
	}
	return "", nil
}

// plistEnv renders KEY=value lines as launchd environment entries.
func plistEnv(env string) string {
	var b strings.Builder
	for _, kv := range strings.Split(env, "\n") {
		k, v, _ := strings.Cut(kv, "=")
		fmt.Fprintf(&b, "\t\t<key>%s</key><string>%s</string>\n", xmlEscape(k), xmlEscape(v))
	}
	return b.String()
}

// systemdQuote is s as one quoted systemd word (a path with spaces, a %
// read as a specifier); NULs in s split it into several quoted words, one
// per Environment assignment.
func systemdQuote(s string) string {
	var words []string
	for _, w := range strings.Split(s, "\x00") {
		words = append(words, strings.ReplaceAll(strconv.Quote(w), "%", "%%"))
	}
	return strings.Join(words, " ")
}

// xmlEscape is s as plist character data.
func xmlEscape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}
