package boxd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
)

// LocalNode is a session this box started, as this box recorded it: the
// only source of the worktree, checkout and runner thread any local action
// (poll, wake, land, stop, prune) uses. A hub node with no LocalNode is
// never acted on here, whatever it claims.
type LocalNode struct {
	Path           string    `json:"path"`
	Role           string    `json:"role"`
	Parent         string    `json:"parent,omitempty"`
	Family         string    `json:"family,omitempty"`
	Repo           string    `json:"repo"`
	RepoPath       string    `json:"repo_path"`
	Worktree       string    `json:"worktree"`
	Branch         string    `json:"branch"`
	RunnerKind     string    `json:"runner_kind"`
	RunnerThread   string    `json:"runner_thread"`
	Session        string    `json:"session,omitempty"`    // the harness session id `started` ran from
	Harness        string    `json:"harness,omitempty"`    // "claude", "antigravity" or "codex"
	TokenPath      string    `json:"token_path,omitempty"` // the session's BMESH_TOKEN file
	ReviewRefusals int       `json:"review_refusals,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// LocalNodes is <state dir>/local-nodes, one <path>.json per session.
type LocalNodes struct{ Dir string }

func (l LocalNodes) file(path string) (string, error) {
	if !auth.ValidNodePath(path) {
		return "", fmt.Errorf("local node: %q is not a node path", path)
	}
	return filepath.Join(l.Dir, path+".json"), nil
}

// Save records n, replacing what was recorded for its path.
func (l LocalNodes) Save(n LocalNode) error {
	p, err := l.file(n.Path)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(n, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p, append(b, '\n'))
}

// Load is the session recorded for path; ok is false when there is none.
func (l LocalNodes) Load(path string) (n LocalNode, ok bool, err error) {
	p, err := l.file(path)
	if err != nil {
		return n, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return n, false, nil
	}
	if err != nil {
		return n, false, err
	}
	if err := json.Unmarshal(b, &n); err != nil {
		return n, false, fmt.Errorf("local node %s: %w", path, err)
	}
	if n.Path != path {
		return n, false, fmt.Errorf("local node %s: the file names %q", path, n.Path)
	}
	return n, true, nil
}

// List is every recorded session, by path; an unreadable file is skipped
// and named in the error.
func (l LocalNodes) List() ([]LocalNode, error) {
	ents, err := os.ReadDir(l.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []LocalNode
	var errs []error
	for _, e := range ents {
		path, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || !auth.ValidNodePath(path) {
			continue
		}
		n, ok, err := l.Load(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, errors.Join(errs...)
}

// Remove forgets path; forgetting one never recorded is no error.
func (l LocalNodes) Remove(path string) error {
	p, err := l.file(path)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
