package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	buildermesh "github.com/rickdiculousli/buildermesh"
)

// tree is every file under dir with its bytes, the stamp left out.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	dir, err := filepath.EvalSymlinks(dir) // a symlink on Unix
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == stampFile {
			return nil
		}
		b, err := os.ReadFile(p)
		got[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The written dir is the embedded plugin, byte for byte but for the
// manifests' version, which carries the binary's release and the files'
// digest, plus the Codex manifest and marketplace made from the Claude one.
func TestEnsureWritesTheEmbeddedPlugin(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugin")
	wrote, err := Ensure(dir, "v1.2.3 (abcd1234)")
	if err != nil || !wrote {
		t.Fatalf("wrote %v err %v", wrote, err)
	}
	stamp, _, _ := Written(dir)
	version := "1.2.3+" + stamp[:12]
	want := map[string]string{}
	err = fs.WalkDir(buildermesh.Plugin, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(buildermesh.Plugin, p)
		want[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got := tree(t, dir)
	if len(got) != len(want)+2 {
		t.Fatalf("%d files, want %d", len(got), len(want)+2)
	}
	for p, b := range want {
		if manifests[p] {
			if got[p] != versionField.ReplaceAllString(b, `${1}"`+version+`"`) || !strings.Contains(got[p], `"version": "`+version+`"`) {
				t.Fatalf("%s: %s", p, got[p])
			}
			continue
		}
		if got[p] != b {
			t.Fatalf("%s differs from the embedded file", p)
		}
	}
	for _, p := range []string{".claude-plugin/marketplace.json", ".claude-plugin/plugin.json", "plugin.json", "hooks.json",
		"skills/work/SKILL.md", "skills/lead/SKILL.md", "hooks/hooks.json", "third_party/ponytail/LICENSE",
		".codex-plugin/plugin.json", ".agents/plugins/marketplace.json"} {
		if _, ok := got[p]; !ok {
			t.Fatalf("no %s in %v", p, got)
		}
	}
	var codex struct{ Name, Version, Skills string }
	if err := json.Unmarshal([]byte(got[".codex-plugin/plugin.json"]), &codex); err != nil ||
		codex.Name != Name || codex.Version != version || codex.Skills != "./skills/" {
		t.Fatalf("codex manifest %+v %v", codex, err)
	}
	if n := codexMarketplaceName(dir); n != Name {
		t.Fatalf("codex marketplace %q", n)
	}
	if v := ManifestVersion(dir); v != version {
		t.Fatalf("manifest version %q", v)
	}
	if _, label, ok := Written(dir); !ok || label != "v1.2.3 (abcd1234)" {
		t.Fatalf("written by %q %v", label, ok)
	}
	// A build with no release keeps the manifest's version and adds the digest.
	if v := stampedVersion(buildermesh.Plugin, "abcd1234 2026-11-27 modified", "d"); !strings.HasSuffix(v, "+d") || strings.HasPrefix(v, "+") {
		t.Fatalf("dev version %q", v)
	}
}

// trees is every tree Write made beside dir, by base name.
func trees(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(filepath.Dir(dir), ".plugin-*"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range m {
		m[i] = filepath.Base(m[i])
	}
	return m
}

// live is the tree dir names now.
func live(t *testing.T, dir string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Base(r)
}

// A current stamp leaves the dir alone; another binary's (or other files)
// rewrites it whole, dropping what the old one had.
func TestWriteOnlyOnAnotherStamp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugin")
	v1 := fstest.MapFS{"skills/a/SKILL.md": {Data: []byte("a1")}, "skills/b/SKILL.md": {Data: []byte("b1")}}
	if wrote, err := Write(dir, v1, "r1"); err != nil || !wrote {
		t.Fatalf("first: %v %v", wrote, err)
	}
	stray := filepath.Join(dir, "skills", "a", "stray")
	if err := os.WriteFile(stray, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if wrote, err := Write(dir, v1, "r1"); err != nil || wrote {
		t.Fatalf("current: %v %v", wrote, err)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Fatal("a current stamp rewrote the dir")
	}
	// A dir another writer has beside it (one it is still filling) is never touched.
	foreign := filepath.Join(filepath.Dir(dir), ".plugin-old-123")
	if err := os.MkdirAll(filepath.Join(foreign, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if wrote, err := Write(dir, v1, "r2"); err != nil || !wrote {
		t.Fatalf("another binary: %v %v", wrote, err)
	}
	v2 := fstest.MapFS{"skills/a/SKILL.md": {Data: []byte("a2")}}
	if wrote, err := Write(dir, v2, "r2"); err != nil || !wrote {
		t.Fatalf("other files: %v %v", wrote, err)
	}
	if got := tree(t, dir); len(got) != 1 || got["skills/a/SKILL.md"] != "a2" {
		t.Fatalf("dir %v", got)
	}
	want := []string{".plugin-old-123"}
	if runtime.GOOS != "windows" {
		want = append(want, live(t, dir))
		sort.Strings(want)
	}
	if left := trees(t, dir); strings.Join(left, " ") != strings.Join(want, " ") {
		t.Fatalf("beside it %v, want %v", left, want)
	}
}

// failing is an FS whose one file can be read once, by the stamp, and
// not again, by the copy.
type failing struct {
	fstest.MapFS
	bad   string
	opens *int
}

func (f failing) ReadFile(name string) ([]byte, error) {
	if name == f.bad {
		if *f.opens++; *f.opens > 1 {
			return nil, errors.New("fake read failure")
		}
	}
	return f.MapFS.ReadFile(name)
}

// A write that fails partway leaves the old dir whole and its stamp as it
// was, and nothing beside it.
func TestFailedWriteLeavesTheOldDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugin")
	v1 := fstest.MapFS{"skills/a/SKILL.md": {Data: []byte("a1")}, "skills/b/SKILL.md": {Data: []byte("b1")}}
	if _, err := Write(dir, v1, "r1"); err != nil {
		t.Fatal(err)
	}
	before, _, _ := Written(dir)
	beside := trees(t, dir)
	v2 := failing{MapFS: fstest.MapFS{"skills/a/SKILL.md": {Data: []byte("a2")}, "skills/b/SKILL.md": {Data: []byte("b2")}},
		bad: "skills/b/SKILL.md", opens: new(int)}
	if wrote, err := Write(dir, v2, "r2"); err == nil || wrote || !strings.Contains(err.Error(), "fake read failure") {
		t.Fatalf("wrote %v err %v", wrote, err)
	}
	if got := tree(t, dir); got["skills/a/SKILL.md"] != "a1" || got["skills/b/SKILL.md"] != "b1" || len(got) != 2 {
		t.Fatalf("old dir %v", got)
	}
	if after, _, _ := Written(dir); after != before {
		t.Fatalf("stamp %q, was %q", after, before)
	}
	if left := trees(t, dir); strings.Join(left, " ") != strings.Join(beside, " ") {
		t.Fatalf("beside it %v, was %v", left, beside)
	}
}

// fakeClaude points the claude command at testdata's fake, keeping its
// marketplace and install in a state dir; it returns the state dir and
// the fake's log.
func fakeClaude(t *testing.T) (state, log string) {
	t.Helper()
	fake, err := filepath.Abs("../../testdata/fake-claude-plugin.sh")
	if err != nil {
		t.Fatal(err)
	}
	state = t.TempDir()
	log = filepath.Join(state, "log")
	t.Setenv("BMESH_CLAUDE_COMMAND", "/bin/sh "+fake)
	t.Setenv("FAKE_CLAUDE_STATE", state)
	t.Setenv("FAKE_PLUGIN_LOG", log)
	t.Setenv("FAKE_PLUGIN_FAIL", "")
	return state, log
}

func calls(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if !strings.Contains(l, " list --json") {
			out = append(out, l)
		}
	}
	return out
}

// --install on a box whose buildermesh marketplace reads a checkout
// removes it, adds the plugin dir and installs from it; a second run
// changes nothing.
func TestInstallSwitchesTheMarketplace(t *testing.T) {
	state, log := fakeClaude(t)
	dir := t.TempDir()
	old := `[{"name":"buildermesh","source":"directory","path":"/home/x/repos/buildermesh"},{"name":"other","source":"github","repo":"o/other"}]`
	if err := os.WriteFile(filepath.Join(state, "marketplaces.json"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, err := Install(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"removed marketplace buildermesh (/home/x/repos/buildermesh)", "added marketplace buildermesh (" + dir + ")",
		"installed buildermesh@buildermesh (user scope)"}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines %q", lines)
	}
	if got := calls(t, log); strings.Join(got, "\n") != "plugin marketplace remove buildermesh\nplugin marketplace add "+dir+
		"\nplugin install buildermesh@buildermesh --scope user" {
		t.Fatalf("calls %q", got)
	}
	os.Remove(log)
	if lines, err := Install(context.Background(), dir); err != nil || len(lines) != 0 {
		t.Fatalf("second run: %q %v", lines, err)
	}
	if got := calls(t, log); len(got) != 0 {
		t.Fatalf("second run changed %q", got)
	}
	s, err := Status(context.Background())
	if err != nil || !s.Reads(dir) {
		t.Fatalf("status %+v %v", s, err)
	}
}

// A box with no buildermesh marketplace gets it added and installed; one
// from GitHub is replaced like a checkout's.
func TestInstallFreshAndFromGitHub(t *testing.T) {
	state, log := fakeClaude(t)
	dir := t.TempDir()
	if lines, err := Install(context.Background(), dir); err != nil || len(lines) != 2 {
		t.Fatalf("fresh: %q %v", lines, err)
	}
	if got := calls(t, log); len(got) != 2 || !strings.HasPrefix(got[0], "plugin marketplace add") {
		t.Fatalf("fresh calls %q", got)
	}
	gh := `[{"name":"buildermesh","source":"github","repo":"rickdiculousli/buildermesh"}]`
	if err := os.WriteFile(filepath.Join(state, "marketplaces.json"), []byte(gh), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, err := Install(context.Background(), dir)
	if err != nil || len(lines) != 3 || lines[0] != "removed marketplace buildermesh (rickdiculousli/buildermesh)" {
		t.Fatalf("github: %q %v", lines, err)
	}
}

// An install that fails once the old marketplace is gone says how to put
// it back.
func TestInstallFailureSaysHowToRestore(t *testing.T) {
	state, _ := fakeClaude(t)
	old := `[{"name":"buildermesh","source":"directory","path":"/home/x/repos/buildermesh"}]`
	if err := os.WriteFile(filepath.Join(state, "marketplaces.json"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_PLUGIN_FAIL", "install")
	t.Setenv("FAKE_PLUGIN_EXIT", "1")
	lines, err := Install(context.Background(), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "to put the old marketplace back: claude plugin marketplace add /home/x/repos/buildermesh && claude plugin install buildermesh@buildermesh --scope user") {
		t.Fatalf("err %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("lines %q", lines)
	}
}

// Without claude, Install and Status say so.
func TestNoClaude(t *testing.T) {
	t.Setenv("BMESH_CLAUDE_COMMAND", "")
	t.Setenv("PATH", t.TempDir())
	if _, err := Install(context.Background(), t.TempDir()); !errors.Is(err, ErrNoClaude) {
		t.Fatalf("install: %v", err)
	}
	if _, err := Status(context.Background()); !errors.Is(err, ErrNoClaude) {
		t.Fatalf("status: %v", err)
	}
}

// InstallAntigravity adds bmesh's plugin dir to plugins.json without
// clobbering existing entries or inherits, removes a shadowing copy, and is
// idempotent on a second run.
func TestInstallAntigravity(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "gemini-config")
	if err := os.MkdirAll(filepath.Join(cfgDir, "plugins", "buildermesh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BMESH_ANTIGRAVITY_CONFIG_DIR", cfgDir)
	t.Setenv("BMESH_ANTIGRAVITY_COMMAND", "")

	// Seed plugins.json with an existing tools entry and inherits, plus a stale
	// single-plugin buildermesh entry pointing at an old checkout.
	oldCheckout := filepath.Join(t.TempDir(), "old-bmesh")
	if err := os.MkdirAll(oldCheckout, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldCheckout, "plugin.json"), []byte(`{"name":"buildermesh"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	seed := `{"inherits":[{"path":"/shared/plugins.json"}],"entries":[{"path":"/tools/plugins","include_only":["quota"]},{"path":"` +
		filepath.Dir(oldCheckout) + `","include_only":["` + filepath.Base(oldCheckout) + `"]}]}`
	if err := os.WriteFile(filepath.Join(cfgDir, "plugins.json"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "plugin")
	if _, err := Ensure(dir, "v1"); err != nil {
		t.Fatal(err)
	}
	s, err := StatusAntigravity(dir)
	if err != nil || s.Reads || s.Shadowed == "" {
		t.Fatalf("before: %+v %v", s, err)
	}

	lines, err := InstallAntigravity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 {
		t.Fatalf("lines %q", lines)
	}
	s, err = StatusAntigravity(dir)
	if err != nil || !s.Reads || s.Shadowed != "" {
		t.Fatalf("after: %+v %v", s, err)
	}

	// Preserves existing entries and inherits.
	entries, err := AntigravityConfigEntries("plugins.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Path != "/tools/plugins" || !SamePath(entries[1].Path, filepath.Dir(dir)) {
		t.Fatalf("entries %+v", entries)
	}
	raw, err := os.ReadFile(filepath.Join(cfgDir, "plugins.json"))
	if err != nil || !strings.Contains(string(raw), `"/shared/plugins.json"`) {
		t.Fatalf("inherits lost: %s %v", raw, err)
	}

	// Second run is a no-op.
	lines, err = InstallAntigravity(dir)
	if err != nil || len(lines) != 0 {
		t.Fatalf("second run: %q %v", lines, err)
	}
}

// Root plugin.json and .claude-plugin/plugin.json must stay in step.
func TestEmbeddedManifestsMatch(t *testing.T) {
	type manifest struct {
		Name        string `json:"name"`
		Version     string `json:"version"`
		Description string `json:"description"`
	}
	read := func(p string) manifest {
		b, err := fs.ReadFile(buildermesh.Plugin, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		var m manifest
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		return m
	}
	root := read("plugin.json")
	claude := read(".claude-plugin/plugin.json")
	if root != claude {
		t.Fatalf("plugin.json %+v != .claude-plugin/plugin.json %+v", root, claude)
	}
}

func TestNoAntigravity(t *testing.T) {
	t.Setenv("BMESH_ANTIGRAVITY_COMMAND", "")
	t.Setenv("BMESH_ANTIGRAVITY_CONFIG_DIR", filepath.Join(t.TempDir(), "absent"))
	t.Setenv("PATH", t.TempDir())
	if _, err := InstallAntigravity(t.TempDir()); !errors.Is(err, ErrNoAntigravity) {
		t.Fatalf("install: %v", err)
	}
	if _, err := StatusAntigravity(t.TempDir()); !errors.Is(err, ErrNoAntigravity) {
		t.Fatalf("status: %v", err)
	}
}
