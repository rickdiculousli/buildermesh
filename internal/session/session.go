// Package session measures the context of the agent session a bmesh
// command runs in (or a local node's session in the daemon), from what its
// harness records, and keeps which nudge the session last heard (094).
// A harness bmesh can't read, or a record it doesn't recognise, measures
// nothing: the reader is silent, never wrong.
package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/config"
)

// ReferenceWindow is the context window (1M tokens) that [context] thresholds
// are written for. When a harness reports a different window, thresholds scale
// proportionally.
const ReferenceWindow = 1_000_000

// Reading is a session's context as its harness last recorded it.
type Reading struct {
	Harness string // "claude", "antigravity" or "codex"
	ID      string // the harness's session id
	Tokens  int    // the newest model call's input: the context it read
	Window  int    // the model's context window when reported by the harness (0 = unknown)
	// Main is that the command runs on the session's own thread, not a
	// subagent's: only then is the session told anything or its state
	// changed.
	Main bool
}

// Short is the session id's first eight characters, as `bmesh node context`
// prints it.
func (r Reading) Short() string { return r.ID[:min(8, len(r.ID))] }

// FileSig identifies a transcript's last-seen size and mtime so a daemon poll
// skips re-reading an unchanged file.
type FileSig struct {
	Size    int64
	ModTime time.Time
}

// sessionID is what a session id may be before it goes into a path.
var sessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func claudeID(getenv func(string) string) (string, bool) {
	id := getenv("CLAUDE_CODE_SESSION_ID")
	return id, sessionID.MatchString(id)
}

func agyID(getenv func(string) string) (string, bool) {
	id := getenv("ANTIGRAVITY_CONVERSATION_ID")
	return id, sessionID.MatchString(id)
}

func codexID(getenv func(string) string) (string, bool) {
	id := getenv("CODEX_THREAD_ID")
	return id, sessionID.MatchString(id)
}

// ClaudeDir is Claude Code's config dir, whose projects/ hold its
// transcripts: CLAUDE_CONFIG_DIR, else ~/.claude; false with no home.
func ClaudeDir(getenv func(string) string) (string, bool) {
	if dir := getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir, true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	return filepath.Join(home, ".claude"), true
}

// CodexDir is Codex's home dir, whose sessions/ hold its rollouts:
// CODEX_HOME, else ~/.codex; false with no home.
func CodexDir(getenv func(string) string) (string, bool) {
	if dir := getenv("CODEX_HOME"); dir != "" {
		return dir, true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	return filepath.Join(home, ".codex"), true
}

// Measure reads the context of the session this process runs in: Claude
// Code's (CLAUDE_CODE_SESSION_ID), Antigravity's
// (ANTIGRAVITY_CONVERSATION_ID), or Codex's (CODEX_THREAD_ID). getenv is
// os.Getenv. False when no harness names a session it can read.
func Measure(getenv func(string) string) (Reading, bool) {
	var best Reading
	var bestMod time.Time
	found := false
	consider := func(r Reading, mod time.Time) {
		if !found || mod.After(bestMod) {
			best, bestMod, found = r, mod, true
		}
	}
	if id, ok := claudeID(getenv); ok {
		if path, mod, _, ok := claudeTranscriptMod(getenv, id); ok {
			if t, ok := claudeTail(path); ok {
				consider(Reading{Harness: "claude", ID: id, Tokens: t.tokens, Window: t.window, Main: t.main}, mod)
			}
		}
	}
	if id, ok := agyID(getenv); ok {
		if path, mod, _, ok := agyTranscriptMod(getenv, id); ok {
			if t, ok := agyTail(path); ok {
				consider(Reading{Harness: "antigravity", ID: id, Tokens: t.tokens, Window: t.window, Main: t.main}, mod)
			}
		}
	}
	if id, ok := codexID(getenv); ok {
		if path, mod, _, ok := codexTranscriptMod(getenv, id); ok {
			if t, ok := codexTail(path); ok {
				consider(Reading{Harness: "codex", ID: id, Tokens: t.tokens, Window: t.window, Main: t.main}, mod)
			}
		}
	}
	return best, found
}

// DetectMainSession identifies the active top-level session's harness and
// session id from the environment, preferring the newest transcript when
// several harness vars are set and rejecting any transcript marked as a
// subagent (or off-main). Works even before a transcript has its first usage
// record (e.g. a Codex lead's initial `bmesh node event started`).
func DetectMainSession(getenv func(string) string) (harness, id string, ok bool) {
	type cand struct {
		harness, id, path string
		mod               time.Time
		hasFile           bool
	}
	var cands []cand
	check := func(h string, idFn func(func(string) string) (string, bool), modFn func(func(string) string, string) (string, time.Time, int64, bool)) {
		if sid, valid := idFn(getenv); valid {
			p, mod, _, found := modFn(getenv, sid)
			if found {
				switch h {
				case "antigravity":
					if agyIsSubagent(p) {
						return
					}
				case "codex":
					if codexIsSubagent(p) {
						return
					}
				case "claude":
					if t, ok := claudeTail(p); ok && !t.main {
						return
					}
				}
			}
			cands = append(cands, cand{harness: h, id: sid, path: p, mod: mod, hasFile: found})
		}
	}
	check("antigravity", agyID, agyTranscriptMod)
	check("codex", codexID, codexTranscriptMod)
	check("claude", claudeID, claudeTranscriptMod)
	if len(cands) == 0 {
		return "", "", false
	}
	best := cands[0]
	for _, c := range cands[1:] {
		if c.hasFile && (!best.hasFile || c.mod.After(best.mod)) {
			best = c
		}
	}
	return best.harness, best.id, true
}

// transcriptSig locates the transcript for (harness, id) — searching all
// harnesses when harness is "" — and returns its resolved harness, path, and
// FileSig so callers can skip re-reading unchanged files.
func transcriptSig(getenv func(string) string, harness, id string) (resolvedHarness, path string, sig FileSig, ok bool) {
	if !sessionID.MatchString(id) {
		return "", "", FileSig{}, false
	}
	type finder struct {
		name string
		fn   func(func(string) string, string) (string, time.Time, int64, bool)
	}
	all := []finder{
		{"claude", claudeTranscriptMod},
		{"antigravity", agyTranscriptMod},
		{"codex", codexTranscriptMod},
	}
	for _, f := range all {
		if harness != "" && harness != f.name {
			continue
		}
		if p, mod, sz, found := f.fn(getenv, id); found {
			if !ok || mod.After(sig.ModTime) {
				resolvedHarness, path, sig, ok = f.name, p, FileSig{Size: sz, ModTime: mod}, true
			}
		}
	}
	return resolvedHarness, path, sig, ok
}

// MeasureSession reads the newest context of a recorded top-level session
// (used by the daemon between turns, when no tool call is in flight). When
// prev is non-zero and matches the transcript's current FileSig, it returns
// ok == false without opening or reading the file. Main is true because
// recorded node sessions come from top-level main threads, and each scanner
// skips sidechain/subagent records.
func MeasureSession(getenv func(string) string, harness, id string, prev FileSig) (Reading, FileSig, bool) {
	h, path, sig, ok := transcriptSig(getenv, harness, id)
	if !ok {
		return Reading{}, FileSig{}, false
	}
	if prev != (FileSig{}) && sig == prev {
		return Reading{}, sig, false
	}
	var t tail
	switch h {
	case "claude":
		t, ok = claudeTail(path)
	case "antigravity":
		t, ok = readTail(path, scanAgy)
		if ok && agyIsSubagent(path) {
			return Reading{}, sig, false
		}
	case "codex":
		t, ok = codexTail(path)
		if ok && !t.main {
			return Reading{}, sig, false
		}
	default:
		return Reading{}, FileSig{}, false
	}
	if !ok {
		return Reading{}, sig, false
	}
	return Reading{Harness: h, ID: id, Tokens: t.tokens, Window: t.window, Main: true}, sig, true
}

// claudeTranscriptMod is <dir>/projects/*/<id>.jsonl and its ModTime and size,
// the newest when two project dirs hold one.
func claudeTranscriptMod(getenv func(string) string, id string) (string, time.Time, int64, bool) {
	dir, ok := ClaudeDir(getenv)
	if !sessionID.MatchString(id) || !ok {
		return "", time.Time{}, 0, false
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "projects", "*", id+".jsonl"))
	return newestFile(matches)
}

// codexTranscriptMod is <dir>/sessions/*/*/*/rollout-*-<id>.jsonl and its
// ModTime and size, the newest when several exist.
func codexTranscriptMod(getenv func(string) string, id string) (string, time.Time, int64, bool) {
	dir, ok := CodexDir(getenv)
	if !sessionID.MatchString(id) || !ok {
		return "", time.Time{}, 0, false
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl"))
	return newestFile(matches)
}

// agyTranscriptMod is Antigravity conversation id's transcript.jsonl and
// its ModTime and size, under ANTIGRAVITY_APP_DATA_DIR when set, else
// GEMINI_HOME or the default Antigravity locations under $HOME.
func agyTranscriptMod(getenv func(string) string, id string) (string, time.Time, int64, bool) {
	if !sessionID.MatchString(id) {
		return "", time.Time{}, 0, false
	}
	sub := filepath.Join("brain", id, ".system_generated", "logs", "transcript.jsonl")
	if dir := getenv("ANTIGRAVITY_APP_DATA_DIR"); dir != "" {
		return newestFile([]string{filepath.Join(dir, sub)})
	}
	var paths []string
	if g := getenv("GEMINI_HOME"); g != "" {
		paths = append(paths,
			filepath.Join(g, "antigravity-acp", sub),
			filepath.Join(g, "antigravity-cli", sub),
			filepath.Join(g, sub),
		)
	} else if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths,
			filepath.Join(home, ".gemini", "antigravity-cli", sub),
			filepath.Join(home, ".gemini", "antigravity", sub),
		)
		if matches, _ := filepath.Glob(filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "*", "antigravity-acp", sub)); len(matches) > 0 {
			paths = append(paths, matches...)
		}
	}
	return newestFile(paths)
}

func newestFile(paths []string) (string, time.Time, int64, bool) {
	var best string
	var at time.Time
	var size int64
	for _, m := range paths {
		if st, err := os.Stat(m); err == nil && st.Mode().IsRegular() && (best == "" || st.ModTime().After(at)) {
			best, at, size = m, st.ModTime(), st.Size()
		}
	}
	return best, at, size, best != ""
}

// Tail windows: the reader starts with the last tailFirst bytes and widens
// fourfold while it finds nothing, up to tailMax; never the whole of a
// long transcript.
const (
	tailFirst    = 64 << 10
	tailMax      = 16 << 20
	headMax      = 32 << 10
	codexHeadMax = 128 << 10
)

// tail is what the end of a transcript says.
type tail struct {
	tokens int  // the newest assistant message's context
	window int  // model context window when reported by the harness
	main   bool // the session's own thread is in a tool call (or is a top-level Codex thread)
}

// readTail reads the end of path in widening windows up to tailMax until
// scanFn reports found; false when no window holds an answer.
func readTail(path string, scanFn func([]byte) (tail, bool, bool)) (tail, bool) {
	f, err := os.Open(path)
	if err != nil {
		return tail{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return tail{}, false
	}
	size := st.Size()
	for window := int64(tailFirst); ; window *= 4 {
		start := max(0, size-window)
		buf := make([]byte, size-start)
		if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
			return tail{}, false
		}
		if start > 0 {
			// The first line is cut: drop it.
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				buf = nil
			} else {
				buf = buf[i+1:]
			}
		}
		if t, found, ok := scanFn(buf); found {
			return t, ok
		}
		if start == 0 || window >= tailMax {
			return tail{}, false
		}
	}
}

// claudeTail reads the end of a Claude Code transcript (see scan); false
// when no window up to tailMax holds an answer.
func claudeTail(path string) (tail, bool) { return readTail(path, scan) }

// agyTail reads the end of an Antigravity transcript (see scanAgy) and
// clears main when the conversation's head marks it as a subagent.
func agyTail(path string) (tail, bool) {
	t, ok := readTail(path, scanAgy)
	if !ok {
		return tail{}, false
	}
	if t.main && agyIsSubagent(path) {
		t.main = false
	}
	return t, true
}

// codexTail reads the end of a Codex rollout (see scanCodex) and clears main
// when session_meta marks the rollout as a subagent.
func codexTail(path string) (tail, bool) {
	t, ok := readTail(path, scanCodex)
	if !ok {
		return tail{}, false
	}
	if t.main && codexIsSubagent(path) {
		t.main = false
	}
	return t, true
}

type codexRecord struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// scanCodex reads buf's lines from the last. It is found at the newest
// token_count event_msg whose last_token_usage.input_tokens > 0 (which
// includes cached input tokens in OpenAI/Codex), also capturing
// model_context_window when present. A compacted record newer than that is
// found, not ok.
func scanCodex(buf []byte) (t tail, found, ok bool) {
	for len(buf) > 0 {
		var line []byte
		if i := bytes.LastIndexByte(bytes.TrimRight(buf, "\n"), '\n'); i >= 0 {
			line, buf = buf[i+1:], buf[:i]
		} else {
			line, buf = buf, nil
		}
		if !bytes.Contains(line, []byte(`"type"`)) {
			continue
		}
		var r codexRecord
		if json.Unmarshal(line, &r) != nil {
			continue
		}
		switch r.Type {
		case "compacted":
			return tail{}, true, false
		case "event_msg":
			var ev struct {
				Type string `json:"type"`
				Info *struct {
					ModelContextWindow int `json:"model_context_window"`
					Last               *struct {
						InputTokens int `json:"input_tokens"`
					} `json:"last_token_usage"`
				} `json:"info"`
			}
			if json.Unmarshal(r.Payload, &ev) != nil || ev.Type != "token_count" || ev.Info == nil || ev.Info.Last == nil {
				continue
			}
			if ev.Info.Last.InputTokens > 0 {
				return tail{
					tokens: ev.Info.Last.InputTokens,
					window: ev.Info.ModelContextWindow,
					main:   true,
				}, true, true
			}
		}
	}
	return tail{}, false, false
}

// codexIsSubagent reports whether a Codex rollout's session_meta marks it as
// a subagent (its source is a subagent object or its id differs from the root
// session_id). Each Codex subagent gets its own CODEX_THREAD_ID and rollout.
func codexIsSubagent(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, codexHeadMax)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return false
	}
	buf = buf[:n]
	for len(buf) > 0 {
		var line []byte
		truncated := false
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			line, buf = buf[:i], buf[i+1:]
		} else {
			line, buf, truncated = buf, nil, n == codexHeadMax
		}
		if !bytes.Contains(line, []byte(`"session_meta"`)) {
			continue
		}
		var meta struct {
			Type    string `json:"type"`
			Payload struct {
				ID        string          `json:"id"`
				SessionID string          `json:"session_id"`
				Source    json.RawMessage `json:"source"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &meta) != nil {
			if truncated && bytes.Contains(line, []byte(`"source":{"subagent"`)) {
				return true
			}
			continue
		}
		if meta.Type != "session_meta" {
			continue
		}
		if meta.Payload.SessionID != "" && meta.Payload.ID != "" && meta.Payload.SessionID != meta.Payload.ID {
			return true
		}
		src := bytes.TrimSpace(meta.Payload.Source)
		return len(src) > 0 && src[0] == '{' && bytes.Contains(src, []byte(`"subagent"`))
	}
	return false
}

type agyRecord struct {
	Type            string `json:"type"`
	Source          string `json:"source"`
	Content         string `json:"content"`
	InputTokens     int    `json:"input_tokens"`
	CacheReadTokens int    `json:"cache_read_tokens"`
	ToolCalls       []struct {
		Name string `json:"name"`
	} `json:"tool_calls"`
}

// scanAgy reads buf's lines from the last. It is found at the newest
// PLANNER_RESPONSE whose input_tokens + cache_read_tokens > 0 (input_tokens
// is uncached input, cache_read_tokens cached input). A compaction step
// newer than that is found, not ok. The thread is in a tool call (main)
// when no USER_INPUT followed the response, it issued a run_command call,
// and fewer GENERIC tool-result steps than tool calls have been written.
func scanAgy(buf []byte) (t tail, found, ok bool) {
	generics := 0
	userAfter := false
	for len(buf) > 0 {
		var line []byte
		if i := bytes.LastIndexByte(bytes.TrimRight(buf, "\n"), '\n'); i >= 0 {
			line, buf = buf[i+1:], buf[:i]
		} else {
			line, buf = buf, nil
		}
		if !bytes.Contains(line, []byte(`"type"`)) {
			continue
		}
		var r agyRecord
		if json.Unmarshal(line, &r) != nil {
			continue
		}
		switch {
		case r.Type == "CHECKPOINT" || strings.Contains(strings.ToUpper(r.Type), "COMPACT"):
			return tail{}, true, false
		case r.Type == "GENERIC":
			generics++
		case r.Type == "USER_INPUT":
			userAfter = true
		case r.Type == "PLANNER_RESPONSE":
			sum := r.InputTokens + r.CacheReadTokens
			if sum <= 0 {
				continue
			}
			t.tokens = sum
			hasRunCmd := false
			for _, tc := range r.ToolCalls {
				if tc.Name == "run_command" {
					hasRunCmd = true
					break
				}
			}
			t.main = !userAfter && hasRunCmd && generics < len(r.ToolCalls)
			return t, true, true
		}
	}
	return tail{}, false, false
}

// agyIsSubagent reports whether an Antigravity transcript begins as an
// invoked subagent rather than a top-level user conversation: before its
// first PLANNER_RESPONSE, a subagent has no USER_INPUT and receives its
// prompt in a SYSTEM_MESSAGE (source "SYSTEM") naming its parent sender.
func agyIsSubagent(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, headMax)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return false
	}
	buf = buf[:n]
	for len(buf) > 0 {
		var line []byte
		truncated := false
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			line, buf = buf[:i], buf[i+1:]
		} else {
			line, buf, truncated = buf, nil, n == headMax
		}
		var r agyRecord
		if json.Unmarshal(line, &r) != nil {
			// A subagent prompt longer than headMax cuts the closing brace;
			// the type, source and sender header sit at the start of the line.
			if truncated &&
				bytes.Contains(line, []byte(`"type":"SYSTEM_MESSAGE"`)) &&
				bytes.Contains(line, []byte(`"source":"SYSTEM"`)) &&
				bytes.Contains(line, []byte(`[Message]`)) &&
				bytes.Contains(line, []byte(`sender=`)) {
				return true
			}
			continue
		}
		switch r.Type {
		case "USER_INPUT", "PLANNER_RESPONSE":
			return false
		case "SYSTEM_MESSAGE":
			if r.Source == "SYSTEM" && strings.Contains(r.Content, "[Message]") && strings.Contains(r.Content, "sender=") {
				return true
			}
		}
	}
	return false
}

// record is what scan reads of a transcript line.
type record struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	IsSidechain bool   `json:"isSidechain"`
	Message     *struct {
		ID      string          `json:"id"`
		Content json.RawMessage `json:"content"`
		Usage   *struct {
			Input       int `json:"input_tokens"`
			CacheRead   int `json:"cache_read_input_tokens"`
			CacheCreate int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// block is a content block's type, a tool_use's id and name, and a
// tool_result's tool_use_id.
type block struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	ToolUseID string `json:"tool_use_id"`
}

func (r record) blocks() []block {
	var b []block
	if r.Message != nil && len(r.Message.Content) > 0 && r.Message.Content[0] == '[' {
		json.Unmarshal(r.Message.Content, &b)
	}
	return b
}

// scan reads buf's lines from the last, on the session's own thread (a
// line marked isSidechain is a subagent's). It is found at the newest
// assistant message whose usage sums above 0 (a message Claude Code makes
// up has all zeros): ok, with its context, input_tokens +
// cache_read_input_tokens + cache_creation_input_tokens. A compaction newer
// than that is found, not ok. The thread is in a tool call (main) when a
// model call newer than that message is in flight (an api-request line:
// Claude Code writes a message a second or so after its tools start), or
// when the message has a Bash call with no tool_result yet and no Agent or
// Task call without one: a subagent runs while its parent waits on its
// Agent call.
func scan(buf []byte) (t tail, found, ok bool) {
	results := map[string]bool{} // tool_use ids answered after the message
	inflight := false
	msg := ""
	var calls []block
	for len(buf) > 0 {
		var line []byte
		if i := bytes.LastIndexByte(bytes.TrimRight(buf, "\n"), '\n'); i >= 0 {
			line, buf = buf[i+1:], buf[:i]
		} else {
			line, buf = buf, nil
		}
		if !bytes.Contains(line, []byte(`"type"`)) {
			continue
		}
		var r record
		if json.Unmarshal(line, &r) != nil || r.IsSidechain {
			continue
		}
		if msg != "" {
			// Collecting the newest message's lines, one per content block,
			// up to the turn before it.
			if r.Type == "user" || r.Type == "system" || r.Type == "assistant" && (r.Message == nil || r.Message.ID != msg) {
				break
			}
			if r.Type == "assistant" {
				calls = append(calls, r.blocks()...)
			}
			continue
		}
		switch r.Type {
		case "api-request":
			inflight = true
		case "user":
			for _, b := range r.blocks() {
				if b.Type == "tool_result" {
					results[b.ToolUseID] = true
				}
			}
		case "system":
			if r.Subtype == "compact_boundary" {
				return tail{}, true, false
			}
		case "assistant":
			if r.Message == nil || r.Message.Usage == nil {
				continue
			}
			u := r.Message.Usage
			if sum := u.Input + u.CacheRead + u.CacheCreate; sum > 0 {
				t.tokens, msg = sum, r.Message.ID
				calls = r.blocks()
				if msg == "" {
					buf = nil // no id to group lines by: this line alone
				}
			}
		}
	}
	if msg == "" && t.tokens == 0 {
		return tail{}, false, false
	}
	bash, agent := false, false
	for _, c := range calls {
		if c.Type == "tool_use" && !results[c.ID] {
			bash = bash || c.Name == "Bash"
			agent = agent || c.Name == "Agent" || c.Name == "Task"
		}
	}
	t.main = inflight || bash && !agent
	return t, true, true
}

// Thresholds returns c scaled proportionally to window when window > 0 and
// differs from ReferenceWindow (1M tokens).
func Thresholds(c config.ContextConfig, window int) config.ContextConfig {
	if window <= 0 || window == ReferenceWindow {
		return c
	}
	scale := func(n int) int {
		if n <= 0 {
			return 0
		}
		return int(int64(n) * int64(window) / ReferenceWindow)
	}
	return config.ContextConfig{
		NudgeFrom:   scale(c.NudgeFrom),
		NudgeEvery:  scale(c.NudgeEvery),
		CompactFrom: scale(c.CompactFrom),
		CompactSoon: scale(c.CompactSoon),
	}
}

// Level is the highest nudge at or below tokens: nudge_from, every
// nudge_every past it, compact_from and compact_soon; 0 below nudge_from
// or with nudge_from 0.
func Level(c config.ContextConfig, tokens int) int {
	if c.NudgeFrom <= 0 || tokens < c.NudgeFrom {
		return 0
	}
	level := c.NudgeFrom
	if c.NudgeEvery > 0 {
		level += (tokens - c.NudgeFrom) / c.NudgeEvery * c.NudgeEvery
	}
	for _, t := range []int{c.CompactFrom, c.CompactSoon} {
		if t >= c.NudgeFrom && t <= tokens {
			level = max(level, t)
		}
	}
	return level
}

// howToCompact tells any session (across Claude Code, Antigravity and Codex)
// how to run a compaction through bmesh, which formats the harness-specific
// messages itself.
const howToCompact = "To compact: update your state file (outside git/temp), then run `bmesh node context compact --state-file <path>`."

// afterCompact is what a session does first once it compacted: read its
// state file, then adjust its effort or thought level for what is next.
const afterCompact = "read your state file before going on, and adjust your effort or thought level if your harness supports it (high to design, medium for settled work)."

// Advice is what a session at level is told to do; "" below nudge_from.
// lead is that the session is a lead's (MarkLead): leads can compact at
// milestones or hand settled runs off to an executor.
func Advice(c config.ContextConfig, level int, lead bool) string {
	switch {
	case level <= 0:
		return ""
	case c.CompactSoon > 0 && level >= c.CompactSoon:
		return "Best to compact at next safe point. " + howToCompact
	case c.CompactFrom > 0 && level >= c.CompactFrom:
		if lead {
			return "Best to compact at next milestone (not mid-investigation), or hand the next run of settled work to an executor. " + howToCompact
		}
		return "Best to compact at next milestone, not mid-investigation; finish work about to end first. " + howToCompact
	}
	next := ""
	if c.NudgeEvery > 0 {
		next = " Next every " + K(c.NudgeEvery) + "."
	} else {
		ahead := 0
		for _, t := range []int{c.CompactFrom, c.CompactSoon} {
			if t > level && (ahead == 0 || t < ahead) {
				ahead = t
			}
		}
		if ahead > 0 {
			next = " Next: " + K(ahead) + "."
		}
	}
	if lead {
		return "Worth compacting only if earlier context is detached from the work ahead, or hand settled runs to an executor." + next + " " + howToCompact
	}
	return "Worth compacting only if earlier context is detached from the work ahead." + next + " " + howToCompact
}

// CompactMessages returns the message(s) a harness needs to compact and (when
// !pause) resume. Antigravity's `/compact <text>` compacts and continues in
// one turn while bare `/compact` stops; Codex's `/compact` takes no keep
// text and needs a second resume message; Claude Code takes `/compact [keep]`
// followed by a second resume message.
func CompactMessages(harness, stateFile, keep string, pause, isNode bool) []string {
	keep = strings.TrimSpace(keep)
	stateFile = strings.TrimSpace(stateFile)
	resume := "Continue the work in hand."
	if stateFile != "" {
		checkCmd := "bmesh status"
		if isNode {
			checkCmd = "bmesh node inbox"
		}
		resume = fmt.Sprintf("Read %s, run %s, and continue from its Next.", stateFile, checkCmd)
	}
	switch harness {
	case "antigravity":
		if pause {
			return []string{"/compact"}
		}
		parts := []string{"/compact"}
		if keep != "" {
			parts = append(parts, keep)
		}
		parts = append(parts, "Then: "+resume)
		return []string{strings.Join(parts, " ")}
	case "codex":
		if pause {
			return []string{"/compact"}
		}
		return []string{"/compact", resume}
	default:
		first := "/compact"
		if keep != "" {
			first += " " + keep
		}
		if pause {
			return []string{first}
		}
		return []string{first, resume}
	}
}

// K writes tokens in whole thousands, rounded down: 312456 is 312k.
func K(tokens int) string { return strconv.Itoa(tokens/1000) + "k" }

// FormatTokens writes tokens as `<N>k/<W>k` when window > 0, else `<N>k`.
func FormatTokens(tokens, window int) string {
	if window > 0 {
		return K(tokens) + "/" + K(window)
	}
	return K(tokens)
}

// keep is how long a session's nudge state outlives its last change.
const keep = 7 * 24 * time.Hour

// state is <state dir>/context/<session>, `<level> <tokens>[ lead]`: the
// level the session last heard, the context bmesh last read for it at or
// past nudge_from, and that it is a lead's (MarkLead).
type state struct {
	level, tokens int
	lead          bool
}

// readState reads p; a missing or unreadable file is the zero state, and
// one without the third word is not a lead's.
func readState(p string) state {
	var s state
	b, err := os.ReadFile(p)
	if err != nil {
		return s
	}
	var mark string
	fmt.Sscan(string(b), &s.level, &s.tokens, &mark)
	s.lead = mark == "lead"
	return s
}

// writeState writes s to p through a temp file and a rename.
func writeState(p string, s state) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	line := fmt.Sprintf("%d %d", s.level, s.tokens)
	if s.lead {
		line += " lead"
	}
	return writeAtomic(p, []byte(line+"\n"))
}

func lockContextDir(dir string) (func(), error) {
	d := filepath.Join(dir, "context")
	if err := os.MkdirAll(d, 0o755); err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(d, ".lock"))
}

// MarkLead marks session id's state, under state dir dir, as a lead's; a
// no-op when already marked.
func MarkLead(dir, id string) error {
	if !sessionID.MatchString(id) {
		return fmt.Errorf("session id %q isn't fit for a path", id)
	}
	unlock, err := lockContextDir(dir)
	if err != nil {
		return err
	}
	defer unlock()
	p := filepath.Join(dir, "context", id)
	s := readState(p)
	if s.lead {
		return nil
	}
	s.lead = true
	return writeState(p, s)
}

// IsLead is that session id's state, under state dir dir, is marked a
// lead's.
func IsLead(dir, id string) bool {
	return sessionID.MatchString(id) && readState(filepath.Join(dir, "context", id)).lead
}

// Pending is the result of checking a Reading against saved state without
// mutating it yet. Call Commit once any delivery succeeds.
type Pending struct {
	Line      string // nudge or compaction line owed, "" for none
	Compacted bool   // true when Line reports a compaction drop
	Level     int    // threshold level of this reading
	changed   bool
	id        string
	base      state // state seen when Check ran
	next      state
}

// Changed reports whether Commit would update the session's saved state.
func (p Pending) Changed() bool { return p.changed }

// Commit writes p's updated state to dir under the context lock and prunes
// stale session files. It re-reads the file under the lock so a concurrent
// MarkLead is never lost and a state that already moved past p.base (e.g. a
// CLI Heard or compaction reset while a daemon send was in flight) is never
// overwritten backward.
func (p Pending) Commit(dir string, now time.Time) error {
	if !p.changed {
		return nil
	}
	unlock, err := lockContextDir(dir)
	if err != nil {
		return err
	}
	defer unlock()
	return p.commitLocked(dir, now)
}

func (p Pending) commitLocked(dir string, now time.Time) error {
	d := filepath.Join(dir, "context")
	path := filepath.Join(d, p.id)
	cur := readState(path)
	mergedLead := cur.lead || p.next.lead
	var dst state
	if cur.level != p.base.level || cur.tokens != p.base.tokens {
		if mergedLead == cur.lead {
			return nil
		}
		dst = state{cur.level, cur.tokens, mergedLead}
	} else {
		dst = state{p.next.level, p.next.tokens, mergedLead}
	}
	if err := writeState(path, dst); err != nil {
		return err
	}
	prune(d, now)
	return nil
}

// checkState evaluates r against saved state last.
func checkState(c config.ContextConfig, r Reading, last state, sayCompaction bool) Pending {
	eff := Thresholds(c, r.Window)
	if eff.NudgeFrom <= 0 || !r.Main || !sessionID.MatchString(r.ID) {
		return Pending{}
	}
	cur := state{Level(eff, r.Tokens), r.Tokens, last.lead}
	if cur.level == 0 && last.level == 0 || cur == last {
		return Pending{}
	}
	out := Pending{Level: cur.level, changed: true, id: r.ID, base: last, next: cur}
	switch {
	case cur.level > last.level:
		out.Line = strings.TrimSpace("bmesh: this session's context is " + FormatTokens(r.Tokens, r.Window) + ". " + Advice(eff, cur.level, cur.lead))
	case cur.level < last.level && r.Tokens < last.tokens && sayCompaction:
		out.Line = "bmesh: this session compacted (" + K(last.tokens) + " -> " + K(r.Tokens) + "); " + afterCompact
		out.Compacted = true
	}
	return out
}

// Check evaluates r against dir's saved state without writing it. A level
// above the one it last heard is a nudge. A level below it on fewer tokens
// is a compaction (the harness's own included): when sayCompaction is true,
// Line says so once; when false (daemon delivery), state resets silently.
// A level below it on as many tokens or more is a [context] change, recorded
// silently. Nothing is said or recorded off the main thread or with
// nudge_from 0.
func Check(dir string, c config.ContextConfig, r Reading, sayCompaction bool) Pending {
	eff := Thresholds(c, r.Window)
	if eff.NudgeFrom <= 0 || !r.Main || !sessionID.MatchString(r.ID) {
		return Pending{}
	}
	last := readState(filepath.Join(dir, "context", r.ID))
	return checkState(c, r, last, sayCompaction)
}

// Heard records r for its session under the context lock and returns the line
// the session is owed, "" for none. A line bmesh can't record is never said,
// so a failing disk can't repeat it. dir is the state dir.
func Heard(dir string, c config.ContextConfig, r Reading, now time.Time) (line string, compacted bool) {
	eff := Thresholds(c, r.Window)
	if eff.NudgeFrom <= 0 || !r.Main || !sessionID.MatchString(r.ID) {
		return "", false
	}
	unlock, err := lockContextDir(dir)
	if err != nil {
		return "", false
	}
	defer unlock()
	last := readState(filepath.Join(dir, "context", r.ID))
	p := checkState(c, r, last, true)
	if !p.changed {
		return "", false
	}
	if p.commitLocked(dir, now) != nil {
		return "", false
	}
	return p.Line, p.Compacted
}

func writeAtomic(p string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), ".context-*")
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
	return os.Rename(tmp.Name(), p)
}

// prune removes the sessions in d unchanged for keep, leaving dotfiles
// (.lock and atomic-write temps) alone.
func prune(d string, now time.Time) {
	entries, _ := os.ReadDir(d)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > keep {
			os.Remove(filepath.Join(d, e.Name()))
		}
	}
}
