package spec

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// Entry is one `<kind> <ok|fail> t:<tree first 8>[ m:<model>][ c:<tree
// first 8>| at:<commit first 8>]` of a spec's verified line. Carried is the
// tree a model's result was recorded at when it carries to Tree8: the diff
// it read is the one that lands. At is the commit of the branch a result
// was recorded at when later commits left it behind: the entry records what
// ran there, at its own tree Tree8, and is no result for the landed tree.
type Entry struct {
	Kind    string
	OK      bool
	Tree8   string
	Model   string
	Carried string
	At      string
}

// Behind reports an entry that records a result later commits left behind
// (At): its verdict is not the landed tree's.
func (e Entry) Behind() bool { return e.At != "" }

func (e Entry) String() string {
	s := e.Kind + " fail t:" + e.Tree8
	if e.OK {
		s = e.Kind + " ok t:" + e.Tree8
	}
	if e.Model != "" {
		s += " m:" + e.Model
	}
	if e.Carried != "" {
		s += " c:" + e.Carried
	}
	if e.At != "" {
		s += " at:" + e.At
	}
	return s
}

// ErrNoResults is the refusal of an empty entry list.
var ErrNoResults = errors.New("no results for HEAD's tree; run the routines first (bmesh routine run verify)")

var tree8RE = regexp.MustCompile(`^[0-9a-f]{8}$`)

// ParseVerified reads a verified line's value; an empty one is no entries.
func ParseVerified(line string) ([]Entry, error) {
	if strings.TrimSpace(line) == "" {
		return nil, nil
	}
	var out []Entry
	for _, raw := range strings.Split(line, ";") {
		e, err := parseEntry(strings.TrimSpace(raw))
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func parseEntry(s string) (Entry, error) {
	bad := fmt.Errorf("verified entry %q is not `<kind> <ok|fail> t:<tree first 8>[ m:<model>][ c:<tree first 8>| at:<commit first 8>]`", s)
	f := strings.Fields(s)
	if len(f) < 3 || len(f) > 5 {
		return Entry{}, bad
	}
	e := Entry{Kind: f[0]}
	if !kind.NameRE.MatchString(e.Kind) {
		return Entry{}, bad
	}
	switch f[1] {
	case "ok":
		e.OK = true
	case "fail":
	default:
		return Entry{}, bad
	}
	t8, ok := strings.CutPrefix(f[2], "t:")
	if !ok || !tree8RE.MatchString(t8) {
		return Entry{}, bad
	}
	e.Tree8 = t8
	rest := f[3:]
	if len(rest) > 0 && strings.HasPrefix(rest[0], "m:") {
		if e.Model = rest[0][2:]; e.Model == "" {
			return Entry{}, bad
		}
		rest = rest[1:]
	}
	if len(rest) > 1 {
		return Entry{}, bad
	}
	if len(rest) > 0 {
		if c, ok := strings.CutPrefix(rest[0], "c:"); ok && tree8RE.MatchString(c) {
			e.Carried = c
		} else if at, ok := strings.CutPrefix(rest[0], "at:"); ok && tree8RE.MatchString(at) {
			e.At = at
		} else {
			return Entry{}, bad
		}
	}
	return e, nil
}

// FormatVerified is the verified line's value for entries.
func FormatVerified(entries []Entry) string {
	parts := make([]string, len(entries))
	for i, e := range entries {
		parts[i] = e.String()
	}
	return strings.Join(parts, "; ")
}

// Tree resolves rev's tree in the repo.
func Tree(repoPath, rev string) (string, error) {
	out, err := git(repoPath, "rev-parse", "--verify", "--end-of-options", rev+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Results is where recorded routine results are looked up (the hub).
type Results interface {
	FindResult(ctx context.Context, kind, treeHash, argsHash string) (store.Result, bool, error)
	FindResultByPatch(ctx context.Context, kind, repo, patchID, model string) (store.Result, bool, error)
}

// Want is one (kind, model) a verified line needs; Model is "" for a
// command kind.
type Want struct{ Kind, Model string }

// ComposeVerified makes an entry per want from the results a box or the
// operator (store.TrustedRecorder) recorded for the tree of rev (HEAD, or a
// commit) in repoPath (registry repo), with no args; a session's result
// never counts. A model kind with none there takes the newest result of
// that model recorded with rev's patch-id (the diff from its merge-base
// with main to rev) at another tree, as an entry carried from that tree. A
// want with neither is left out. Entries are sorted by kind, then model.
func ComposeVerified(ctx context.Context, rs Results, repoPath, repo, rev string, wants []Want) ([]Entry, error) {
	tree, err := Tree(repoPath, rev)
	if err != nil {
		return nil, err
	}
	patch, err := revPatch(ctx, repoPath, rev)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, w := range wants {
		r, ok, err := rs.FindResult(ctx, w.Kind, tree, "")
		if err != nil {
			return nil, err
		}
		if ok && r.Model == w.Model && store.TrustedRecorder(r.RecordedBy) {
			out = append(out, Entry{Kind: w.Kind, OK: r.OK, Tree8: tree[:8], Model: w.Model})
			continue
		}
		if w.Model == "" || patch == "" {
			continue
		}
		r, ok, err = rs.FindResultByPatch(ctx, w.Kind, repo, patch, w.Model)
		if err != nil {
			return nil, err
		}
		if ok && len(r.TreeHash) >= 8 && store.TrustedRecorder(r.RecordedBy) {
			e := Entry{Kind: w.Kind, OK: r.OK, Tree8: tree[:8], Model: w.Model}
			if r.TreeHash != tree {
				e.Carried = r.TreeHash[:8]
			}
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Model < out[j].Model
	})
	return out, nil
}

// revPatch is the patch-id of the repo's diff from rev's merge-base with
// main (origin/main when there is an origin) to rev: "" when rev is on main
// or there is no main to measure from.
func revPatch(ctx context.Context, repoPath, rev string) (string, error) {
	base := "main"
	if _, err := gitCtx(ctx, repoPath, "remote", "get-url", "origin"); err == nil {
		base = "origin/main"
	}
	mb, err := gitCtx(ctx, repoPath, "merge-base", base, rev)
	if err != nil {
		return "", nil
	}
	return checkout.PatchID(ctx, repoPath, strings.TrimSpace(mb), rev)
}

// Newer reports whether At a is later than b, comparing the strings when
// either does not parse.
func Newer(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339, a)
	tb, errB := time.Parse(time.RFC3339, b)
	if errA != nil || errB != nil {
		return a > b
	}
	return ta.After(tb)
}

// VerifiedLine is FormatVerified(entries), refused unless it reads back
// as the same entries (a model with a ";" or a space would not), so the
// trailer land writes is one done can check.
func VerifiedLine(entries []Entry) (string, error) {
	if len(entries) == 0 {
		return "", ErrNoResults
	}
	value := FormatVerified(entries)
	if back, err := ParseVerified(value); err != nil {
		return "", fmt.Errorf("verified %q: %w", value, err)
	} else if !slices.Equal(back, entries) {
		return "", fmt.Errorf("verified %q would read back as other entries", value)
	}
	return value, nil
}
