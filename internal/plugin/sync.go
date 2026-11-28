package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
)

// SyncFile, under the state dir, records the revision each harness last
// installed or refreshed each synced plugin at.
const SyncFile = "plugin-sync.json"

// SyncOptions is a tools repo's checkout on this box and the plugins its
// registry row declares.
type SyncOptions struct {
	Repo      string   // the registry name; RepoDir's base when ""
	RepoDir   string   // the checkout
	CommitSHA string   // the checkout's HEAD
	StateDir  string   // where SyncFile lives
	Plugins   []string // "*" for every plugin the checkout has, else names
}

// syncState is SyncFile: harness, then plugin id, then the
// <repo>@<commit> it was last installed or refreshed at.
type syncState map[string]map[string]string

// repoPlugins is what a checkout offers each harness.
type repoPlugins struct {
	claudeMarket string            // .claude-plugin/marketplace.json's name
	claude       []string          // its plugins
	codexMarket  string            // .agents/plugins/marketplace.json's name
	codex        []string          // its plugins
	agy          map[string]string // Antigravity plugin name -> its dir
}

// SyncRepoPlugins makes every harness on this box (claude, codex, agy:
// whichever is present) load the plugins o declares from o.RepoDir: each
// missing one is installed and enabled, and each one whose recorded
// revision isn't o.Repo@o.CommitSHA is refreshed, so a change to its
// skills reaches sessions even when its version wasn't bumped. A harness
// whose marketplace of that name reads another dir is reported, not moved.
// The buildermesh plugin is never synced from a checkout: the binary
// carries it. It returns one line per change; a plugin that failed keeps
// its old record, so the next sync tries it again.
func SyncRepoPlugins(ctx context.Context, o SyncOptions) ([]string, error) {
	repo := o.Repo
	if repo == "" {
		repo = filepath.Base(o.RepoDir)
	}
	rev := repo + "@" + o.CommitSHA
	have := discover(o.RepoDir)
	all := map[string]bool{}
	for _, n := range slices.Concat(have.claude, have.codex) {
		all[n] = true
	}
	for n := range have.agy {
		all[n] = true
	}
	delete(all, Name)
	var errs []error
	want := map[string]bool{}
	for _, n := range o.Plugins {
		switch {
		case n == "*":
			for a := range all {
				want[a] = true
			}
		case all[n]:
			want[n] = true
		case n != Name:
			errs = append(errs, fmt.Errorf("plugin %s: not in %s", n, o.RepoDir))
		}
	}
	pick := func(names []string) []string {
		var out []string
		for _, n := range names {
			if want[n] {
				out = append(out, n)
			}
		}
		sort.Strings(out)
		return out
	}
	path := filepath.Join(o.StateDir, SyncFile)
	st := loadSync(path)
	rec := func(h string) map[string]string {
		if st[h] == nil {
			st[h] = map[string]string{}
		}
		return st[h]
	}
	var lines []string
	if base := ClaudeCommand(); base != nil && have.claudeMarket != "" {
		if names := pick(have.claude); len(names) > 0 {
			l, err := syncClaude(ctx, base, o.RepoDir, have.claudeMarket, names, rev, rec("claude"))
			lines, errs = append(lines, l...), append(errs, err)
		}
	}
	if base := CodexCommand(); base != nil && have.codexMarket != "" {
		if names := pick(have.codex); len(names) > 0 {
			l, err := syncCodex(ctx, base, o.RepoDir, have.codexMarket, names, rev, rec("codex"))
			lines, errs = append(lines, l...), append(errs, err)
		}
	}
	if AntigravityAvailable() {
		var names []string
		for n := range have.agy {
			names = append(names, n)
		}
		if names = pick(names); len(names) > 0 {
			l, err := syncAntigravity(ctx, have.agy, names, rev, rec("agy"))
			lines, errs = append(lines, l...), append(errs, err)
		}
	}
	if o.StateDir != "" {
		errs = append(errs, saveSync(path, st))
	}
	return lines, errors.Join(errs...)
}

// discover reads the plugins dir offers each harness.
func discover(dir string) repoPlugins {
	var p repoPlugins
	p.claudeMarket, p.claude = marketplaceFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"))
	p.codexMarket, p.codex = marketplaceFile(filepath.Join(dir, filepath.FromSlash(CodexMarketplaceFile)))
	p.agy = AntigravitySources(dir)
	return p
}

// marketplaceFile is a marketplace file's name and the names of its
// plugins; "" and none when it is absent or malformed.
func marketplaceFile(path string) (string, []string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	var mk struct {
		Name    string `json:"name"`
		Plugins []struct {
			Name string `json:"name"`
		} `json:"plugins"`
	}
	if json.Unmarshal(b, &mk) != nil || mk.Name == "" {
		return "", nil
	}
	var names []string
	for _, p := range mk.Plugins {
		if p.Name != "" {
			names = append(names, p.Name)
		}
	}
	return mk.Name, names
}

// AntigravitySources is each Antigravity plugin in dir by its manifest's
// name: <dir>/plugin.json and <dir>/plugins/*/plugin.json, a symlinked
// plugin dir followed.
func AntigravitySources(dir string) map[string]string {
	candidates := []string{dir}
	if entries, err := os.ReadDir(filepath.Join(dir, "plugins")); err == nil {
		for _, e := range entries {
			c := filepath.Join(dir, "plugins", e.Name())
			if st, err := os.Stat(c); err == nil && st.IsDir() {
				candidates = append(candidates, c)
			}
		}
	}
	found := map[string]string{}
	for _, c := range candidates {
		if n := pluginManifestName(c); n != "" {
			found[n] = c
		}
	}
	return found
}

func syncClaude(ctx context.Context, base []string, dir, market string, names []string, rev string, rec map[string]string) ([]string, error) {
	mks, err := Marketplaces(ctx, base)
	if err != nil {
		return nil, err
	}
	var lines []string
	added := false
	if i := slices.IndexFunc(mks, func(m Marketplace) bool { return m.Name == market }); i < 0 {
		if _, err := Run(ctx, base, "plugin", "marketplace", "add", dir); err != nil {
			return nil, err
		}
		added = true
		lines = append(lines, fmt.Sprintf("claude: added marketplace %s (%s)", market, dir))
	} else if !mks[i].Reads(dir) {
		return nil, fmt.Errorf("claude: marketplace %s reads %s, not %s", market, mks[i].From(), dir)
	}
	stale := slices.ContainsFunc(names, func(n string) bool { return rec[n+"@"+market] != rev })
	if stale && !added {
		if _, err := Run(ctx, base, "plugin", "marketplace", "update", market); err != nil {
			return lines, err
		}
	}
	ins, err := Installs(ctx, base)
	if err != nil {
		return lines, err
	}
	var errs []error
	for _, n := range names {
		id := n + "@" + market
		i := slices.IndexFunc(ins, func(e Installed) bool { return e.ID == id && e.Scope == "user" })
		var steps [][]string
		var what string
		switch {
		case i < 0:
			steps, what = [][]string{{"install", id, "--scope", "user"}}, "installed"
		case rec[id] != rev: // the version may be unchanged: only a reinstall refreshes the cache
			steps, what = [][]string{{"uninstall", id, "--scope", "user"}, {"install", id, "--scope", "user"}}, "reinstalled"
		case !ins[i].Enabled:
			steps, what = [][]string{{"enable", id, "--scope", "user"}}, "enabled"
		}
		if err := runSteps(ctx, base, steps); err != nil {
			errs = append(errs, err)
			continue
		}
		if what != "" {
			lines = append(lines, fmt.Sprintf("claude: %s %s at %s", what, id, rev))
		}
		rec[id] = rev
	}
	return lines, errors.Join(errs...)
}

func runSteps(ctx context.Context, base []string, steps [][]string) error {
	for _, s := range steps {
		if _, err := Run(ctx, base, append([]string{"plugin"}, s...)...); err != nil {
			return err
		}
	}
	return nil
}

func syncCodex(ctx context.Context, base []string, dir, market string, names []string, rev string, rec map[string]string) ([]string, error) {
	ins, err := CodexInstalls(ctx, base)
	if err != nil {
		return nil, err
	}
	var lines []string
	var errs []error
	var addErr error
	added := slices.ContainsFunc(ins, func(c CodexInstall) bool { return c.Reads(dir) })
	for _, n := range names {
		id := n + "@" + market
		i := slices.IndexFunc(ins, func(c CodexInstall) bool { return c.PluginID == id && c.Installed })
		what := ""
		switch {
		case i >= 0 && !ins[i].Reads(dir):
			errs = append(errs, fmt.Errorf("codex: %s is installed from %s, not %s", id, ins[i].MarketplaceSource.Source, dir))
			continue
		case i < 0:
			if !added {
				// A marketplace Codex has already, none of its plugins
				// installed, refuses the add: reported only with the add's.
				if _, addErr = Run(ctx, base, "plugin", "marketplace", "add", dir); addErr == nil {
					lines = append(lines, fmt.Sprintf("codex: added marketplace %s (%s)", market, dir))
				}
				added = true
			}
			what = "added"
		case rec[id] != rev: // adding it again refreshes Codex's copy
			what = "refreshed"
		}
		if what != "" {
			if err := codexAdd(ctx, base, id, addErr); err != nil {
				errs = append(errs, err)
				continue
			}
			lines = append(lines, fmt.Sprintf("codex: %s %s at %s", what, id, rev))
		}
		rec[id] = rev
	}
	return lines, errors.Join(errs...)
}

// syncAntigravity makes Antigravity load each of names: one it holds as an
// enabled snapshot copy is copied again (agy plugin install) when its
// record lags; any other gets a plugins.json entry that reads its dir in
// the checkout live, which needs no refresh after.
func syncAntigravity(ctx context.Context, srcs map[string]string, names []string, rev string, rec map[string]string) ([]string, error) {
	snaps, err := AntigravityEnabledSnapshots()
	if err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(AntigravityConfigDir(), "plugins.json")
	doc, entries, err := readAntigravityPluginsJSON(cfgPath)
	if err != nil {
		return nil, err
	}
	var lines []string
	var errs []error
	changed := false
	for _, n := range names {
		src := srcs[n]
		if snaps[n] {
			if rec[n] == rev {
				continue
			}
			base := AntigravityCommand()
			if base == nil {
				errs = append(errs, fmt.Errorf("agy: %s is a snapshot copy and agy is not on PATH to refresh it", n))
				continue
			}
			if _, err := Run(ctx, base, "plugin", "install", src); err != nil {
				errs = append(errs, err)
				continue
			}
			lines = append(lines, fmt.Sprintf("agy: refreshed %s at %s", n, rev))
			rec[n] = rev
			continue
		}
		if !slices.ContainsFunc(entries, func(e AntigravityEntry) bool { return e.MatchesDir(src) }) {
			entries = includeIn(entries, src)
			changed = true
			lines = append(lines, fmt.Sprintf("agy: added %s (%s) to %s", n, src, cfgPath))
		}
		rec[n] = rev
	}
	if changed {
		if err := writeAntigravityPluginsJSON(cfgPath, doc, entries); err != nil {
			return lines, err
		}
	}
	return lines, errors.Join(errs...)
}

// includeIn makes entries load the dir src: an entry for its parent takes
// its base name (into include_only when it has one, out of exclude), else
// a new entry names it alone.
func includeIn(entries []AntigravityEntry, src string) []AntigravityEntry {
	parent, base := filepath.Dir(src), filepath.Base(src)
	for i, e := range entries {
		if e.Path == "" || !SamePath(ExpandHome(e.Path), parent) {
			continue
		}
		if len(e.IncludeOnly) > 0 && !slices.Contains(e.IncludeOnly, base) {
			entries[i].IncludeOnly = append(e.IncludeOnly, base)
		}
		entries[i].Exclude = slices.DeleteFunc(slices.Clone(e.Exclude), func(x string) bool { return x == base })
		return entries
	}
	return append(entries, AntigravityEntry{Path: parent, IncludeOnly: []string{base}})
}

// loadSync reads SyncFile; a missing or malformed one is empty, which
// costs one refresh of everything, never a sync that can't go on.
func loadSync(path string) syncState {
	st := syncState{}
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &st) != nil {
		st = syncState{}
	}
	return st
}

// saveSync writes st to path whole: a new file renamed over the old.
func saveSync(path string, st syncState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+SyncFile+"-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(b, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}
