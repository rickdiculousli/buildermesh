// Package plugin writes the buildermesh plugin the binary carries to a dir
// of bmesh's own and points Claude Code, Codex and Antigravity at it, so
// the skills a box's sessions load are always its binary's; and it syncs
// the plugins a tools repo declares into the same harnesses (sync.go).
package plugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	buildermesh "github.com/rickdiculousli/buildermesh"
)

// Name is the plugin's name and its marketplace's; ID is its install.
const (
	Name = "buildermesh"
	ID   = Name + "@" + Name
)

// stampFile, at the dir's root, holds the stamp of the binary that wrote it.
const stampFile = ".bmesh-stamp"

// Dir is the plugin dir under the state dir.
func Dir(stateDir string) string { return filepath.Join(stateDir, "plugin") }

// Stamp is what a dir written from files by the binary labelled label
// carries: a digest of the files, then the label (`bmesh version`'s).
func Stamp(files fs.FS, label string) (string, error) {
	var paths []string
	err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			paths = append(paths, p)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		b, err := fs.ReadFile(files, p)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\x00%d\x00", p, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:12] + " " + label, nil
}

// Written is the stamp of dir and the label in it; ok is false when dir
// has none (never written, or not a plugin dir).
func Written(dir string) (stamp, label string, ok bool) {
	b, err := os.ReadFile(filepath.Join(dir, stampFile))
	if err != nil {
		return "", "", false
	}
	stamp = strings.TrimSpace(string(b))
	_, label, _ = strings.Cut(stamp, " ")
	return stamp, label, stamp != ""
}

// Ensure writes the embedded plugin to dir unless dir already carries its
// stamp for label; wrote says whether it wrote.
func Ensure(dir, label string) (wrote bool, err error) {
	return Write(dir, buildermesh.Plugin, label)
}

// Write writes files to dir whole, unless dir's stamp is already theirs
// for label: into a new dir beside it, which then replaces it (swap), so a
// session reads the old tree or the new one, never half of one. The
// manifests' version is stamped (stampedVersion) and, for a Claude plugin
// with no Codex manifest, a Codex manifest and marketplace are added. A
// write that fails leaves the old dir as it was.
func Write(dir string, files fs.FS, label string) (wrote bool, err error) {
	stamp, err := Stamp(files, label)
	if err != nil {
		return false, err
	}
	if cur, _, ok := Written(dir); ok && cur == stamp {
		return false, nil
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return false, err
	}
	digest, _, _ := strings.Cut(stamp, " ")
	tmp, err := os.MkdirTemp(parent, treePrefix(dir)+digest+"-")
	if err != nil {
		return false, err
	}
	swapped := false
	defer func() {
		if !swapped {
			os.RemoveAll(tmp)
		}
	}()
	version := stampedVersion(files, label, digest)
	err = fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		to := filepath.Join(tmp, filepath.FromSlash(p))
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		b, err := fs.ReadFile(files, p)
		if err != nil {
			return err
		}
		if manifests[p] && version != "" {
			b = versionField.ReplaceAll(b, []byte(`${1}"`+version+`"`))
		}
		return os.WriteFile(to, b, 0o644)
	})
	if err != nil {
		return false, fmt.Errorf("write plugin: %w", err)
	}
	extra, err := codexFiles(files, version)
	if err != nil {
		return false, fmt.Errorf("write plugin: %w", err)
	}
	for p, b := range extra {
		to := filepath.Join(tmp, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return false, err
		}
		if err := os.WriteFile(to, b, 0o644); err != nil {
			return false, err
		}
	}
	// Last, so a dir with this stamp has every file.
	if err := os.WriteFile(filepath.Join(tmp, stampFile), []byte(stamp+"\n"), 0o644); err != nil {
		return false, err
	}
	if err := swap(tmp, dir, stamp); err != nil {
		return false, fmt.Errorf("write plugin: %w", err)
	}
	swapped = true
	return true, nil
}

// treePrefix starts the base of every tree Write makes beside dir:
// .<base>-<digest12>-<rand>.
func treePrefix(dir string) string { return "." + filepath.Base(dir) + "-" }

// manifests are the files whose "version" Write stamps.
var manifests = map[string]bool{
	"plugin.json":                     true,
	".claude-plugin/plugin.json":      true,
	".claude-plugin/marketplace.json": true,
	".codex-plugin/plugin.json":       true,
}

var versionField = regexp.MustCompile(`("version"\s*:\s*)"[^"]*"`)

// stampedVersion is the version Write gives the manifests: the release in
// label (`v0.8.1 (…)` gives 0.8.1), else the version the manifest carries,
// then +digest, so a harness that caches a plugin by its version (Claude
// Code, Codex) takes every change of files as a new one. "" when neither
// names a version.
func stampedVersion(files fs.FS, label, digest string) string {
	base := ""
	if f := strings.Fields(label); len(f) > 0 && len(f[0]) > 1 && f[0][0] == 'v' && f[0][1] >= '0' && f[0][1] <= '9' {
		base = f[0][1:]
	}
	if base == "" {
		base = manifestOf(files).Version
	}
	if base == "" {
		return ""
	}
	return base + "+" + digest
}

// manifest is what a plugin.json says of its plugin.
type manifest struct {
	Name        string          `json:"name"`
	Version     string          `json:"version,omitempty"`
	Description string          `json:"description,omitempty"`
	Author      json.RawMessage `json:"author,omitempty"`
	Keywords    []string        `json:"keywords,omitempty"`
}

// manifestOf reads files' .claude-plugin/plugin.json, else its plugin.json;
// the zero manifest when neither parses.
func manifestOf(files fs.FS) manifest {
	for _, p := range []string{".claude-plugin/plugin.json", "plugin.json"} {
		var m manifest
		if b, err := fs.ReadFile(files, p); err == nil && json.Unmarshal(b, &m) == nil && m.Name != "" {
			return m
		}
	}
	return manifest{}
}

// ManifestVersion is the version dir's .claude-plugin/plugin.json (else
// plugin.json) gives its plugin, "" when it gives none.
func ManifestVersion(dir string) string { return manifestOf(os.DirFS(dir)).Version }

// codexFiles is what a Claude plugin in files lacks for Codex to load it:
// a .codex-plugin/plugin.json from its Claude manifest and an
// .agents/plugins/marketplace.json naming it at the root. None when files
// has no Claude manifest or already has a Codex one.
func codexFiles(files fs.FS, version string) (map[string][]byte, error) {
	if _, err := fs.Stat(files, ".codex-plugin/plugin.json"); err == nil {
		return nil, nil
	}
	b, err := fs.ReadFile(files, ".claude-plugin/plugin.json")
	if err != nil {
		return nil, nil
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil || m.Name == "" {
		return nil, nil
	}
	if version != "" {
		m.Version = version
	}
	codex := struct {
		manifest
		Skills string `json:"skills,omitempty"`
	}{manifest: m}
	if st, err := fs.Stat(files, "skills"); err == nil && st.IsDir() {
		codex.Skills = "./skills/"
	}
	out := map[string][]byte{}
	if out[".codex-plugin/plugin.json"], err = json.MarshalIndent(codex, "", "  "); err != nil {
		return nil, err
	}
	if _, err := fs.Stat(files, CodexMarketplaceFile); err != nil {
		type source struct {
			Source string `json:"source"`
			Path   string `json:"path"`
		}
		type policy struct {
			Installation   string `json:"installation"`
			Authentication string `json:"authentication"`
		}
		type entry struct {
			Name     string `json:"name"`
			Source   source `json:"source"`
			Policy   policy `json:"policy"`
			Category string `json:"category"`
		}
		mk := struct {
			Name    string  `json:"name"`
			Plugins []entry `json:"plugins"`
		}{m.Name, []entry{{m.Name, source{"local", "./"}, policy{"AVAILABLE", "ON_INSTALL"}, "Productivity"}}}
		if out[CodexMarketplaceFile], err = json.MarshalIndent(mk, "", "  "); err != nil {
			return nil, err
		}
	}
	for p := range out {
		out[p] = append(out[p], '\n')
	}
	return out, nil
}
