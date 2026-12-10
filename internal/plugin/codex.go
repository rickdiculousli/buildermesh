package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrNoCodex is InstallCodex's and StatusCodex's error on a box without
// Codex.
var ErrNoCodex = errors.New("codex is not on PATH")

// CodexMarketplaceFile is where a checkout keeps the marketplace
// `codex plugin marketplace add <dir>` reads.
const CodexMarketplaceFile = ".agents/plugins/marketplace.json"

// CodexCommand is the codex command, split on spaces: $BMESH_CODEX_COMMAND,
// else codex when it is on PATH, else nil.
func CodexCommand() []string {
	if c := strings.Fields(os.Getenv("BMESH_CODEX_COMMAND")); len(c) > 0 {
		return c
	}
	if p, err := exec.LookPath("codex"); err == nil {
		return []string{p}
	}
	return nil
}

// CodexInstall is one of `codex plugin list --json`'s installed plugins.
type CodexInstall struct {
	PluginID          string `json:"pluginId"`
	Version           string `json:"version"`
	Installed         bool   `json:"installed"`
	Enabled           *bool  `json:"enabled,omitempty"`
	MarketplaceSource struct {
		Source string `json:"source"`
	} `json:"marketplaceSource"`
}

// Reads reports whether c is installed from a marketplace at dir or inside it.
func (c CodexInstall) Reads(dir string) bool {
	return c.Installed && c.MarketplaceSource.Source != "" && Within(c.MarketplaceSource.Source, dir)
}

// CodexInstalls lists Codex's installed plugins through base.
func CodexInstalls(ctx context.Context, base []string) ([]CodexInstall, error) {
	out, err := Run(ctx, base, "plugin", "list", "--json")
	if err != nil {
		return nil, err
	}
	var res struct {
		Installed []CodexInstall `json:"installed"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("codex plugin list --json: %v", err)
	}
	return res.Installed, nil
}

// StatusCodex is Codex's buildermesh@buildermesh install, nil when it has
// none.
func StatusCodex(ctx context.Context) (*CodexInstall, error) {
	base := CodexCommand()
	if base == nil {
		return nil, ErrNoCodex
	}
	return codexFind(ctx, base, ID)
}

func codexFind(ctx context.Context, base []string, id string) (*CodexInstall, error) {
	all, err := CodexInstalls(ctx, base)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].PluginID == id && all[i].Installed {
			return &all[i], nil
		}
	}
	return nil, nil
}

// codexAdd runs `codex plugin add id`, joining addErr (the marketplace
// add's) to a failure.
func codexAdd(ctx context.Context, base []string, id string, addErr error) error {
	if _, err := Run(ctx, base, "plugin", "add", id, "--json"); err != nil {
		return errors.Join(addErr, err)
	}
	return nil
}

// InstallCodex points Codex at dir, which holds the written plugin: it
// removes a buildermesh marketplace that reads anything else or fails
// Codex's plugin list (a rewrite deleted its tree), adds dir as
// the buildermesh marketplace and adds buildermesh@buildermesh; an install
// that reads dir but lags its manifest's version is added again, which
// refreshes Codex's copy. It returns one line per change, none when Codex
// already read dir's version.
func InstallCodex(ctx context.Context, dir string) ([]string, error) {
	base := CodexCommand()
	if base == nil {
		return nil, ErrNoCodex
	}
	var lines []string
	cur, err := codexFind(ctx, base, ID)
	if err != nil {
		// Codex keeps the marketplace's resolved path, so a swapped-out tree
		// fails every list: drop the marketplace, then list again.
		if _, rmErr := Run(ctx, base, "plugin", "marketplace", "remove", Name); rmErr != nil {
			return nil, errors.Join(err, rmErr)
		}
		lines = append(lines, fmt.Sprintf("removed codex marketplace %s, which failed codex plugin list", Name))
		if cur, err = codexFind(ctx, base, ID); err != nil {
			return lines, err
		}
	}
	want := ManifestVersion(dir)
	switch {
	case cur != nil && cur.Reads(dir):
		if want == "" || cur.Version == "" || cur.Version == want {
			return nil, nil
		}
		if err := codexAdd(ctx, base, ID, nil); err != nil {
			return nil, err
		}
		lines = append(lines, fmt.Sprintf("codex %s %s -> %s", ID, cur.Version, want))
	default:
		if cur != nil {
			if _, err := Run(ctx, base, "plugin", "marketplace", "remove", Name); err != nil {
				return nil, err
			}
			lines = append(lines, fmt.Sprintf("removed codex marketplace %s (%s)", Name, cur.MarketplaceSource.Source))
		}
		// A marketplace Codex has already (none of its plugins installed, so
		// the list doesn't show it) refuses the add: its error is reported
		// only when the plugin add after it fails too.
		_, addErr := Run(ctx, base, "plugin", "marketplace", "add", dir)
		if addErr == nil {
			lines = append(lines, fmt.Sprintf("added codex marketplace %s (%s)", Name, dir))
		}
		if err := codexAdd(ctx, base, ID, addErr); err != nil {
			return lines, err
		}
		lines = append(lines, "added codex plugin "+ID)
	}
	cur, err = codexFind(ctx, base, ID)
	if err != nil {
		return lines, err
	}
	if cur == nil || !cur.Reads(dir) {
		return lines, fmt.Errorf("codex plugin list shows no %s from %s", ID, dir)
	}
	return lines, nil
}

// codexMarketplaceName is the name dir's Codex marketplace file gives, ""
// when it has none.
func codexMarketplaceName(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(CodexMarketplaceFile)))
	if err != nil {
		return ""
	}
	var mk struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(b, &mk) != nil {
		return ""
	}
	return mk.Name
}
