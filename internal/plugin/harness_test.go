package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeCodexScript is a Codex that keeps one marketplace and its added
// plugins in $FAKE_CODEX_STATE, logging each call's argv to
// $FAKE_PLUGIN_LOG; an add records $FAKE_CODEX_VERSION (default 1).
const fakeCodexScript = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_PLUGIN_LOG"
S=$FAKE_CODEX_STATE
case "$1 $2" in
"plugin list")
  if [ -f "$S/broken" ]; then echo "fake: marketplace root does not contain a supported manifest" >&2; exit 1; fi
  printf '{"installed":['; sep=''
  if [ -f "$S/ids" ]; then
    while read -r id src ver; do
      printf '%s{"pluginId":"%s","version":"%s","installed":true,"marketplaceSource":{"source":"%s"}}' "$sep" "$id" "$ver" "$src"; sep=','
    done < "$S/ids"
  fi
  printf ']}\n' ;;
"plugin marketplace")
  case "$3" in
  add) if [ -f "$S/market" ] && [ "$(cat "$S/market")" = "$4" ]; then echo "fake: marketplace exists" >&2; exit 1; fi
       printf '%s\n' "$4" > "$S/market" ;;
  remove) rm -f "$S/market" "$S/ids" "$S/broken" ;;
  esac ;;
"plugin add")
  src=$(cat "$S/market" 2>/dev/null)
  if [ -z "$src" ]; then echo "fake: no marketplace" >&2; exit 1; fi
  ver=${FAKE_CODEX_VERSION:-1}
  { grep -v "^$3 " "$S/ids" 2>/dev/null; printf '%s %s %s\n' "$3" "$src" "$ver"; } > "$S/ids.new"
  mv "$S/ids.new" "$S/ids"
  printf '{"version":"%s"}\n' "$ver" ;;
esac
exit 0
`

func fakeCodex(t *testing.T) (state, log string) {
	t.Helper()
	state = t.TempDir()
	log = filepath.Join(state, "log")
	script := filepath.Join(state, "codex.sh")
	if err := os.WriteFile(script, []byte(fakeCodexScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BMESH_CODEX_COMMAND", "/bin/sh "+script)
	t.Setenv("FAKE_CODEX_STATE", state)
	t.Setenv("FAKE_PLUGIN_LOG", log)
	t.Setenv("FAKE_CODEX_VERSION", "")
	return state, log
}

// logged is the fake's calls, list calls left out.
func logged(t *testing.T, log string) string {
	t.Helper()
	return strings.Join(calls(t, log), "|")
}

// InstallCodex adds the plugin dir as Codex's buildermesh marketplace and
// adds the plugin; a second run changes nothing, an install that lags the
// dir's version is added again, and one from another dir is moved here.
func TestInstallCodex(t *testing.T) {
	state, log := fakeCodex(t)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "plugin")
	if _, err := Ensure(dir, "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	want := ManifestVersion(dir)
	t.Setenv("FAKE_CODEX_VERSION", want)
	lines, err := InstallCodex(ctx, dir)
	if err != nil || strings.Join(lines, "|") != "added codex marketplace buildermesh ("+dir+")|added codex plugin buildermesh@buildermesh" {
		t.Fatalf("fresh: %q %v", lines, err)
	}
	if got := logged(t, log); got != "plugin marketplace add "+dir+"|plugin add buildermesh@buildermesh --json" {
		t.Fatalf("fresh calls %q", got)
	}
	os.Remove(log)
	if lines, err := InstallCodex(ctx, dir); err != nil || len(lines) != 0 || logged(t, log) != "" {
		t.Fatalf("second run: %q %v %q", lines, err, logged(t, log))
	}
	if c, err := StatusCodex(ctx); err != nil || c == nil || !c.Reads(dir) {
		t.Fatalf("status %+v %v", c, err)
	}

	// A lagging install is refreshed, by RefreshInstalled as by InstallCodex.
	if err := os.WriteFile(filepath.Join(state, "ids"), []byte(ID+" "+dir+" 0.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BMESH_CLAUDE_COMMAND", "")
	t.Setenv("PATH", "/usr/bin:/bin") // the fakes need cat; no claude or codex there
	os.Remove(log)
	lines, err = RefreshInstalled(ctx, dir)
	if err != nil || strings.Join(lines, "|") != "codex "+ID+" 0.9 -> "+want || logged(t, log) != "plugin add "+ID+" --json" {
		t.Fatalf("refresh: %q %v %q", lines, err, logged(t, log))
	}

	// One from another dir is moved here.
	if err := os.WriteFile(filepath.Join(state, "market"), []byte("/old/checkout\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "ids"), []byte(ID+" /old/checkout 0.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(log)
	if lines, err := InstallCodex(ctx, dir); err != nil || len(lines) != 3 || lines[0] != "removed codex marketplace buildermesh (/old/checkout)" {
		t.Fatalf("moved: %q %v", lines, err)
	}
	// A marketplace whose tree a rewrite deleted fails every list: it is
	// removed and added again.
	if err := os.WriteFile(filepath.Join(state, "broken"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(log)
	if lines, err := InstallCodex(ctx, dir); err != nil || len(lines) != 3 || lines[0] != "removed codex marketplace buildermesh, which failed codex plugin list" {
		t.Fatalf("broken: %q %v", lines, err)
	}
	if c, err := StatusCodex(ctx); err != nil || c == nil || !c.Reads(dir) {
		t.Fatalf("broken status %+v %v", c, err)
	}
	// RefreshInstalled leaves a harness reading elsewhere alone.
	if err := os.WriteFile(filepath.Join(state, "ids"), []byte(ID+" /old/checkout 0.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(log)
	if lines, err := RefreshInstalled(ctx, dir); err != nil || len(lines) != 0 || logged(t, log) != "" {
		t.Fatalf("elsewhere: %q %v %q", lines, err, logged(t, log))
	}
}

func TestNoCodex(t *testing.T) {
	t.Setenv("BMESH_CODEX_COMMAND", "")
	t.Setenv("BMESH_CLAUDE_COMMAND", "")
	t.Setenv("PATH", t.TempDir())
	if _, err := InstallCodex(context.Background(), t.TempDir()); err != ErrNoCodex {
		t.Fatalf("install: %v", err)
	}
	if _, err := StatusCodex(context.Background()); err != ErrNoCodex {
		t.Fatalf("status: %v", err)
	}
	if lines, err := RefreshInstalled(context.Background(), t.TempDir()); err != nil || len(lines) != 0 {
		t.Fatalf("refresh: %q %v", lines, err)
	}
}

// An install of the plugin dir whose version lags the dir's manifest gets
// Claude Code's marketplace and install updated, so its cache serves the
// new skills; a current one is left alone.
func TestInstallRefreshesClaudesCache(t *testing.T) {
	state, log := fakeClaude(t)
	dir := filepath.Join(t.TempDir(), "plugin")
	if _, err := Ensure(dir, "v2.0.0"); err != nil {
		t.Fatal(err)
	}
	want := ManifestVersion(dir)
	seed := func(version string) {
		mk := fmt.Sprintf(`[{"name":"buildermesh","source":"directory","path":%q}]`, dir)
		in := fmt.Sprintf(`[{"id":"buildermesh@buildermesh","scope":"user","enabled":true,"version":%q,"readFromFolder":%q}]`, version, dir)
		os.WriteFile(filepath.Join(state, "marketplaces.json"), []byte(mk), 0o644)
		os.WriteFile(filepath.Join(state, "plugins.json"), []byte(in), 0o644)
		os.Remove(log)
	}
	seed("0.8.0")
	lines, err := Install(context.Background(), dir)
	if err != nil || strings.Join(lines, "|") != "updated "+ID+" 0.8.0 -> "+want {
		t.Fatalf("lines %q %v", lines, err)
	}
	if got := logged(t, log); got != "plugin marketplace update buildermesh|plugin update "+ID+" --scope user" {
		t.Fatalf("calls %q", got)
	}
	t.Setenv("BMESH_CODEX_COMMAND", "")
	t.Setenv("PATH", "/usr/bin:/bin") // the fakes need cat; no claude or codex there
	seed("0.8.0")
	if lines, err := RefreshInstalled(context.Background(), dir); err != nil || len(lines) != 1 {
		t.Fatalf("refresh %q %v", lines, err)
	}
	seed(want)
	if lines, err := Install(context.Background(), dir); err != nil || len(lines) != 0 || logged(t, log) != "" {
		t.Fatalf("current: %q %v %q", lines, err, logged(t, log))
	}
}

// A path whose leaf doesn't exist yet resolves through its nearest
// existing ancestor, so a symlinked parent (macOS's /var) never makes two
// spellings of one path differ.
func TestResolveMissingLeaf(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks:", err)
	}
	r, _ := filepath.EvalSymlinks(real)
	if got := Resolve(filepath.Join(link, "a", "b")); got != filepath.Join(r, "a", "b") {
		t.Fatalf("resolved %q", got)
	}
	if !SamePath(filepath.Join(link, "x"), filepath.Join(real, "x")) {
		t.Fatal("same path, two spellings")
	}
	if !Within(filepath.Join(link, "a", "b"), real) || Within(filepath.Join(link, "..", "other"), real) {
		t.Fatal("within")
	}
}

// On darwin and windows a dir spelled in another case is the same dir, so a
// plugin-loading checkout can't slip past LoadsPlugins by its spelling.
func TestPathsFoldCase(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "Repo")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	upper, missing := filepath.Join(dir, "REPO"), filepath.Join(dir, "Missing", "x")
	cases := map[string]bool{
		"same existing dir":  SamePath(repo, upper),
		"inside, other case": Within(filepath.Join(upper, "sub"), repo),
		"same missing path":  SamePath(missing, strings.ToUpper(missing)),
		"inside missing dir": Within(filepath.Join(missing, "y"), strings.ToUpper(missing)),
	}
	for what, got := range cases {
		if got != foldCase {
			t.Errorf("%s: %v, want %v on %s", what, got, foldCase, runtime.GOOS)
		}
	}
	if Within(filepath.Join(upper, "..", "other"), repo) {
		t.Error("a sibling counted as inside")
	}
}

// tools is a checkout offering quota and hello to Claude and Codex, and to
// Antigravity through plugins/<name>/plugin.json (hello's dir a symlink).
func tools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(p, s string) {
		p = filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk := `{"name":"tools","plugins":[{"name":"quota"},{"name":"hello"},{"name":"buildermesh"}]}`
	write(".claude-plugin/marketplace.json", mk)
	write(".agents/plugins/marketplace.json", mk)
	write("plugins/quota/plugin.json", `{"name":"quota","version":"0.1.0"}`)
	elsewhere := filepath.Join(t.TempDir(), "hello")
	os.MkdirAll(elsewhere, 0o755)
	os.WriteFile(filepath.Join(elsewhere, "plugin.json"), []byte(`{"name":"hello"}`), 0o644)
	if err := os.Symlink(elsewhere, filepath.Join(dir, "plugins", "hello")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// SyncRepoPlugins installs every declared plugin on every harness present,
// records each at <repo>@<commit>, does nothing more at the same commit,
// and refreshes each (a Claude reinstall, a Codex re-add) at a new one even
// though no version moved.
func TestSyncRepoPlugins(t *testing.T) {
	ctx := context.Background()
	dir := tools(t)
	stateDir := t.TempDir()
	clLog := filepath.Join(t.TempDir(), "claude.log")
	fake, _ := filepath.Abs("../../testdata/fake-claude-plugin.sh")
	t.Setenv("BMESH_CLAUDE_COMMAND", "/bin/sh "+fake)
	t.Setenv("FAKE_CLAUDE_STATE", "")
	t.Setenv("FAKE_PLUGIN_FAIL", "")
	t.Setenv("FAKE_CLAUDE_MARKETPLACES", "[]")
	t.Setenv("FAKE_CLAUDE_LIST", "[]")
	fakeCodex(t)
	cfg := filepath.Join(t.TempDir(), "gemini")
	os.MkdirAll(cfg, 0o755)
	t.Setenv("BMESH_ANTIGRAVITY_CONFIG_DIR", cfg)
	t.Setenv("BMESH_ANTIGRAVITY_COMMAND", "")

	o := SyncOptions{Repo: "tools", RepoDir: dir, CommitSHA: "c1", StateDir: stateDir, Plugins: []string{"*"}}
	t.Setenv("FAKE_PLUGIN_LOG", clLog) // both fakes log here, in call order
	lines, err := SyncRepoPlugins(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(lines, "\n")
	for _, w := range []string{"claude: added marketplace tools (" + dir + ")", "claude: installed hello@tools at tools@c1",
		"claude: installed quota@tools at tools@c1", "codex: added marketplace tools (" + dir + ")",
		"codex: added hello@tools at tools@c1", "codex: added quota@tools at tools@c1",
		"agy: added hello (" + filepath.Join(dir, "plugins", "hello") + ")", "agy: added quota ("} {
		if !strings.Contains(got, w) {
			t.Fatalf("no %q in\n%s", w, got)
		}
	}
	if strings.Contains(got, "buildermesh") {
		t.Fatalf("synced buildermesh from a checkout:\n%s", got)
	}
	var st map[string]map[string]string
	b, _ := os.ReadFile(filepath.Join(stateDir, SyncFile))
	if err := json.Unmarshal(b, &st); err != nil || st["claude"]["quota@tools"] != "tools@c1" || st["codex"]["hello@tools"] != "tools@c1" || st["agy"]["quota"] != "tools@c1" {
		t.Fatalf("record %s %v", b, err)
	}
	entries, err := AntigravityConfigEntries("plugins.json")
	if err != nil || len(entries) != 1 || len(entries[0].IncludeOnly) != 2 {
		t.Fatalf("agy entries %+v %v", entries, err)
	}

	// The same commit, everything installed: nothing to do.
	t.Setenv("FAKE_CLAUDE_MARKETPLACES", fmt.Sprintf(`[{"name":"tools","source":"directory","path":%q}]`, dir))
	t.Setenv("FAKE_CLAUDE_LIST", `[{"id":"quota@tools","scope":"user","enabled":true},{"id":"hello@tools","scope":"user","enabled":false}]`)
	os.Remove(clLog)
	lines, err = SyncRepoPlugins(ctx, o)
	if err != nil || strings.Join(lines, "|") != "claude: enabled hello@tools at tools@c1" {
		t.Fatalf("same commit: %q %v", lines, err)
	}
	if got := logged(t, clLog); got != "plugin enable hello@tools --scope user" {
		t.Fatalf("same commit calls %q", got)
	}

	// A new commit, no version bumped: every install is refreshed.
	t.Setenv("FAKE_CLAUDE_LIST", `[{"id":"quota@tools","scope":"user","enabled":true},{"id":"hello@tools","scope":"user","enabled":true}]`)
	o.CommitSHA = "c2"
	o.Plugins = []string{"quota"}
	os.Remove(clLog)
	lines, err = SyncRepoPlugins(ctx, o)
	if err != nil || strings.Join(lines, "|") != "claude: reinstalled quota@tools at tools@c2|codex: refreshed quota@tools at tools@c2" {
		t.Fatalf("new commit: %q %v", lines, err)
	}
	if got := logged(t, clLog); got != "plugin marketplace update tools|plugin uninstall quota@tools --scope user|plugin install quota@tools --scope user|plugin add quota@tools --json" {
		t.Fatalf("new commit calls %q", got)
	}

	// A declared plugin the checkout doesn't have is an error; the rest sync.
	o.Plugins = []string{"nope"}
	if _, err := SyncRepoPlugins(ctx, o); err == nil || !strings.Contains(err.Error(), "plugin nope: not in") {
		t.Fatalf("missing: %v", err)
	}
}

// A Claude marketplace of the repo's name that reads another dir is
// reported and left alone; an Antigravity snapshot copy is refreshed with
// agy at a new commit.
func TestSyncRepoPluginsElsewhereAndSnapshot(t *testing.T) {
	ctx := context.Background()
	dir := tools(t)
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("FAKE_PLUGIN_LOG", log)
	t.Setenv("FAKE_PLUGIN_FAIL", "")
	t.Setenv("FAKE_CLAUDE_STATE", "")
	fake, _ := filepath.Abs("../../testdata/fake-claude-plugin.sh")
	agy, _ := filepath.Abs("../../testdata/fake-agy.sh")
	t.Setenv("BMESH_CLAUDE_COMMAND", "/bin/sh "+fake)
	t.Setenv("FAKE_CLAUDE_MARKETPLACES", `[{"name":"tools","source":"github","repo":"o/tools"}]`)
	t.Setenv("BMESH_CODEX_COMMAND", "")
	t.Setenv("PATH", "/usr/bin:/bin") // the fakes need cat; no claude or codex there
	cfg := filepath.Join(t.TempDir(), "gemini")
	os.MkdirAll(filepath.Join(cfg, "plugins", "quota"), 0o755)
	os.WriteFile(filepath.Join(cfg, "plugins", "quota", "plugin.json"), []byte(`{"name":"quota"}`), 0o644)
	t.Setenv("BMESH_ANTIGRAVITY_CONFIG_DIR", cfg)
	t.Setenv("BMESH_ANTIGRAVITY_COMMAND", "/bin/sh "+agy)
	o := SyncOptions{RepoDir: dir, CommitSHA: "c1", StateDir: t.TempDir(), Plugins: []string{"quota"}}
	lines, err := SyncRepoPlugins(ctx, o)
	if err == nil || !strings.Contains(err.Error(), "claude: marketplace tools reads o/tools") {
		t.Fatalf("err %v", err)
	}
	if strings.Join(lines, "|") != "agy: refreshed quota at "+filepath.Base(dir)+"@c1" {
		t.Fatalf("lines %q", lines)
	}
	if got := logged(t, log); got != "plugin install "+filepath.Join(dir, "plugins", "quota") {
		t.Fatalf("calls %q", got)
	}
	os.Remove(log)
	if lines, _ := SyncRepoPlugins(ctx, o); len(lines) != 0 || logged(t, log) != "" {
		t.Fatalf("again %q %q", lines, logged(t, log))
	}
}
