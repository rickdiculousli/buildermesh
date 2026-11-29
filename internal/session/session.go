// Package session measures the context of the agent session a bmesh
// command runs in, from what its harness records, and keeps which nudge
// the session last heard (094). A harness bmesh can't read, or a record it
// doesn't recognise, measures nothing: the reader is silent, never wrong.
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

// Reading is a session's context as its harness last recorded it.
type Reading struct {
	Harness string // "claude" or "antigravity"
	ID      string // the harness's session id
	Tokens  int    // the newest model call's input: the context it read
	// Main is that the command runs on the session's own thread, not a
	// subagent's: only then is the session told anything or its state
	// changed.
	Main bool
}

// Short is the session id's first eight characters, as `bmesh context`
// prints it.
func (r Reading) Short() string { return r.ID[:min(8, len(r.ID))] }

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

// Measure reads the context of the session this process runs in: Claude
// Code's (CLAUDE_CODE_SESSION_ID) or Antigravity's
// (ANTIGRAVITY_CONVERSATION_ID). getenv is os.Getenv. False when no
// harness names a session it can read.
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
		if path, mod, ok := claudeTranscriptMod(getenv, id); ok {
			if t, ok := claudeTail(path); ok {
				consider(Reading{Harness: "claude", ID: id, Tokens: t.tokens, Main: t.main}, mod)
			}
		}
	}
	if id, ok := agyID(getenv); ok {
		if path, mod, ok := agyTranscriptMod(getenv, id); ok {
			if t, ok := agyTail(path); ok {
				consider(Reading{Harness: "antigravity", ID: id, Tokens: t.tokens, Main: t.main}, mod)
			}
		}
	}
	return best, found
}

// claudeTranscriptMod is <dir>/projects/*/<id>.jsonl and its ModTime,
// the newest when two project dirs hold one.
func claudeTranscriptMod(getenv func(string) string, id string) (string, time.Time, bool) {
	dir, ok := ClaudeDir(getenv)
	if !sessionID.MatchString(id) || !ok {
		return "", time.Time{}, false
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "projects", "*", id+".jsonl"))
	return newestFile(matches)
}

// agyTranscriptMod is Antigravity conversation id's transcript.jsonl and
// its ModTime, under ANTIGRAVITY_APP_DATA_DIR when set, else GEMINI_HOME
// or the default Antigravity locations under $HOME.
func agyTranscriptMod(getenv func(string) string, id string) (string, time.Time, bool) {
	if !sessionID.MatchString(id) {
		return "", time.Time{}, false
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

func newestFile(paths []string) (string, time.Time, bool) {
	var best string
	var at time.Time
	for _, m := range paths {
		if st, err := os.Stat(m); err == nil && st.Mode().IsRegular() && (best == "" || st.ModTime().After(at)) {
			best, at = m, st.ModTime()
		}
	}
	return best, at, best != ""
}

// Tail windows: the reader starts with the last tailFirst bytes and widens
// fourfold while it finds nothing, up to tailMax; never the whole of a
// long transcript.
const (
	tailFirst = 64 << 10
	tailMax   = 16 << 20
	headMax   = 32 << 10
)

// tail is what the end of a transcript says.
type tail struct {
	tokens int  // the newest assistant message's context
	main   bool // the session's own thread is in a tool call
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

// howToCompact is how a Claude Code session compacts, said with the advice
// to (100): the state file, then the two queued messages (the /compact alone
// when the operator asked for a pause), and its effort left alone until the
// compaction has run, since a change before it rereads the whole long
// context with a cache miss.
const howToCompact = "To compact: update your state file (the plan, the order, the ids in flight, what's next, open questions, lessons; in the repo's gitignored scratch dir or elsewhere that outlives the session, never a temp dir or a commit); then, where your harness lets a session queue into its own thread (T3 Code's t3_thread_send, mode queue), queue in one step `/compact <what to keep, naming the state file>` and `Resume: read <state file>, run bmesh status, and carry on from its Next.`, or the /compact alone when the operator asked you to pause; elsewhere ask the operator to type /compact, then to resume you. Leave your effort as it is until the compaction has run."

// howToCompactAgy is how an Antigravity session compacts: Antigravity's
// `/compact <message>` summarizes and continues in the same turn, while bare
// `/compact` compacts and stops.
const howToCompactAgy = "To compact: update your state file (the plan, the order, the ids in flight, what's next, open questions, lessons; in the repo's gitignored scratch dir or elsewhere that outlives the session, never a temp dir or a commit); then, where your harness lets a session queue into its own thread (T3 Code's t3_thread_send, mode queue), queue `/compact <what to keep, naming the state file>. Read <state file>, run bmesh status, and carry on from its Next.` (which compacts and continues in one turn), or bare `/compact` when the operator asked you to pause; elsewhere ask the operator to run `/compact` with that resume instruction. Leave your effort as it is until the compaction has run."

func compactHow(harness string) string {
	if harness == "antigravity" {
		return howToCompactAgy
	}
	return howToCompact
}

// afterCompact is what a session does first once it compacted: read its
// state file, then set its effort for what is next.
const afterCompact = "read your state file before going on, and set your effort for the work ahead now, where your harness lets a session set its own (T3 Code's t3_thread_configure): high to design, medium to run settled work."

// leadAdvice is what a lead's session is told from compact_from (111): its
// skill hands work off rather than compacting.
const leadAdvice = "A lead never compacts: hand your next run of settled work to an executor, and retire at done."

// Advice is what a session at level is told to do; "" below nudge_from.
// lead is that the session is a lead's (MarkLead); harness selects
// harness-specific compact instructions ("antigravity" vs default Claude).
func Advice(c config.ContextConfig, level int, lead bool, harness string) string {
	switch {
	case level <= 0:
		return ""
	case lead && (c.CompactFrom > 0 && level >= c.CompactFrom || c.CompactSoon > 0 && level >= c.CompactSoon):
		return leadAdvice
	case c.CompactSoon > 0 && level >= c.CompactSoon:
		return "Compact at the next safe point. " + compactHow(harness)
	case c.CompactFrom > 0 && level >= c.CompactFrom:
		return "Compact at your next milestone, never while exploring or investigating; about to finish the work in hand, finish it first. " + compactHow(harness)
	case c.NudgeEvery > 0:
		return "You'll hear again every " + K(c.NudgeEvery) + "."
	}
	for _, t := range []int{c.CompactFrom, c.CompactSoon} {
		if t > level {
			return "You'll hear again at " + K(t) + "."
		}
	}
	return ""
}

// K writes tokens in whole thousands, rounded down: 312456 is 312k.
func K(tokens int) string { return strconv.Itoa(tokens/1000) + "k" }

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

// MarkLead marks session id's state, under state dir dir, as a lead's, so
// its advice from compact_from is to hand off (111); a no-op when marked.
func MarkLead(dir, id string) error {
	if !sessionID.MatchString(id) {
		return fmt.Errorf("session id %q isn't fit for a path", id)
	}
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

// Heard records r for its session and returns the line the session is
// owed, "" for none. A level above the one it last heard is a nudge. A
// level below it on fewer tokens is a compaction (the harness's own
// included): the line says so, once, and the levels are said again as the
// context grows back. A level below it on as many tokens or more is a
// [context] changed since, recorded silently.
// Nothing is said or recorded for a reading off the session's own thread,
// or with nudge_from 0; a line bmesh can't record is never said, so a
// failing disk can't repeat it. dir is the state dir.
func Heard(dir string, c config.ContextConfig, r Reading, now time.Time) (line string, compacted bool) {
	if c.NudgeFrom <= 0 || !r.Main {
		return "", false
	}
	d := filepath.Join(dir, "context")
	p := filepath.Join(d, r.ID)
	last := readState(p)
	cur := state{Level(c, r.Tokens), r.Tokens, last.lead}
	if cur.level == 0 && last.level == 0 || cur == last {
		return "", false
	}
	if writeState(p, cur) != nil {
		return "", false
	}
	prune(d, now)
	switch {
	case cur.level > last.level:
		return strings.TrimSpace("bmesh: this session's context is " + K(r.Tokens) + ". " + Advice(c, cur.level, cur.lead, r.Harness)), false
	case cur.level < last.level && r.Tokens < last.tokens:
		return "bmesh: this session compacted (" + K(last.tokens) + " -> " + K(r.Tokens) + "); " + afterCompact, true
	}
	return "", false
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

// prune removes the sessions in d unchanged for keep.
func prune(d string, now time.Time) {
	entries, _ := os.ReadDir(d)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > keep {
			os.Remove(filepath.Join(d, e.Name()))
		}
	}
}
