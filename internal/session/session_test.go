package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/config"
)

var defaults = config.ContextConfig{NudgeFrom: 250000, NudgeEvery: 50000, CompactFrom: 300000, CompactSoon: 400000}

// assistant is a transcript line of an assistant message whose context is
// tokens, split as Claude Code records it, its id msg_<tokens>, holding
// blocks (none: a Bash call, toolu_<tokens>, waiting on its result).
func assistant(tokens int, blocks ...string) string {
	if blocks == nil {
		blocks = []string{call("Bash", tokens)}
	}
	return fmt.Sprintf(`{"type":"assistant","isSidechain":false,"message":{"model":"claude-opus-5-5","id":"msg_%d","role":"assistant","content":[%s],"usage":{"input_tokens":2,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":300}}}`,
		tokens, strings.Join(blocks, ","), tokens/4, tokens-2-tokens/4)
}

// call is a tool_use block of tool, id toolu_<n>; result its tool_result line.
func call(tool string, n int) string {
	return fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":%q,"input":{}}`, n, tool)
}

func result(n int) string {
	return fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%d","content":"ok"}]}}`, n)
}

const thinking = `{"type":"thinking","thinking":"..."}`

// apiRequest is the line Claude Code writes as it sends a model call.
const apiRequest = `{"type":"api-request","sessionId":"s","querySource":"sdk"}`

// transcript writes lines as session id's transcript under a fake Claude
// config dir and returns a getenv naming both.
func transcript(t *testing.T, id string, lines ...string) func(string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "projects", "-home-someone-repo", id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return func(k string) string {
		return map[string]string{"CLAUDE_CODE_SESSION_ID": id, "CLAUDE_CONFIG_DIR": dir}[k]
	}
}

func TestMeasureReadsNewestMainThreadUsage(t *testing.T) {
	getenv := transcript(t, "ec03a02c-1",
		`{"type":"user","message":{"role":"user","content":"hi"}}`,
		assistant(100000),
		assistant(312456),
		`{"type":"assistant","isSidechain":true,"message":{"usage":{"input_tokens":5,"cache_read_input_tokens":900000}}}`,
		`{"type":"assistant","message":{"model":"<synthetic>","usage":{"input_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"the assistant said"}]}}`,
		`{"type":"attachment","attachment":{}}`)
	r, ok := Measure(getenv)
	if !ok || r.Tokens != 312456 || r.Harness != "claude" || r.ID != "ec03a02c-1" || r.Short() != "ec03a02c" || !r.Main {
		t.Fatalf("Measure = %+v, %v; want 312456 from claude session ec03a02c-1", r, ok)
	}
}

func TestMeasureSaysNothingItCantRead(t *testing.T) {
	for name, getenv := range map[string]func(string) string{
		"no session": func(string) string { return "" },
		"unknown session": func(k string) string {
			return map[string]string{"CLAUDE_CODE_SESSION_ID": "nope", "CLAUDE_CONFIG_DIR": t.TempDir()}[k]
		},
		"a path for an id":     transcript(t, "x", assistant(300000)),
		"no usage":             transcript(t, "s1", `{"type":"user","message":{}}`, `{"type":"assistant","message":{"content":[]}}`),
		"not json":             transcript(t, "s2", `garbage "assistant"`),
		"compacted since":      transcript(t, "s3", assistant(380000), `{"type":"system","subtype":"compact_boundary","content":"Conversation compacted"}`, apiRequest),
		"empty transcript":     transcript(t, "s4"),
		"only synthetic":       transcript(t, "s5", `{"type":"assistant","message":{"model":"<synthetic>","usage":{"input_tokens":0}}}`),
		"only a sidechain":     transcript(t, "s6", `{"type":"assistant","isSidechain":true,"message":{"usage":{"input_tokens":300000}}}`),
		"another session's id": transcript(t, "s7", assistant(300000)),
	} {
		env := getenv
		switch name {
		case "a path for an id":
			env = func(k string) string {
				if k == "CLAUDE_CODE_SESSION_ID" {
					return "../x"
				}
				return getenv(k)
			}
		case "another session's id":
			env = func(k string) string {
				if k == "CLAUDE_CODE_SESSION_ID" {
					return "s8"
				}
				return getenv(k)
			}
		}
		if r, ok := Measure(env); ok {
			t.Errorf("%s: Measure = %+v; want nothing", name, r)
		}
	}
}

// TestMeasureMainThread: a reading is the main thread's while it is in a
// tool call of its own: a Bash call waiting on its result and no Agent
// call waiting, or a model call in flight whose message isn't written yet.
// A subagent runs while its parent's Agent call waits, and a background
// one while its parent is idle: neither is main.
func TestMeasureMainThread(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		main  bool
	}{
		{"a Bash call waiting", []string{assistant(300000)}, true},
		{"a Bash call over two lines", []string{assistant(300000, thinking), assistant(300000)}, true},
		{"a model call in flight", []string{assistant(300000), result(300000), apiRequest}, true},
		{"a new turn in flight", []string{assistant(300000, `{"type":"text","text":"done"}`), `{"type":"user","message":{"role":"user","content":"next"}}`, apiRequest}, true},
		{"an Agent call waiting", []string{assistant(300000, call("Agent", 1))}, false},
		{"a Task call waiting", []string{assistant(300000, call("Task", 1))}, false},
		{"a Bash and an Agent call waiting", []string{assistant(300000, call("Agent", 1)), assistant(300000, call("Bash", 2))}, false},
		{"an Agent call answered, a Bash call waiting", []string{assistant(300000, call("Agent", 1)), assistant(300000, call("Bash", 2)), result(1)}, true},
		{"every call answered: idle", []string{assistant(300000), result(300000)}, false},
		{"a reply: idle", []string{assistant(300000, `{"type":"text","text":"done"}`)}, false},
		{"a model call before the message", []string{apiRequest, assistant(300000, call("Agent", 1))}, false},
	} {
		r, ok := Measure(transcript(t, "m", tc.lines...))
		if !ok || r.Tokens != 300000 || r.Main != tc.main {
			t.Errorf("%s: Measure = %+v, %v; want 300000, main %v", tc.name, r, ok, tc.main)
		}
	}
}

func TestMeasureAfterCompactionReadsTheNewContext(t *testing.T) {
	getenv := transcript(t, "c1", assistant(410000), `{"type":"system","subtype":"compact_boundary"}`, assistant(42000))
	if r, ok := Measure(getenv); !ok || r.Tokens != 42000 {
		t.Fatalf("Measure = %+v, %v; want 42000", r, ok)
	}
}

func TestMeasureReadsALargeTranscriptsTail(t *testing.T) {
	// The newest usage sits behind a tool result past the first window, in
	// a transcript bigger than the widest: the reader widens to find it and
	// never reads the start, where an older usage is.
	big := strings.Repeat("x", 3<<20)
	lines := []string{assistant(111000)}
	for range 6 {
		lines = append(lines, `{"type":"user","message":{"content":"`+big+`"}}`)
	}
	lines = append(lines, assistant(333000), `{"type":"user","message":{"content":"`+big+`"}}`)
	getenv := transcript(t, "big", lines...)
	if r, ok := Measure(getenv); !ok || r.Tokens != 333000 {
		t.Fatalf("Measure = %+v, %v; want 333000", r, ok)
	}
	// Nothing in the widest window: nothing, never the old usage.
	lines = []string{assistant(111000)}
	for range 7 {
		lines = append(lines, `{"type":"user","message":{"content":"`+big+`"}}`)
	}
	if r, ok := Measure(transcript(t, "old", lines...)); ok {
		t.Fatalf("Measure = %+v; want nothing past %d bytes", r, tailMax)
	}
}

func TestHeardSaysEachCrossingOnceInOrder(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	r := Reading{Harness: "claude", ID: "s", Main: true}
	var said []string
	for _, n := range []int{100000, 249999, 250000, 260000, 299000, 304000, 310000, 351000, 352000, 404000, 420000, 455000} {
		r.Tokens = n
		if l, _ := Heard(dir, defaults, r, now); l != "" {
			said = append(said, l)
		}
	}
	want := []string{
		"bmesh: this session's context is 250k. You'll hear again every 50k.",
		"bmesh: this session's context is 304k. Compact at your next milestone, never while exploring or investigating; about to finish the work in hand, finish it first. " + howToCompact,
		"bmesh: this session's context is 351k. Compact at your next milestone, never while exploring or investigating; about to finish the work in hand, finish it first. " + howToCompact,
		"bmesh: this session's context is 404k. Compact at the next safe point. " + howToCompact,
		"bmesh: this session's context is 455k. Compact at the next safe point. " + howToCompact,
	}
	if strings.Join(said, "\n") != strings.Join(want, "\n") {
		t.Fatalf("said:\n%s\nwant:\n%s", strings.Join(said, "\n"), strings.Join(want, "\n"))
	}
}

func TestHeardJumpSaysTheHighestOnce(t *testing.T) {
	dir := t.TempDir()
	r := Reading{Harness: "claude", ID: "s", Tokens: 420000, Main: true}
	if l, _ := Heard(dir, defaults, r, time.Now()); !strings.Contains(l, "420k. Compact at the next safe point") {
		t.Fatalf("Heard = %q", l)
	}
	if l, _ := Heard(dir, defaults, r, time.Now()); l != "" {
		t.Fatalf("again: %q; want nothing", l)
	}
}

func TestHeardDropSaysCompactedOnceAndResets(t *testing.T) {
	dir := t.TempDir()
	r := Reading{Harness: "claude", ID: "s", Tokens: 405000, Main: true}
	Heard(dir, defaults, r, time.Now())
	r.Tokens = 412345 // the last context bmesh read before the compaction
	if l, _ := Heard(dir, defaults, r, time.Now()); l != "" {
		t.Fatalf("412k: %q; want nothing", l)
	}
	r.Tokens = 38000
	if l, compacted := Heard(dir, defaults, r, time.Now()); !compacted || l != "bmesh: this session compacted (412k -> 38k); "+afterCompact {
		t.Fatalf("drop: %q, %v", l, compacted)
	}
	if l, _ := Heard(dir, defaults, r, time.Now()); l != "" {
		t.Fatalf("again after the drop: %q; want nothing", l)
	}
	r.Tokens = 251000
	if l, _ := Heard(dir, defaults, r, time.Now()); !strings.HasPrefix(l, "bmesh: this session's context is 251k.") {
		t.Fatalf("after the drop: %q; want the 250k nudge again", l)
	}
	// A drop to a lower nudge says it compacted, and the crossings past it
	// are said again.
	r.Tokens = 405000
	Heard(dir, defaults, r, time.Now())
	r.Tokens = 310000
	if l, compacted := Heard(dir, defaults, r, time.Now()); !compacted || !strings.Contains(l, "(405k -> 310k)") {
		t.Fatalf("drop to 310k: %q", l)
	}
	r.Tokens = 352000
	if l, _ := Heard(dir, defaults, r, time.Now()); !strings.Contains(l, "352k") {
		t.Fatalf("after the drop to 310k: %q; want 350k said again", l)
	}
}

func TestHeardOffTheMainThreadSaysAndRecordsNothing(t *testing.T) {
	dir := t.TempDir()
	r := Reading{Harness: "claude", ID: "s", Tokens: 304000}
	if l, _ := Heard(dir, defaults, r, time.Now()); l != "" {
		t.Fatalf("off the main thread: %q", l)
	}
	if _, err := os.Stat(filepath.Join(dir, "context", "s")); !os.IsNotExist(err) {
		t.Fatalf("off the main thread wrote state: %v", err)
	}
	r.Main = true
	if l, _ := Heard(dir, defaults, r, time.Now()); !strings.Contains(l, "304k") {
		t.Fatalf("the main thread still hears it: %q", l)
	}
}

func TestHeardSessionsApartAndOff(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"a", "b"} {
		if l, _ := Heard(dir, defaults, Reading{Harness: "claude", ID: id, Tokens: 260000, Main: true}, time.Now()); l == "" {
			t.Fatalf("%s doesn't hear its own crossing", id)
		}
	}
	off := defaults
	off.NudgeFrom = 0
	if l, _ := Heard(dir, off, Reading{ID: "c", Tokens: 900000, Main: true}, time.Now()); l != "" {
		t.Fatalf("nudge_from = 0: %q; want nothing", l)
	}
	if _, err := os.Stat(filepath.Join(dir, "context", "c")); !os.IsNotExist(err) {
		t.Fatalf("nudge_from = 0 wrote state: %v", err)
	}
}

func TestHeardPrunesWeekOldSessions(t *testing.T) {
	dir := t.TempDir()
	Heard(dir, defaults, Reading{ID: "old", Tokens: 260000, Main: true}, time.Now())
	old := filepath.Join(dir, "context", "old")
	week := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(old, week, week); err != nil {
		t.Fatal(err)
	}
	Heard(dir, defaults, Reading{ID: "new", Tokens: 260000, Main: true}, time.Now())
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("a session unchanged 8 days is kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "context", "new")); err != nil {
		t.Fatal(err)
	}
}

func TestLevelAndAdvice(t *testing.T) {
	for _, tc := range []struct {
		c      config.ContextConfig
		tokens int
		level  int
		advice string
	}{
		{defaults, 249999, 0, ""},
		{defaults, 299999, 250000, "You'll hear again every 50k."},
		{defaults, 300000, 300000, "Compact at your next milestone, never while exploring or investigating; about to finish the work in hand, finish it first. " + howToCompact},
		{defaults, 999999, 950000, "Compact at the next safe point. " + howToCompact},
		{config.ContextConfig{NudgeFrom: 250000, CompactFrom: 320000}, 330000, 320000, "Compact at your next milestone, never while exploring or investigating; about to finish the work in hand, finish it first. " + howToCompact},
		{config.ContextConfig{NudgeFrom: 250000, CompactFrom: 320000}, 300000, 250000, "You'll hear again at 320k."},
		{config.ContextConfig{NudgeFrom: 250000, NudgeEvery: 50000, CompactFrom: 320000}, 325000, 320000, "Compact at your next milestone, never while exploring or investigating; about to finish the work in hand, finish it first. " + howToCompact},
		{config.ContextConfig{NudgeFrom: 250000}, 900000, 250000, ""},
	} {
		level := Level(tc.c, tc.tokens)
		if level != tc.level || Advice(tc.c, level, false, "claude") != tc.advice {
			t.Errorf("%+v at %d: level %d, %q; want %d, %q", tc.c, tc.tokens, level, Advice(tc.c, level, false, "claude"), tc.level, tc.advice)
		}
	}
}

func TestHeardConfigChangeIsNoCompaction(t *testing.T) {
	dir := t.TempDir()
	r := Reading{Harness: "claude", ID: "s", Tokens: 358000, Main: true}
	Heard(dir, defaults, r, time.Now())
	raised := defaults
	raised.NudgeFrom = 400000
	r.Tokens = 360000
	if l, compacted := Heard(dir, raised, r, time.Now()); l != "" || compacted {
		t.Fatalf("nudge_from raised past the context: %q, %v; want nothing", l, compacted)
	}
	r.Tokens = 401000
	if l, _ := Heard(dir, raised, r, time.Now()); !strings.Contains(l, "401k") {
		t.Fatalf("the raised nudge: %q", l)
	}
}

func TestALeadsMarkOutlivesCompactionAndLevels(t *testing.T) {
	dir := t.TempDir()
	if IsLead(dir, "l") {
		t.Fatal("unmarked session reads as a lead's")
	}
	for range 2 {
		if err := MarkLead(dir, "l"); err != nil {
			t.Fatal(err)
		}
	}
	r := Reading{Harness: "claude", ID: "l", Tokens: 260000, Main: true}
	if l, _ := Heard(dir, defaults, r, time.Now()); l != "bmesh: this session's context is 260k. You'll hear again every 50k." {
		t.Fatalf("below compact_from: %q", l)
	}
	r.Tokens = 304000
	if l, _ := Heard(dir, defaults, r, time.Now()); l != "bmesh: this session's context is 304k. "+leadAdvice {
		t.Fatalf("from compact_from: %q", l)
	}
	r.Tokens = 38000
	if _, compacted := Heard(dir, defaults, r, time.Now()); !compacted || !IsLead(dir, "l") {
		t.Fatalf("compaction: compacted %v, lead %v", compacted, IsLead(dir, "l"))
	}
	r.Tokens = 412000
	if l, _ := Heard(dir, defaults, r, time.Now()); l != "bmesh: this session's context is 412k. "+leadAdvice {
		t.Fatalf("from compact_soon after a compaction: %q", l)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "context", "l")); string(b) != "400000 412000 lead\n" {
		t.Fatalf("state file = %q", b)
	}
	if err := MarkLead(dir, "../x"); err == nil {
		t.Fatal("a path-unfit id was marked")
	}
}

// agyPlanner is an Antigravity PLANNER_RESPONSE line whose context is
// tokens (split into input_tokens + cache_read_tokens) with tool calls
// (none: one run_command waiting on its GENERIC step).
func agyPlanner(tokens int, tools ...string) string {
	if tools == nil {
		tools = []string{"run_command"}
	}
	var calls []string
	for _, name := range tools {
		calls = append(calls, fmt.Sprintf(`{"name":%q,"args":{}}`, name))
	}
	in := min(tokens, 2000)
	cr := tokens - in
	return fmt.Sprintf(`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-29T05:30:00Z","model":"gemini-4-neon-high","input_tokens":%d,"cache_read_tokens":%d,"output_tokens":500,"tool_calls":[%s]}`,
		in, cr, strings.Join(calls, ","))
}

const (
	agyUserInput  = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"hi"}`
	agyGeneric    = `{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","content":"ok"}`
	agySubagent   = `{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] timestamp=2026-11-29T05:32:39Z sender=parent-1234 priority=MESSAGE_PRIORITY_HIGH content=probe"}`
	agyCheckpoint = `{"step_index":9,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE"}`
)

// agyTranscript writes lines as Antigravity conversation id's transcript
// under a fake app data dir and returns a getenv naming both.
func agyTranscript(t *testing.T, id string, lines ...string) func(string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "brain", id, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return func(k string) string {
		return map[string]string{"ANTIGRAVITY_CONVERSATION_ID": id, "ANTIGRAVITY_APP_DATA_DIR": dir}[k]
	}
}

func TestMeasureAgyReadsNewestMainThreadUsage(t *testing.T) {
	getenv := agyTranscript(t, "c1b8ea49-26d5",
		agyUserInput,
		agyPlanner(100000),
		agyGeneric,
		agyPlanner(312456, "read_file", "run_command"),
		agyGeneric, // read_file finished; run_command still running
	)
	r, ok := Measure(getenv)
	if !ok || r.Tokens != 312456 || r.Harness != "antigravity" || r.ID != "c1b8ea49-26d5" || r.Short() != "c1b8ea49" || !r.Main {
		t.Fatalf("Measure = %+v, %v; want 312456 from antigravity session c1b8ea49-26d5", r, ok)
	}
}

func TestMeasureAgySaysNothingItCantRead(t *testing.T) {
	for name, getenv := range map[string]func(string) string{
		"unknown session": func(k string) string {
			return map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "nope", "ANTIGRAVITY_APP_DATA_DIR": t.TempDir()}[k]
		},
		"path for id":     agyTranscript(t, "x", agyUserInput, agyPlanner(300000)),
		"no planner":      agyTranscript(t, "a1", agyUserInput, agyGeneric),
		"zero tokens":     agyTranscript(t, "a2", agyUserInput, `{"type":"PLANNER_RESPONSE","input_tokens":0,"cache_read_tokens":0}`),
		"not json":        agyTranscript(t, "a3", `garbage "PLANNER_RESPONSE"`),
		"empty":           agyTranscript(t, "a4"),
		"checkpointed":    agyTranscript(t, "a5", agyUserInput, agyPlanner(380000), agyCheckpoint),
		"compacted step":  agyTranscript(t, "a6", agyUserInput, agyPlanner(380000), `{"type":"CONTEXT_COMPACTION"}`),
		"another session": agyTranscript(t, "a7", agyUserInput, agyPlanner(300000)),
	} {
		env := getenv
		switch name {
		case "path for id":
			env = func(k string) string {
				if k == "ANTIGRAVITY_CONVERSATION_ID" {
					return "../x"
				}
				return getenv(k)
			}
		case "another session":
			env = func(k string) string {
				if k == "ANTIGRAVITY_CONVERSATION_ID" {
					return "a8"
				}
				return getenv(k)
			}
		}
		if r, ok := Measure(env); ok {
			t.Errorf("%s: Measure = %+v; want nothing", name, r)
		}
	}
}

func TestMeasureAgyMainThread(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		main  bool
	}{
		{"run_command waiting", []string{agyUserInput, agyPlanner(300000)}, true},
		{"parallel read_file done, run_command waiting", []string{agyUserInput, agyPlanner(300000, "read_file", "run_command"), agyGeneric}, true},
		{"all tool calls answered: idle", []string{agyUserInput, agyPlanner(300000), agyGeneric}, false},
		{"only read_file waiting: not run_command", []string{agyUserInput, agyPlanner(300000, "read_file")}, false},
		{"plain reply: idle", []string{agyUserInput, agyPlanner(300000, []string{}...)}, false},
		{"new user turn after planner", []string{agyUserInput, agyPlanner(300000), agyUserInput}, false},
		{"invoked subagent conversation", []string{`{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"hook"}`, agySubagent, agyPlanner(300000)}, false},
		{"invoked subagent with large brief", []string{`{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"hook"}`, `{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] timestamp=2026-11-29T05:32:39Z sender=parent-1234 content=` + strings.Repeat("x", headMax+1024) + `"}`, agyPlanner(300000)}, false},
	} {
		r, ok := Measure(agyTranscript(t, "am", tc.lines...))
		if !ok || r.Tokens != 300000 || r.Main != tc.main {
			t.Errorf("%s: Measure = %+v, %v; want 300000, main %v", tc.name, r, ok, tc.main)
		}
	}
}

func TestMeasureAgyAfterCompactionReadsNewContext(t *testing.T) {
	getenv := agyTranscript(t, "ac1", agyUserInput, agyPlanner(410000), agyCheckpoint, agyPlanner(42000))
	if r, ok := Measure(getenv); !ok || r.Tokens != 42000 || !r.Main {
		t.Fatalf("Measure = %+v, %v; want 42000 main", r, ok)
	}
}

func TestMeasureAgyReadsLargeTranscriptsTail(t *testing.T) {
	big := strings.Repeat("x", 3<<20)
	lines := []string{agyUserInput, agyPlanner(111000)}
	for range 6 {
		lines = append(lines, `{"type":"GENERIC","content":"`+big+`"}`)
	}
	lines = append(lines, agyPlanner(333000, "read_file", "run_command"), `{"type":"GENERIC","content":"`+big+`"}`)
	if r, ok := Measure(agyTranscript(t, "abig", lines...)); !ok || r.Tokens != 333000 || !r.Main {
		t.Fatalf("Measure = %+v, %v; want 333000 main", r, ok)
	}
	lines = []string{agyUserInput, agyPlanner(111000)}
	for range 7 {
		lines = append(lines, `{"type":"GENERIC","content":"`+big+`"}`)
	}
	if r, ok := Measure(agyTranscript(t, "aold", lines...)); ok {
		t.Fatalf("Measure = %+v; want nothing past %d bytes", r, tailMax)
	}
}

func TestMeasureAgyFallbackToGeminiHome(t *testing.T) {
	gHome := t.TempDir()
	id := "fb-1234"
	p := filepath.Join(gHome, "antigravity-acp", "brain", id, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(agyUserInput+"\n"+agyPlanner(265000)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		return map[string]string{"ANTIGRAVITY_CONVERSATION_ID": id, "GEMINI_HOME": gHome}[k]
	}
	if r, ok := Measure(getenv); !ok || r.Harness != "antigravity" || r.Tokens != 265000 || !r.Main {
		t.Fatalf("Measure = %+v, %v; want 265000 antigravity", r, ok)
	}
}

func TestMeasurePrefersNewerWhenBothHarnessesSet(t *testing.T) {
	cDir := t.TempDir()
	cPath := filepath.Join(cDir, "projects", "-repo", "cid.jsonl")
	if err := os.MkdirAll(filepath.Dir(cPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cPath, []byte(assistant(210000)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(cPath, old, old); err != nil {
		t.Fatal(err)
	}

	aDir := t.TempDir()
	aPath := filepath.Join(aDir, "brain", "aid", ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(aPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aPath, []byte(agyUserInput+"\n"+agyPlanner(320000)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	getenv := func(k string) string {
		return map[string]string{
			"CLAUDE_CODE_SESSION_ID":      "cid",
			"CLAUDE_CONFIG_DIR":           cDir,
			"ANTIGRAVITY_CONVERSATION_ID": "aid",
			"ANTIGRAVITY_APP_DATA_DIR":    aDir,
		}[k]
	}
	r, ok := Measure(getenv)
	if !ok || r.Harness != "antigravity" || r.ID != "aid" || r.Tokens != 320000 {
		t.Fatalf("Measure = %+v, %v; want newer antigravity reading", r, ok)
	}
}

func TestAdviceByHarness(t *testing.T) {
	if got := Advice(defaults, 300000, false, "antigravity"); !strings.Contains(got, howToCompactAgy) || strings.Contains(got, "and `Resume:") {
		t.Fatalf("antigravity advice = %q; want one-message compact-and-continue instruction", got)
	}
	if got := Advice(defaults, 400000, false, "claude"); !strings.Contains(got, howToCompact) || strings.Contains(got, "mesh-status") {
		t.Fatalf("claude advice = %q; want claude two-message instruction using bmesh status", got)
	}
	if got := Advice(defaults, 400000, true, "antigravity"); got != leadAdvice {
		t.Fatalf("antigravity lead advice = %q; want %q", got, leadAdvice)
	}
}
