package usage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/gitwork"
)

type harnessFile struct {
	path, key, kind string // kind: "claude", "claude-sub", "agy", "codex"
	size            int64
	mod             time.Time
}

// discoverHarnesses finds Antigravity and Codex transcript files modified
// within Keep (or already tracked in the cursor) that have unread bytes.
func (p *pass) discoverHarnesses(now time.Time, seen map[string]bool) []harnessFile {
	var out []harnessFile
	add := func(path, key, kind string) {
		if seen[key] {
			return
		}
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() {
			return
		}
		seen[key] = true
		e := p.cur.Files[key]
		if e == nil && now.Sub(st.ModTime()) > Keep || e != nil && e.Off >= st.Size() {
			return
		}
		out = append(out, harnessFile{path: path, key: key, kind: kind, size: st.Size(), mod: st.ModTime()})
	}
	for _, root := range p.env.Antigravity {
		if root == "" {
			continue
		}
		for _, pat := range []string{
			filepath.Join(root, "*", "antigravity-acp", "brain", "*", ".system_generated", "logs", "transcript.jsonl"),
			filepath.Join(root, "brain", "*", ".system_generated", "logs", "transcript.jsonl"),
		} {
			paths, _ := filepath.Glob(pat)
			for _, path := range paths {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					rel = path
				}
				add(path, "agy:"+filepath.ToSlash(rel), "agy")
			}
		}
	}
	if p.env.Codex != "" {
		sessDir := filepath.Join(p.env.Codex, "sessions")
		paths, _ := filepath.Glob(filepath.Join(sessDir, "*", "*", "*", "rollout-*.jsonl"))
		for _, path := range paths {
			rel, err := filepath.Rel(sessDir, path)
			if err != nil {
				rel = path
			}
			add(path, "codex:"+filepath.ToSlash(rel), "codex")
		}
	}
	return out
}

// agyFirstAt returns the earliest created_at timestamp near the start of an
// Antigravity transcript, or empty when unreadable.
func agyFirstAt(path string) string {
	fh, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<16), 16<<20)
	for n := 0; n < 20 && sc.Scan(); n++ {
		var l struct {
			CreatedAt string `json:"created_at"`
		}
		if json.Unmarshal(sc.Bytes(), &l) == nil && l.CreatedAt != "" {
			return l.CreatedAt
		}
	}
	return ""
}

// assignAgy matches an Antigravity brain/<uuid>/.system_generated/logs/transcript.jsonl
// to a node if one claims its session id, waiting worktreeWait on a young
// transcript so a lead's `started` has time to record its session before
// falling back to a coordinator session.
func (p *pass) assignAgy(path string, e *entry) bool {
	id := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(path))))
	if id == "" || id == "." || id == string(filepath.Separator) {
		return false
	}
	e.Session = id
	for _, n := range p.here() {
		if n.Session != "" && n.Session == id {
			e.Agent, e.Role, e.Repo = n.Path, n.Role, n.Repo
			return true
		}
	}
	if at, err := time.Parse(time.RFC3339Nano, agyFirstAt(path)); err == nil && p.env.Now().Sub(at) < worktreeWait {
		return false
	}
	e.Agent, e.Role, e.Repo = SessionAgent(gitwork.RepoToken(p.env.Host), id), Coordinator, "other"
	return true
}

// codexHead reads a Codex rollout's session_id, timestamp and first cwd.
func codexHead(path string) (id string, h first) {
	fh, err := os.Open(path)
	if err != nil {
		return "", h
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<16), 16<<20)
	for n := 0; n < 200 && sc.Scan(); n++ {
		var l struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				SessionID string `json:"session_id"`
				ID        string `json:"id"`
				Cwd       string `json:"cwd"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		if h.at == "" {
			h.at = l.Timestamp
		}
		if id == "" {
			// session_id is the root thread's id, attributing subagent rollouts to the parent session.
			id = cmpOr(l.Payload.SessionID, l.Payload.ID)
		}
		if h.cwd == "" && l.Payload.Cwd != "" {
			h.cwd = l.Payload.Cwd
		}
		if id != "" && h.cwd != "" && h.at != "" {
			break
		}
	}
	return id, h
}

// assignCodex matches a Codex rollout file to its node, routine or coordinator session.
func (p *pass) assignCodex(path string, e *entry) bool {
	id, h := codexHead(path)
	if h.at == "" {
		return false
	}
	if id == "" {
		id = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	e.Session = id
	if n, ok := p.nodeFor(id, h); ok {
		e.Agent, e.Role, e.Repo = n.Path, n.Role, n.Repo
		return true
	}
	if rpath, repo, ok := p.routine(h.cwd); ok {
		e.Agent, e.Role, e.Repo = rpath, "routine", repo
		return true
	}
	if at, err := time.Parse(time.RFC3339Nano, h.at); err == nil && p.env.Now().Sub(at) < worktreeWait && linked(h.cwd) {
		return false
	}
	e.Agent, e.Role, e.Repo = SessionAgent(gitwork.RepoToken(p.env.Host), id), Coordinator, p.repoOf(h.cwd)
	return true
}

// agyLine is one line of an Antigravity transcript.jsonl.
type agyLine struct {
	StepIndex       int    `json:"step_index"`
	CreatedAt       string `json:"created_at"`
	Model           string `json:"model"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
}

// segmentAgy reads Antigravity JSONL lines in buf (starting at file offset off)
// into st until maxCalls calls are read; rest is the unread suffix of buf.
func (st *State) segmentAgy(buf []byte, off int64, since time.Time) (read, []byte) {
	r := read{end: off + int64(len(buf))}
	cur := off
	rem := buf
	for len(rem) > 0 {
		i := bytes.IndexByte(rem, '\n')
		if i < 0 {
			break
		}
		raw := bytes.TrimSpace(rem[:i+1])
		lineEnd := cur + int64(i+1)
		if len(raw) > 0 {
			var l agyLine
			if json.Unmarshal(raw, &l) != nil {
				r.skipped++
			} else if l.Model != "" && l.InputTokens+l.OutputTokens+l.CacheReadTokens > 0 && l.StepIndex+1 > st.LastStep {
				if len(r.calls) == maxCalls {
					r.end = cur
					return r, rem
				}
				st.LastStep = l.StepIndex + 1
				c := Call{
					At: l.CreatedAt, ID: strconv.Itoa(l.StepIndex), Model: l.Model,
					In: l.InputTokens, CR: l.CacheReadTokens, Out: l.OutputTokens,
					Ctx: l.InputTokens + l.CacheReadTokens,
				}
				if _, ok := keep(c.At, since); ok {
					r.calls = append(r.calls, c)
				}
			}
		}
		cur = lineEnd
		rem = rem[i+1:]
	}
	return r, nil
}

// codexLine is one line of a Codex rollout JSONL file.
type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// segmentCodex reads Codex JSONL lines in buf (starting at file offset off)
// into st, taking deltas of total_token_usage so repeated token_count events
// never double-count.
func (st *State) segmentCodex(buf []byte, off int64, since time.Time) (read, []byte) {
	r := read{end: off + int64(len(buf))}
	cur := off
	rem := buf
	for len(rem) > 0 {
		i := bytes.IndexByte(rem, '\n')
		if i < 0 {
			break
		}
		raw := bytes.TrimSpace(rem[:i+1])
		lineEnd := cur + int64(i+1)
		if len(raw) > 0 {
			var l codexLine
			if json.Unmarshal(raw, &l) != nil {
				r.skipped++
			} else {
				switch l.Type {
				case "turn_context":
					var tc struct {
						Model string `json:"model"`
					}
					if json.Unmarshal(l.Payload, &tc) == nil && tc.Model != "" {
						st.Model = tc.Model
					}
				case "event_msg":
					var ev struct {
						Type string `json:"type"`
						Info *struct {
							Total *struct {
								Input      int64 `json:"input_tokens"`
								CachedIn   int64 `json:"cached_input_tokens"`
								CacheWrite int64 `json:"cache_write_input_tokens"`
								Output     int64 `json:"output_tokens"`
							} `json:"total_token_usage"`
						} `json:"info"`
					}
					if json.Unmarshal(l.Payload, &ev) == nil && ev.Type == "token_count" && ev.Info != nil && ev.Info.Total != nil {
						tot := ev.Info.Total
						// OpenAI/Codex input_tokens includes cached_input_tokens.
						rawIn := max(0, tot.Input-tot.CachedIn)
						dIn := rawIn - st.CodexIn
						dCR := tot.CachedIn - st.CodexCR
						dCW := tot.CacheWrite - st.CodexCW
						dOut := tot.Output - st.CodexOut
						if dIn > 0 || dCR > 0 || dCW > 0 || dOut > 0 {
							if len(r.calls) == maxCalls {
								r.end = cur
								return r, rem
							}
							st.CodexIn = max(st.CodexIn, rawIn)
							st.CodexCR = max(st.CodexCR, tot.CachedIn)
							st.CodexCW = max(st.CodexCW, tot.CacheWrite)
							st.CodexOut = max(st.CodexOut, tot.Output)
							c := Call{
								At: l.Timestamp, Model: st.Model,
								In: max(0, dIn), CR: max(0, dCR), CW: max(0, dCW), Out: max(0, dOut),
							}
							c.Ctx = c.In + c.CR + c.CW
							if _, ok := keep(c.At, since); ok {
								r.calls = append(r.calls, c)
							}
						}
					}
				}
			}
		}
		cur = lineEnd
		rem = rem[i+1:]
	}
	return r, nil
}
