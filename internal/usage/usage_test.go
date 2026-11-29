package usage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/testutil"
)

const (
	coordID = "c0ffee00-1111-4111-8111-000000000001"
	leadID  = "1eadbeef-2222-4222-8222-000000000002"
	namedID = "5e551011-3333-4333-8333-000000000003"
	jobID   = "4007e000-4444-4444-8444-000000000004"
)

var day = time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)

// sink is a fake hub: the rows it was given, as box k16.
type sink struct {
	mu   sync.Mutex
	rows []store.Usage
}

func (s *sink) AddUsage(_ context.Context, u store.Usage) (store.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u.Box = "k16"
	s.rows = append(s.rows, u)
	return u, nil
}

// box is a fake box: a hub, a repo with a lead's worktree, a routine
// checkout and a Claude Code config dir holding the testdata transcripts.
type box struct {
	t                         *testing.T
	ctx                       context.Context
	hub                       *sink
	nodes                     []Node
	nodesErr                  error
	env                       Env
	work, wt, checkouts, root string
}

func at(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func newBox(t *testing.T) *box {
	t.Helper()
	b := &box{t: t, ctx: context.Background(), hub: &sink{}, work: t.TempDir(), checkouts: t.TempDir(), root: t.TempDir()}
	testutil.Git(t, b.work, "init", "-q", "-b", "main")
	testutil.CommitFiles(t, b.work, map[string]string{".gitignore": "cache/\n", "main.go": "package main\n"})
	os.MkdirAll(filepath.Join(b.work, "cache"), 0o755)
	os.MkdirAll(filepath.Join(b.work, "docs", "proposals"), 0o755)
	b.wt = filepath.Join(t.TempDir(), "app-1")
	testutil.Git(t, b.work, "worktree", "add", "-q", "-b", "app-1", b.wt)
	os.MkdirAll(filepath.Join(b.checkouts, "app", "routine.review.opus-5-5-1"), 0o755)
	b.env = Env{Hub: b.hub, Host: "k16", Claude: b.root, StateDir: t.TempDir(), Checkouts: b.checkouts,
		Nodes: func(context.Context) ([]Node, error) { return b.nodes, b.nodesErr },
		Repos: map[string]string{"app": b.work}, Now: func() time.Time { return day.Add(12 * time.Hour) }}
	b.nodes = []Node{
		{Path: "app-1", Role: "lead", Repo: "app", Worktree: b.wt, StartedAt: at("2026-10-24T10:59:00Z")},
		{Path: "app-1.part", Role: "executor", Repo: "app", StartedAt: at("2026-10-24T10:59:30Z")},
		{Path: "app-2", Role: "lead", Repo: "app", Session: namedID, StartedAt: at("2026-10-24T08:00:00Z")},
	}
	return b
}

func (b *box) rows() int {
	b.hub.mu.Lock()
	defer b.hub.mu.Unlock()
	return len(b.hub.rows)
}

func (b *box) read(agent string) []Agent {
	b.hub.mu.Lock()
	defer b.hub.mu.Unlock()
	return Summarize(b.hub.rows, Filter{Agent: agent})
}

// install copies testdata file name to <root>/projects/<rel>, its
// placeholders filled, written an hour before the box's now.
func (b *box) install(name, rel string) string {
	b.t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		b.t.Fatal(err)
	}
	s := strings.NewReplacer("$WORK", b.work, "$WT", b.wt, "$CHECKOUTS", b.checkouts).Replace(string(data))
	p := filepath.Join(b.root, "projects", rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		b.t.Fatal(err)
	}
	b.age(p)
	if meta, err := os.ReadFile(filepath.Join("testdata", strings.TrimSuffix(name, ".jsonl")+".meta.json")); err == nil {
		os.WriteFile(strings.TrimSuffix(p, ".jsonl")+".meta.json", meta, 0o644)
	}
	return p
}

// age dates p an hour before the box's now: a file at rest.
func (b *box) age(p string) {
	at := b.env.Now().Add(-time.Hour)
	if err := os.Chtimes(p, at, at); err != nil {
		b.t.Fatal(err)
	}
}

func (b *box) all() {
	b.install("coordinator.jsonl", "-work/"+coordID+".jsonl")
	b.install("coordinator-sub.jsonl", "-work/"+coordID+"/subagents/agent-aexplore1.jsonl")
	b.install("lead.jsonl", "-wt/"+leadID+".jsonl")
	b.install("executor-sub.jsonl", "-wt/"+leadID+"/subagents/agent-aexec1.jsonl")
	b.install("lead-sub.jsonl", "-wt/"+leadID+"/subagents/agent-areview1.jsonl")
	b.install("named.jsonl", "-gone/"+namedID+".jsonl")
	b.install("routine.jsonl", "-routine/"+jobID+".jsonl")
}

func (b *box) pass() {
	b.t.Helper()
	if err := Pass(b.ctx, b.env); err != nil {
		b.t.Fatal(err)
	}
}

func agentOf(t *testing.T, agents []Agent, name string) Agent {
	t.Helper()
	for _, a := range agents {
		if a.Agent == name {
			return a
		}
	}
	t.Fatalf("no agent %s in %+v", name, agents)
	return Agent{}
}

func TestEachMatchRule(t *testing.T) {
	b := newBox(t)
	b.all()
	b.pass()
	rep := b.read("")
	want := map[string]struct {
		role, repo string
		read       int64
	}{
		"session.k16." + coordID:        {Coordinator, "app", 1502 + 1703 + 1804 + 1855 + 1202 + 1302 + 1462 + 1572 + 1682 + 4003 + 4103},
		"app-1":                         {"lead", "app", 20005 + 20305 + 7003}, // its review subagent folded in
		"app-1.part":                    {"executor", "app", 9003},             // an executor's subagent file is the executor
		"app-2":                         {"lead", "app", 3002},                 // its started named the session
		"routine.review.k16-opus-5-5-1": {"routine", "app", 5002},              // a routine instance's checkout
	}
	if len(rep) != len(want) {
		t.Fatalf("agents %+v, want %d", rep, len(want))
	}
	for name, w := range want {
		a := agentOf(t, rep, name)
		if a.Role != w.role || a.Repo != w.repo || a.Read() != w.read || a.Box != "k16" {
			t.Errorf("%s: role %s repo %s read %d box %s, want %s %s %d", name, a.Role, a.Repo, a.Read(), a.Box, w.role, w.repo, w.read)
		}
	}
	if rep[0].Agent != "app-1" { // most read first
		t.Errorf("first agent %s", rep[0].Agent)
	}
}

func TestSecondPassAddsNothingNew(t *testing.T) {
	b := newBox(t)
	b.all()
	b.pass()
	n := b.rows()
	b.pass()
	if got := b.rows(); got != n {
		t.Fatalf("a second pass over nothing new added %d rows", got-n)
	}
	p := filepath.Join(b.root, "projects", "-gone", namedID+".jsonl")
	appendLines(t, p, `{"type":"assistant","isSidechain":false,"uuid":"u-x1","timestamp":"2026-10-24T09:10:00.000Z","message":{"model":"claude-opus-5-5","id":"msg_o2","content":[],"usage":{"input_tokens":1,"cache_read_input_tokens":3000,"cache_creation_input_tokens":0,"output_tokens":4}}}`+"\n")
	b.age(p)
	b.pass()
	if a := agentOf(t, b.read("app-2"), "app-2"); a.Read() != 3002+3001 {
		t.Errorf("app-2 after the new call: %d read", a.Read())
	}
}

func appendLines(t *testing.T, p string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		f.WriteString(l)
	}
}

func TestHalfWrittenLineWaits(t *testing.T) {
	b := newBox(t)
	p := b.install("named.jsonl", "-gone/"+namedID+".jsonl")
	line := `{"type":"assistant","isSidechain":false,"uuid":"u-x2","timestamp":"2026-10-24T09:20:00.000Z","message":{"model":"claude-opus-5-5","id":"msg_o3","content":[],"usage":{"input_tokens":1,"cache_read_input_tokens":4000,"cache_creation_input_tokens":0,"output_tokens":4}}}`
	appendLines(t, p, line[:40])
	b.age(p)
	b.pass()
	if a := agentOf(t, b.read("app-2"), "app-2"); a.Read() != 3002 {
		t.Fatalf("a half-written line was read: %d read", a.Read())
	}
	appendLines(t, p, line[40:]+"\n")
	b.age(p)
	b.pass()
	if a := agentOf(t, b.read("app-2"), "app-2"); a.Read() != 3002+4001 {
		t.Errorf("after the line was finished: %d read", a.Read())
	}
}

func TestNewestCallWaitsWhileItsFileIsFresh(t *testing.T) {
	b := newBox(t)
	p := b.install("named.jsonl", "-gone/"+namedID+".jsonl")
	now := b.env.Now()
	os.Chtimes(p, now, now)
	b.pass()
	if rep := b.read("app-2"); len(rep) != 0 {
		t.Fatalf("the newest call of a file written just now was read: %+v", rep)
	}
	b.age(p)
	b.pass()
	if a := agentOf(t, b.read("app-2"), "app-2"); a.Read() != 3002 {
		t.Errorf("once the file was quiet: %d read", a.Read())
	}
}

func TestWorktreeFileWaitsForItsNode(t *testing.T) {
	b := newBox(t)
	wt2 := filepath.Join(t.TempDir(), "app-4")
	testutil.Git(t, b.work, "worktree", "add", "-q", "-b", "app-4", wt2)
	b.wt = wt2
	b.install("lead.jsonl", "-wt2/"+leadID+".jsonl")
	b.env.Now = func() time.Time { return day.Add(11*time.Hour + 2*time.Minute) } // two minutes past its first line
	b.age(filepath.Join(b.root, "projects", "-wt2", leadID+".jsonl"))
	b.pass()
	if rep := b.read(""); len(rep) != 0 {
		t.Fatalf("a worktree's file was read before its node: %+v", rep)
	}
	b.nodes = append(b.nodes, Node{Path: "app-4", Role: "lead", Repo: "app", Worktree: wt2, StartedAt: at("2026-10-24T10:58:00Z")})
	b.pass()
	if a := agentOf(t, b.read(""), "app-4"); a.Read() != 20005+20305 {
		t.Errorf("app-4: %d read", a.Read())
	}
}

func TestUnnamedWorktreeFileIsASessionAfterTenMinutes(t *testing.T) {
	b := newBox(t)
	wt2 := filepath.Join(t.TempDir(), "scratch")
	testutil.Git(t, b.work, "worktree", "add", "-q", "-b", "scratch", wt2)
	b.wt = wt2
	b.install("lead.jsonl", "-wt2/"+leadID+".jsonl")
	b.pass() // now is noon: an hour past its first line
	a := agentOf(t, b.read(""), "session.k16."+leadID)
	if a.Role != Coordinator || a.Repo != "app" {
		t.Errorf("%+v", a)
	}
}

func TestNodesUnreadDecideNothing(t *testing.T) {
	b := newBox(t)
	b.all()
	b.nodesErr = errors.New("hub down")
	if err := Pass(b.ctx, b.env); err == nil {
		t.Fatal("a pass that can't read the nodes went on")
	}
	if b.rows() != 0 {
		t.Fatal("a pass that can't read the nodes added rows")
	}
	b.nodesErr = nil
	b.pass()
	if a := agentOf(t, b.read(""), "app-1"); a.Role != "lead" {
		t.Errorf("once the nodes were read: %+v", a)
	}
}

// longSession is a coordinator's turn of n calls, each reading the file
// the next call's cause names.
func longSession(n int) string {
	var s strings.Builder
	s.WriteString(`{"type":"user","isSidechain":false,"uuid":"u0","timestamp":"2026-10-24T10:00:00.000Z","cwd":"/gone","message":{"role":"user","content":"read them all"}}` + "\n")
	for i := 1; i <= n; i++ {
		ts := day.Add(10*time.Hour + time.Duration(i)*time.Second).Format("2006-01-02T15:04:05.000Z")
		s.WriteString(`{"type":"assistant","isSidechain":false,"uuid":"a` + strconv.Itoa(i) + `","timestamp":"` + ts + `","message":{"model":"claude-opus-5-5","id":"msg_` + strconv.Itoa(i) +
			`","content":[{"type":"tool_use","id":"t` + strconv.Itoa(i) + `","name":"Read","input":{"file_path":"/gone/f` + strconv.Itoa(i) + `.go"}}],"usage":{"input_tokens":1,"cache_read_input_tokens":100,"cache_creation_input_tokens":0,"output_tokens":1}}}` + "\n")
		s.WriteString(`{"type":"user","isSidechain":false,"uuid":"r` + strconv.Itoa(i) + `","timestamp":"` + ts + `","message":{"role":"user","content":[{"tool_use_id":"t` + strconv.Itoa(i) + `","type":"tool_result","content":"x"}]}}` + "\n")
	}
	return s.String()
}

func TestCallsSplitAcrossSegmentsAndPasses(t *testing.T) {
	defer func(c int, p int64) { maxCalls, passBytes = c, p }(maxCalls, passBytes)
	maxCalls = 2
	for _, budget := range []int64{64 << 20, 300} { // one pass; a pass per line, each longer than the budget
		passBytes = budget
		b := newBox(t)
		p := filepath.Join(b.root, "projects", "-gone", coordID+".jsonl")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(longSession(5)), 0o644)
		b.age(p)
		for i := 0; i < 20; i++ {
			b.pass()
		}
		if budget > 300 && b.rows() != 3 {
			t.Errorf("budget %d: %d rows for 5 calls at 2 a segment", budget, b.rows())
		}
		if a := agentOf(t, b.read("session.k16."+coordID), "session.k16."+coordID); a.Read() != 5*101 || a.Out != 5 {
			t.Fatalf("budget %d: %+v", budget, a)
		}
	}
}

func TestAntigravityAndCodexPass(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }

	// Antigravity transcript: step 0, duplicate step_index, and a call in a separate 5-minute bucket.
	agyRoot := filepath.Join(root, "agy")
	agyFile := filepath.Join(agyRoot, "acct", "antigravity-acp", "brain", "conv-1234", ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(agyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	agyBody := `{"step_index":0,"created_at":"` + ts(-20*time.Minute) + `","model":"gemini-4-neon-high","input_tokens":1000,"output_tokens":100,"cache_read_tokens":0}` + "\n" +
		`{"step_index":0,"created_at":"` + ts(-20*time.Minute) + `","model":"gemini-4-neon-high","input_tokens":1000,"output_tokens":100,"cache_read_tokens":0}` + "\n" +
		`{"step_index":2,"created_at":"` + ts(-time.Minute) + `","model":"gemini-4-neon-high","input_tokens":500,"output_tokens":50,"cache_read_tokens":1000}` + "\n"
	if err := os.WriteFile(agyFile, []byte(agyBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// Codex rollout: input_tokens includes cached_input_tokens; duplicate token_count is ignored.
	codexRoot := filepath.Join(root, "codex")
	codexFile := filepath.Join(codexRoot, "sessions", "2026", "11", "28", "rollout-2026-11-28T11-58-00-sess-9999.jsonl")
	if err := os.MkdirAll(filepath.Dir(codexFile), 0o755); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(root, "repos", "app")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexBody := `{"timestamp":"` + ts(-2*time.Minute) + `","type":"session_meta","payload":{"session_id":"sess-9999"}}` + "\n" +
		`{"timestamp":"` + ts(-2*time.Minute) + `","type":"turn_context","payload":{"cwd":"` + filepath.ToSlash(repoDir) + `","model":"gpt-6.1-sol"}}` + "\n" +
		`{"timestamp":"` + ts(-time.Minute) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"cached_input_tokens":600,"cache_write_input_tokens":0,"output_tokens":80}}}}` + "\n" +
		`{"timestamp":"` + ts(-time.Minute) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"cached_input_tokens":600,"cache_write_input_tokens":0,"output_tokens":80}}}}` + "\n"
	if err := os.WriteFile(codexFile, []byte(codexBody), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &sink{}
	env := Env{
		Hub: s, Nodes: func(context.Context) ([]Node, error) { return nil, nil },
		Host: "mac", Antigravity: []string{agyRoot}, Codex: codexRoot,
		StateDir: filepath.Join(root, "state"), Repos: map[string]string{"app": repoDir},
		Now: func() time.Time { return now },
	}
	if err := Pass(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	// Repeat pass adds nothing.
	if err := Pass(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	// Append one more Codex turn and verify only the delta is added.
	more := `{"timestamp":"` + ts(-30*time.Second) + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1500,"cached_input_tokens":900,"cache_write_input_tokens":0,"output_tokens":120}}}}` + "\n"
	f, err := os.OpenFile(codexFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(more)
	f.Close()
	if err := Pass(context.Background(), env); err != nil {
		t.Fatal(err)
	}

	byModel := map[string]store.Usage{}
	for _, r := range s.rows {
		u := byModel[r.Model]
		u.Model = r.Model
		u.Repo = r.Repo
		u.InputTokens += r.InputTokens
		u.CacheReadTokens += r.CacheReadTokens
		u.OutputTokens += r.OutputTokens
		byModel[r.Model] = u
	}
	gem := byModel["gemini-4-neon-high"]
	if gem.InputTokens != 1500 || gem.CacheReadTokens != 1000 || gem.OutputTokens != 150 {
		t.Fatalf("gemini totals = %+v, want in=1500 cr=1000 out=150", gem)
	}
	// Calls 19 minutes apart must land in separate 5-minute buckets, not collapse onto the newest call.
	var gemRows []store.Usage
	for _, r := range s.rows {
		if r.Model == "gemini-4-neon-high" {
			gemRows = append(gemRows, r)
		}
	}
	if len(gemRows) != 2 || !gemRows[0].At.Equal(now.Add(-20*time.Minute)) || !gemRows[1].At.Equal(now.Add(-time.Minute)) {
		t.Fatalf("gemini bucketed rows = %+v, want 2 rows at -20m and -1m", gemRows)
	}
	gpt := byModel["gpt-6.1-sol"]
	if gpt.Repo != "app" || gpt.InputTokens != 600 || gpt.CacheReadTokens != 900 || gpt.OutputTokens != 120 {
		t.Fatalf("codex totals = %+v, want repo=app in=600 cr=900 out=120", gpt)
	}

	// Missing Claude root on one pass must NOT prune existing Claude cursor entries.
	claudeRoot := filepath.Join(root, "claude")
	claudeFile := filepath.Join(claudeRoot, "projects", "-app", "cl-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(claudeFile), 0o755); err != nil {
		t.Fatal(err)
	}
	claudeLine := `{"type":"assistant","timestamp":"` + ts(-time.Minute) + `","uuid":"u1","cwd":"` + filepath.ToSlash(repoDir) + `","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":50,"cache_read_input_tokens":10,"cache_creation_input_tokens":0,"output_tokens":5}}}` + "\n"
	if err := os.WriteFile(claudeFile, []byte(claudeLine), 0o644); err != nil {
		t.Fatal(err)
	}
	env.Claude = claudeRoot
	if err := Pass(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	before := len(s.rows)
	// Temporarily hide Claude while Antigravity/Codex still run.
	env.Claude = filepath.Join(root, "missing-claude")
	if err := Pass(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	// Claude returns: its file must NOT be re-ingested.
	env.Claude = claudeRoot
	if err := Pass(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if len(s.rows) != before {
		t.Fatalf("Claude cursor was pruned when root was absent: rows grew %d -> %d", before, len(s.rows))
	}
}

func TestPassAntigravityWaitsForLeadStarted(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }

	agyRoot := filepath.Join(root, "agy")
	agyFile := filepath.Join(agyRoot, "acct", "antigravity-acp", "brain", "lead-conv-1", ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(agyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"step_index":0,"created_at":"` + ts(-time.Minute) + `","type":"USER_INPUT"}` + "\n" +
		`{"step_index":1,"created_at":"` + ts(-30*time.Second) + `","model":"gemini-4-neon-high","input_tokens":500,"output_tokens":50,"cache_read_tokens":1000}` + "\n"
	if err := os.WriteFile(agyFile, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	var nodes []Node
	s := &sink{}
	env := Env{
		Hub: s, Nodes: func(context.Context) ([]Node, error) { return nodes, nil },
		Host: "k16", Antigravity: []string{agyRoot},
		StateDir: filepath.Join(root, "state"),
		Now:      func() time.Time { return now },
	}
	// First pass before `started` runs: file is younger than worktreeWait, so it stays undecided.
	if err := Pass(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if len(s.rows) != 0 {
		t.Fatalf("young Antigravity transcript was assigned before started: %+v", s.rows)
	}
	// Lead runs `started`, recording its session id; next pass attributes usage to the lead.
	nodes = []Node{{Path: "app-001", Role: "lead", Repo: "app", Session: "lead-conv-1"}}
	if err := Pass(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if len(s.rows) != 1 || s.rows[0].NodePath != "app-001" || s.rows[0].Role != "lead" || s.rows[0].Repo != "app" {
		t.Fatalf("after started: rows = %+v; want app-001 lead on app", s.rows)
	}
}
