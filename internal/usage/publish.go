package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/store"
)

// passBytes bounds what one pass reads; a var for the tests.
var passBytes int64 = 64 << 20

const (
	// Keep is the first pass's reach.
	Keep = 30 * 24 * time.Hour
	// quiet is how long a file goes unwritten before its newest call is
	// read without a later line to show it finished.
	quiet = time.Minute
)

// Sink is where a pass adds its rows: the hub, as this box.
type Sink interface {
	AddUsage(ctx context.Context, u store.Usage) (store.Usage, error)
}

// Node is a session this box started, as a pass matches a transcript to it.
type Node struct {
	Path, Role, Repo, Worktree, Session string
	StartedAt                           time.Time
}

// Env is what a pass needs.
type Env struct {
	Hub         Sink
	Nodes       func(ctx context.Context) ([]Node, error) // this box's sessions
	Host        string
	Claude      string            // the Claude Code config dir: CLAUDE_CONFIG_DIR, else ~/.claude
	Antigravity []string          // Antigravity provider/brain roots (~/.t3/userdata/providers/antigravity, ~/.gemini/antigravity)
	Codex       string            // the Codex home dir: CODEX_HOME, else ~/.codex
	StateDir    string            // the cursor is <StateDir>/usage/cursor.json
	Checkouts   string            // routine instances' checkouts root ([runner] checkouts, expanded)
	Repos       map[string]string // the registry's rows: name to checkout path
	Log         *slog.Logger
	Now         func() time.Time
}

// cursor is what the passes have read, per transcript file under
// <Claude>/projects.
type cursor struct {
	Files map[string]*entry `json:"files"`
}

// entry is one file's: its offset, which agent it is (Agent "" while
// undecided), and its reader's state.
type entry struct {
	Off     int64  `json:"off"`
	Agent   string `json:"agent,omitempty"`
	Role    string `json:"role,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Session string `json:"session,omitempty"`
	Sub     string `json:"sub,omitempty"`
	Desc    string `json:"desc,omitempty"`
	Logged  bool   `json:"logged,omitempty"`
	State
}

// pass is one run over the transcripts.
type pass struct {
	env   Env
	cur   *cursor
	nodes []Node // this box's, read once a pass before any file is decided
}

func (p *pass) cursorPath() string { return filepath.Join(p.env.StateDir, "usage", "cursor.json") }

func (p *pass) projects() string { return filepath.Join(p.env.Claude, "projects") }

func (p *pass) rel(path string) string {
	r, err := filepath.Rel(p.projects(), path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(r)
}

// here is the nodes on this box.
func (p *pass) here() []Node { return p.nodes }

// readNodes reads the nodes on this box; an error leaves every file
// undecided for the next pass, never decided without them.
func (p *pass) readNodes(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	nodes, err := p.env.Nodes(ctx)
	if err != nil {
		return fmt.Errorf("usage: read nodes: %w", err)
	}
	p.nodes = nodes
	return nil
}

// Pass reads what grew in this box's transcripts and adds it to the hub:
// each file from its offset to its last newline, the files modified in the
// last Keep on the first pass (newest first so live windows fill immediately),
// at most passBytes a pass. The cursor moves only after the hub took a
// segment's rows.
func Pass(ctx context.Context, env Env) error {
	if env.Hub == nil || env.Nodes == nil {
		return nil // no hub: nothing to add to
	}
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.Log == nil {
		env.Log = slog.New(slog.DiscardHandler)
	}
	p := &pass{env: env, cur: &cursor{Files: map[string]*entry{}}}
	hasClaude := env.Claude != ""
	if hasClaude {
		_, err := os.Stat(p.projects())
		hasClaude = err == nil
	}
	hasAgy := false
	for _, r := range env.Antigravity {
		if r != "" {
			if _, err := os.Stat(r); err == nil {
				hasAgy = true
				break
			}
		}
	}
	hasCodex := false
	if env.Codex != "" {
		if _, err := os.Stat(filepath.Join(env.Codex, "sessions")); err == nil {
			hasCodex = true
		}
	}
	if !hasClaude && !hasAgy && !hasCodex {
		return nil // no transcripts on this box: the cursor is left alone
	}
	if b, err := os.ReadFile(p.cursorPath()); err == nil {
		if err := json.Unmarshal(b, p.cur); err != nil {
			return fmt.Errorf("usage: %s: %w", p.cursorPath(), err)
		}
		if p.cur.Files == nil {
			p.cur.Files = map[string]*entry{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	now := env.Now()
	var mains, subs []harnessFile
	seen := map[string]bool{}
	if hasClaude {
		for _, glob := range []string{"*/*.jsonl", "*/*/subagents/*.jsonl"} {
			paths, _ := filepath.Glob(filepath.Join(p.projects(), glob))
			for _, path := range paths {
				st, err := os.Stat(path)
				if err != nil || !st.Mode().IsRegular() {
					continue
				}
				rel := p.rel(path)
				seen[rel] = true
				e := p.cur.Files[rel]
				if e == nil && now.Sub(st.ModTime()) > Keep || e != nil && e.Off >= st.Size() {
					continue
				}
				kind := "claude"
				if glob != "*/*.jsonl" {
					kind = "claude-sub"
				}
				f := harnessFile{path: path, key: rel, kind: kind, size: st.Size(), mod: st.ModTime()}
				if kind == "claude" {
					mains = append(mains, f)
				} else {
					subs = append(subs, f)
				}
			}
		}
	}
	extras := p.discoverHarnesses(now, seen)
	for rel := range p.cur.Files {
		if seen[rel] {
			continue
		}
		switch {
		case strings.HasPrefix(rel, "agy:"):
			if hasAgy {
				delete(p.cur.Files, rel)
			}
		case strings.HasPrefix(rel, "codex:"):
			if hasCodex {
				delete(p.cur.Files, rel)
			}
		default:
			if hasClaude {
				delete(p.cur.Files, rel)
			}
		}
	}
	all := make([]harnessFile, 0, len(mains)+len(subs)+len(extras))
	all = append(all, mains...)
	all = append(all, subs...)
	all = append(all, extras...)
	sort.Slice(all, func(i, j int) bool {
		if !all[i].mod.Equal(all[j].mod) {
			return all[i].mod.After(all[j].mod)
		}
		return all[i].kind != "claude-sub" && all[j].kind == "claude-sub"
	})
	for _, f := range all {
		if e := p.cur.Files[f.key]; e == nil || e.Agent == "" {
			if err := p.readNodes(ctx); err != nil {
				return err
			}
			break
		}
	}
	budget := passBytes
	for _, f := range all {
		if budget <= 0 || ctx.Err() != nil {
			break
		}
		e := p.cur.Files[f.key]
		if e == nil {
			e = &entry{}
			p.cur.Files[f.key] = e
		}
		if e.Agent == "" {
			var ok bool
			switch f.kind {
			case "claude":
				ok = p.assignMain(f.path, e)
			case "claude-sub":
				ok = p.assignSub(f.path, e)
			case "agy":
				ok = p.assignAgy(f.path, e)
			case "codex":
				ok = p.assignCodex(f.path, e)
			}
			if !ok {
				continue
			}
		}
		n, err := p.file(ctx, f, e, now.Sub(f.mod) >= quiet, budget)
		budget -= n
		if err != nil {
			return err
		}
	}
	return p.save()
}

// file reads one file from its offset, at most budget bytes (more only to
// end a line that began within them), and adds it in segments of at most
// maxCalls calls; it returns the bytes read.
func (p *pass) file(ctx context.Context, f harnessFile, e *entry, quiet bool, budget int64) (int64, error) {
	fh, err := os.Open(f.path)
	if err != nil {
		return 0, nil // gone since the glob
	}
	defer fh.Close()
	want := min(f.size-e.Off, budget)
	buf := make([]byte, want)
	n, err := fh.ReadAt(buf, e.Off)
	if err != nil && err != io.EOF {
		return int64(n), err
	}
	buf = buf[:n]
	for bytes.LastIndexByte(buf, '\n') < 0 && e.Off+int64(len(buf)) < f.size {
		// One line longer than the budget: read on to its end.
		more := make([]byte, min(f.size-e.Off-int64(len(buf)), 1<<20))
		m, err := fh.ReadAt(more, e.Off+int64(len(buf)))
		buf = append(buf, more[:m]...)
		if m == 0 || err != nil && err != io.EOF {
			break
		}
	}
	readBytes := int64(len(buf))
	i := bytes.LastIndexByte(buf, '\n')
	if i < 0 {
		return readBytes, nil // a half-written line waits for the next pass
	}
	since := p.env.Now().Add(-Keep)
	if f.kind == "agy" || f.kind == "codex" {
		rem := buf[:i+1]
		off := e.Off
		for len(rem) > 0 {
			st := e.State
			var r read
			var rest []byte
			if f.kind == "agy" {
				r, rest = st.segmentAgy(rem, off, since)
			} else {
				r, rest = st.segmentCodex(rem, off, since)
			}
			if r.skipped > 0 && !e.Logged {
				p.env.Log.Warn(fmt.Sprintf("usage: %s: skipped %d lines it does not read", f.key, r.skipped))
				e.Logged = true
			}
			if err := p.add(ctx, e, r.calls); err != nil {
				return readBytes, err
			}
			e.Off, e.State = r.end, st
			if err := p.save(); err != nil {
				return readBytes, err
			}
			off, rem = r.end, rest
		}
		return readBytes, nil
	}
	ls := lines(buf[:i+1], e.Off)
	ls = ls[:cut(ls, e.LastID, quiet)]
	h := how{Sub: e.Sub, Since: since}
	for len(ls) > 0 {
		st := e.State
		r, rest := st.segment(ls, h, ls[len(ls)-1].end)
		if r.skipped > 0 && !e.Logged {
			p.env.Log.Warn(fmt.Sprintf("usage: %s: skipped %d lines it does not read", f.key, r.skipped))
			e.Logged = true
		}
		if err := p.add(ctx, e, r.calls); err != nil {
			return readBytes, err
		}
		e.Off, e.State = r.end, st
		if err := p.save(); err != nil {
			return readBytes, err
		}
		ls = rest
	}
	return readBytes, nil
}

// addBucket groups published usage rows by model and 5-minute window so a
// multi-hour backfill spreads across the console's 5m/30m/1h/1d bars instead
// of piling onto the session's newest call. Clock-aligned 5m buckets can sit
// up to one bar from a sliding 1h window's edges, which matches the bar width.
const addBucket = 5 * time.Minute

// add records calls as one row per (model, 5-minute bucket), at the newest
// call's time inside that bucket.
// shortcut: a crash between the hub taking the rows and the cursor's write
// adds them again on the next pass; key rows by file offset if that matters.
func (p *pass) add(ctx context.Context, e *entry, calls []Call) error {
	type key struct {
		model  string
		bucket int64
	}
	rows := map[key]*store.Usage{}
	var order []key
	var lastBucket int64
	for _, c := range calls {
		at, err := time.Parse(time.RFC3339Nano, c.At)
		b := lastBucket
		if err == nil {
			b = at.UTC().Truncate(addBucket).Unix()
			lastBucket = b
		}
		k := key{model: c.Model, bucket: b}
		u := rows[k]
		if u == nil {
			u = &store.Usage{Repo: e.Repo, NodePath: e.Agent, Role: e.Role, Model: c.Model}
			rows[k] = u
			order = append(order, k)
		}
		u.InputTokens += c.In + c.CW
		u.CacheReadTokens += c.CR
		u.OutputTokens += c.Out
		if err == nil && at.After(u.At) {
			u.At = at
		} else if u.At.IsZero() && b != 0 {
			u.At = time.Unix(b, 0).UTC()
		}
	}
	for _, k := range order {
		if err := p.addRow(ctx, e.Agent, *rows[k]); err != nil {
			return err
		}
	}
	return nil
}

func (p *pass) addRow(ctx context.Context, agent string, u store.Usage) error {
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := p.env.Hub.AddUsage(wctx, u); err != nil {
		return fmt.Errorf("usage: add %s: %w", agent, err)
	}
	return nil
}

// save writes the cursor through a temp file and a rename.
func (p *pass) save() error {
	b, err := json.Marshal(p.cur)
	if err != nil {
		return err
	}
	path := p.cursorPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cursor-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
