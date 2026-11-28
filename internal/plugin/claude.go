package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const cmdTimeout = 2 * time.Minute

// ErrNoClaude is Install's and Status's error on a box without Claude Code.
var ErrNoClaude = errors.New("claude is not on PATH")

// ClaudeCommand is the claude command, split on spaces: $BMESH_CLAUDE_COMMAND,
// else claude when it is on PATH, else nil.
func ClaudeCommand() []string {
	if c := strings.Fields(os.Getenv("BMESH_CLAUDE_COMMAND")); len(c) > 0 {
		return c
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return []string{p}
	}
	return nil
}

// Run runs base plus args with a timeout and returns stdout; a failure
// names the command and its trimmed stderr.
func Run(ctx context.Context, base []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, base[0], append(append([]string{}, base[1:]...), args...)...)
	cmd.WaitDelay = 5 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		name := strings.Join(append(append([]string{}, base...), args...), " ")
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s: %s", name, msg)
	}
	return out.Bytes(), nil
}

// Marketplace is one of `claude plugin marketplace list --json`: Path for a
// directory source, Repo for a GitHub one, URL for a git one.
type Marketplace struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Path   string `json:"path"`
	Repo   string `json:"repo"`
	URL    string `json:"url"`
}

// From is what the marketplace reads, as `claude plugin marketplace add`
// takes it.
func (m Marketplace) From() string {
	switch {
	case m.Path != "":
		return m.Path
	case m.Repo != "":
		return m.Repo
	}
	return m.URL
}

// Reads reports whether m is a directory marketplace reading dir or a
// dir inside it.
func (m Marketplace) Reads(dir string) bool { return m.Path != "" && Within(m.Path, dir) }

// Is reports whether m is a directory marketplace at dir itself.
func (m Marketplace) Is(dir string) bool { return m.Path != "" && SamePath(m.Path, dir) }

// Installed is one of `claude plugin list --json`.
type Installed struct {
	ID             string `json:"id"`
	Version        string `json:"version"`
	Scope          string `json:"scope"`
	Enabled        bool   `json:"enabled"`
	ReadFromFolder string `json:"readFromFolder"`
	FolderVersion  string `json:"folderVersion"`
}

// Marketplaces lists Claude Code's marketplaces through base.
func Marketplaces(ctx context.Context, base []string) ([]Marketplace, error) {
	out, err := Run(ctx, base, "plugin", "marketplace", "list", "--json")
	if err != nil {
		return nil, err
	}
	var all []Marketplace
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, fmt.Errorf("claude plugin marketplace list --json: %v", err)
	}
	return all, nil
}

// Installs lists Claude Code's installed plugins through base.
func Installs(ctx context.Context, base []string) ([]Installed, error) {
	out, err := Run(ctx, base, "plugin", "list", "--json")
	if err != nil {
		return nil, err
	}
	var all []Installed
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, fmt.Errorf("claude plugin list --json: %v", err)
	}
	return all, nil
}

// State is whether Claude Code reads the plugin from dir.
type State struct {
	Marketplace *Marketplace // the buildermesh marketplace; nil = none
	Install     *Installed   // the user-scope buildermesh@buildermesh; nil = none
}

// Reads reports whether s loads the plugin from dir: the marketplace
// reads dir and the install is enabled.
func (s State) Reads(dir string) bool {
	return s.Marketplace != nil && s.Marketplace.Is(dir) && s.Install != nil && s.Install.Enabled
}

// Status reads what Claude Code has of the plugin.
func Status(ctx context.Context) (State, error) {
	base := ClaudeCommand()
	if base == nil {
		return State{}, ErrNoClaude
	}
	return status(ctx, base)
}

func status(ctx context.Context, base []string) (State, error) {
	var s State
	mks, err := Marketplaces(ctx, base)
	if err != nil {
		return s, err
	}
	for i := range mks {
		if mks[i].Name == Name {
			s.Marketplace = &mks[i]
		}
	}
	ins, err := Installs(ctx, base)
	if err != nil {
		return s, err
	}
	for i := range ins {
		if ins[i].ID == ID && ins[i].Scope == "user" {
			s.Install = &ins[i]
		}
	}
	return s, nil
}

// Install points Claude Code at dir, which holds the written plugin: it
// removes a buildermesh marketplace that reads anything else, adds dir as
// the buildermesh marketplace, installs buildermesh@buildermesh at user
// scope (or enables it) and checks the install reads dir. It returns one
// line per change, none when Claude Code already read dir. A failure after
// the old marketplace was removed says how to put it back.
func Install(ctx context.Context, dir string) ([]string, error) {
	base := ClaudeCommand()
	if base == nil {
		return nil, ErrNoClaude
	}
	s, err := status(ctx, base)
	if err != nil {
		return nil, err
	}
	var lines []string
	var old *Marketplace
	if m := s.Marketplace; m != nil && !m.Is(dir) {
		if _, err := Run(ctx, base, "plugin", "marketplace", "remove", Name); err != nil {
			return lines, err
		}
		old = m
		lines = append(lines, fmt.Sprintf("removed marketplace %s (%s)", Name, m.From()))
		s = State{}
	}
	back := func(err error) error {
		if old == nil {
			return err
		}
		return fmt.Errorf("%v; to put the old marketplace back: claude plugin marketplace add %s && claude plugin install %s --scope user",
			err, old.From(), ID)
	}
	if s.Marketplace == nil {
		if _, err := Run(ctx, base, "plugin", "marketplace", "add", dir); err != nil {
			return lines, back(err)
		}
		lines = append(lines, fmt.Sprintf("added marketplace %s (%s)", Name, dir))
	}
	switch {
	case s.Install == nil:
		if _, err := Run(ctx, base, "plugin", "install", ID, "--scope", "user"); err != nil {
			return lines, back(err)
		}
		lines = append(lines, "installed "+ID+" (user scope)")
	case !s.Install.Enabled:
		if _, err := Run(ctx, base, "plugin", "enable", ID, "--scope", "user"); err != nil {
			return lines, back(err)
		}
		lines = append(lines, "enabled "+ID+" (user scope)")
	}
	if s, err = status(ctx, base); err != nil {
		return lines, back(err)
	}
	if !s.Reads(dir) {
		return lines, back(fmt.Errorf("claude plugin list shows no enabled %s from %s", ID, dir))
	}
	l, err := refreshClaude(ctx, base, s, dir)
	return append(lines, l...), err
}

// refreshClaude brings Claude Code's cached copy of the plugin up to dir's
// manifest version when the install s holds reads dir and lags it: Claude
// Code serves a plugin from a cache keyed by its version, so a dir written
// anew is loaded only once the marketplace is updated and the install
// updated from it.
func refreshClaude(ctx context.Context, base []string, s State, dir string) ([]string, error) {
	want := ManifestVersion(dir)
	if !s.Reads(dir) || want == "" || s.Install.Version == "" || s.Install.Version == want {
		return nil, nil
	}
	if _, err := Run(ctx, base, "plugin", "marketplace", "update", Name); err != nil {
		return nil, err
	}
	if _, err := Run(ctx, base, "plugin", "update", ID, "--scope", "user"); err != nil {
		return nil, err
	}
	return []string{fmt.Sprintf("updated %s %s -> %s", ID, s.Install.Version, want)}, nil
}

// RefreshInstalled brings each harness that already reads dir up to the
// plugin written there: Claude Code's cache (refreshClaude) and Codex's
// copy (InstallCodex re-adds a lagging install). It installs nothing new
// and is a clean no-op for a harness that is absent or reads elsewhere;
// Antigravity reads dir live and needs no step. One line per refresh.
func RefreshInstalled(ctx context.Context, dir string) ([]string, error) {
	var lines []string
	var errs []error
	if base := ClaudeCommand(); base != nil {
		s, err := status(ctx, base)
		if err == nil {
			var l []string
			l, err = refreshClaude(ctx, base, s, dir)
			lines = append(lines, l...)
		}
		errs = append(errs, err)
	}
	if base := CodexCommand(); base != nil {
		cur, err := codexFind(ctx, base, ID)
		if err == nil && cur != nil && cur.Reads(dir) {
			var l []string
			l, err = InstallCodex(ctx, dir)
			lines = append(lines, l...)
		}
		errs = append(errs, err)
	}
	return lines, errors.Join(errs...)
}

// Resolve returns p cleaned with its symlinks resolved. When p doesn't
// exist (yet), its nearest existing ancestor is resolved and the rest
// rejoined, so a path under a symlinked dir (macOS's /var is /private/var)
// compares equal to the same path spelled through the link.
func Resolve(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	rest := ""
	for d := p; ; {
		parent := filepath.Dir(d)
		if parent == d {
			return p
		}
		rest = filepath.Join(filepath.Base(d), rest)
		if r, err := filepath.EvalSymlinks(parent); err == nil {
			return filepath.Join(r, rest)
		}
		d = parent
	}
}

// foldCase is whether paths compare case-insensitively: macOS's APFS and
// Windows' NTFS are by default, so /Users/x/Repo and /users/x/repo are one
// dir there and a check that tells them apart fails open.
// shortcut: assumes the default case-insensitive volume on darwin and
// windows; a case-sensitive one reads two dirs differing in case as one.
var foldCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// fold is p as SamePath and Within compare it.
func fold(p string) string {
	if foldCase {
		return strings.ToLower(p)
	}
	return p
}

// SamePath reports whether a and b name one dir, symlinks resolved: the
// same file when both exist, else the same path (case folded on darwin
// and windows).
func SamePath(a, b string) bool {
	a, b = Resolve(a), Resolve(b)
	if fa, err := os.Stat(a); err == nil {
		if fb, err := os.Stat(b); err == nil {
			return os.SameFile(fa, fb)
		}
	}
	return fold(a) == fold(b)
}

// Within reports whether p is dir or inside it (case folded on darwin and
// windows).
func Within(p, dir string) bool {
	if SamePath(p, dir) {
		return true
	}
	p, dir = fold(Resolve(p)), fold(Resolve(dir))
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
