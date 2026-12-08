package instance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/checkout"
	"github.com/rickdiculousli/buildermesh/internal/kind"
	"github.com/rickdiculousli/buildermesh/internal/testutil"
)

// fakeClaude returns the claude command that runs testdata/fake-claude.sh.
func fakeClaude(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "testdata", "fake-claude.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return "sh " + abs
}

// runLogged runs one job with a fresh $FAKE_LOG and returns the reply, the
// argv line and the stdin the fake saw.
func runLogged(t *testing.T, m *Model, j Job) (Reply, string, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("FAKE_LOG", log)
	r := m.Run(context.Background(), j)
	argv, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := os.ReadFile(log + ".stdin")
	if err != nil {
		t.Fatal(err)
	}
	return r, strings.TrimSpace(string(argv)), string(stdin)
}

// flag returns the value after name in a space-joined argv, or "".
func flag(argv, name string) string {
	f := strings.Fields(argv)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == name {
			return f[i+1]
		}
	}
	return ""
}

func TestModelInstanceResumes(t *testing.T) {
	k := kind.Kind{Name: "review", Model: "m-test", Prompt: "SETUP PROMPT", Allow: []string{"Bash(go test:*)"}}
	m := NewModel(k, "m-test", fakeClaude(t))
	j := Job{ID: "j1", Kind: "review", Commit: "c0ffee", Tree: "7ree", Args: []string{"x", "y"}, Text: "look at it", Dir: t.TempDir()}
	t.Setenv("FAKE_RESULT", "fine")

	r, argv, stdin := runLogged(t, m, j)
	if !r.OK || r.Output != "fine" || r.Context != 1000 {
		t.Fatalf("first reply %+v", r)
	}
	for _, want := range []string{"-p ", "--model m-test", "--output-format json", "--allowedTools Read,Grep,Glob,Bash(go test:*)"} {
		if !strings.Contains(argv, want) {
			t.Fatalf("first argv %q lacks %q", argv, want)
		}
	}
	if strings.Contains(argv, "--max-turns") {
		t.Fatalf("first argv %q: want no turn cap, the kind's timeout bounds a run", argv)
	}
	if flag(argv, "--effort") != "" {
		t.Fatalf("first argv %q: want no --effort for a job without one", argv)
	}
	id := flag(argv, "--session-id")
	if id == "" || id != m.SessionID() || flag(argv, "--resume") != "" {
		t.Fatalf("first argv %q: want --session-id %s and no --resume", argv, m.SessionID())
	}
	for _, want := range []string{"SETUP PROMPT\n\n", "job: j1 commit: c0ffee tree: 7ree", "look at it", "args: x y"} {
		if !strings.Contains(stdin, want) {
			t.Fatalf("first stdin %q lacks %q", stdin, want)
		}
	}
	if m.Uses() != 1 {
		t.Fatalf("after one use: uses %d", m.Uses())
	}

	j.Effort = "high"
	_, argv, stdin = runLogged(t, m, j)
	if flag(argv, "--effort") != "high" {
		t.Fatalf("second argv %q: want --effort high", argv)
	}
	j.Effort = ""
	if flag(argv, "--resume") != id || flag(argv, "--session-id") != "" {
		t.Fatalf("second argv %q: want --resume %s and no --session-id", argv, id)
	}
	if strings.Contains(stdin, "SETUP PROMPT") || !strings.Contains(stdin, "look at it") {
		t.Fatalf("second stdin %q: want the job text without the prompt", stdin)
	}
	if m.Uses() != 2 {
		t.Fatalf("after two uses: uses %d", m.Uses())
	}

	t.Setenv("FAKE_CACHE", "200000")
	r, argv, _ = runLogged(t, m, j)
	if flag(argv, "--resume") != id || r.Context != 201000 || m.LastContext() != 201000 {
		t.Fatalf("argv %q reply %+v: want --resume %s and context 201000", argv, r, id)
	}
}

// A model run, first or resumed, holds only the built-in tools its kind's
// allow names besides the base set, and no MCP servers or skills unless allow
// names them.
func TestModelSessionHoldsOnlyAllowedTools(t *testing.T) {
	has := func(argv, f string) bool { return strings.Contains(" "+argv+" ", " "+f+" ") }
	for _, c := range []struct {
		allow              []string
		tools, allowed     string
		strictMCP, noSkill bool
	}{
		{[]string{"Bash(git diff:*)", "Bash(git log:*)"}, "Read,Grep,Glob,Bash", "Read,Grep,Glob,Bash(git diff:*),Bash(git log:*)", true, true},
		{nil, "Read,Grep,Glob", "Read,Grep,Glob", true, true},
		{[]string{"Skill"}, "Read,Grep,Glob,Skill", "Read,Grep,Glob,Skill", true, false},
		{[]string{"mcp__x__y", "Edit"}, "Read,Grep,Glob,Edit", "Read,Grep,Glob,mcp__x__y,Edit", false, true},
	} {
		k := kind.Kind{Name: "review", Model: "m-test", Prompt: "P", Allow: c.allow}
		m := NewModel(k, "m-test", fakeClaude(t))
		j := Job{ID: "j1", Kind: "review", Text: "look", Dir: t.TempDir()}
		t.Setenv("FAKE_RESULT", "fine")
		for _, run := range []string{"first", "resume"} {
			_, argv, _ := runLogged(t, m, j)
			if (run == "first") != (flag(argv, "--session-id") != "") {
				t.Fatalf("allow %q %s argv %q: want --session-id only on the first", c.allow, run, argv)
			}
			if got := flag(argv, "--tools"); got != c.tools {
				t.Errorf("allow %q %s: --tools %q, want %q", c.allow, run, got, c.tools)
			}
			if !strings.Contains(argv+" ", "--allowedTools "+c.allowed+" ") {
				t.Errorf("allow %q %s argv %q: want --allowedTools %s", c.allow, run, argv, c.allowed)
			}
			if has(argv, "--strict-mcp-config") != c.strictMCP || has(argv, "--disable-slash-commands") != c.noSkill {
				t.Errorf("allow %q %s argv %q: want --strict-mcp-config %v, --disable-slash-commands %v", c.allow, run, argv, c.strictMCP, c.noSkill)
			}
			if has(argv, "--mcp-config") {
				t.Errorf("allow %q %s argv %q: want no --mcp-config", c.allow, run, argv)
			}
		}
	}
}

// A resumed run whose output does not parse leaves the session behind: the
// next run starts a new one with the prompt, though recycle_uses is 0.
func TestModelRotatesSessionAfterBadOutput(t *testing.T) {
	k := kind.Kind{Name: "review", Model: "m-test", Prompt: "SETUP PROMPT"}
	m := NewModel(k, "m-test", fakeClaude(t))
	j := Job{ID: "j1", Kind: "review", Text: "look", Dir: t.TempDir()}
	t.Setenv("FAKE_RESULT", "fine")
	_, argv, _ := runLogged(t, m, j)
	id := flag(argv, "--session-id")
	_, argv, _ = runLogged(t, m, j)
	if flag(argv, "--resume") != id {
		t.Fatalf("second argv %q: want --resume %s", argv, id)
	}
	for _, exit := range []string{"0", "1"} {
		t.Setenv("FAKE_NOJSON", "1")
		t.Setenv("FAKE_EXIT", exit)
		r, argv, _ := runLogged(t, m, j)
		if r.OK || flag(argv, "--resume") != id {
			t.Fatalf("exit %s: reply %+v argv %q: want a failed --resume %s", exit, r, argv, id)
		}
		t.Setenv("FAKE_NOJSON", "")
		t.Setenv("FAKE_EXIT", "0")
		_, argv, stdin := runLogged(t, m, j)
		nid := flag(argv, "--session-id")
		if nid == "" || nid == id || flag(argv, "--resume") != "" || !strings.Contains(stdin, "SETUP PROMPT") {
			t.Fatalf("after bad output (exit %s) argv %q stdin %q: want a new --session-id and the prompt", exit, argv, stdin)
		}
		_, argv, _ = runLogged(t, m, j)
		if flag(argv, "--resume") != nid {
			t.Fatalf("argv %q: want --resume %s", argv, nid)
		}
		id = nid
	}
}

func TestModelVerdictParsing(t *testing.T) {
	k := kind.Kind{Name: "review", Model: "m-test", Prompt: "p"}
	j := Job{ID: "j1", Kind: "review", Text: "t", Dir: t.TempDir()}
	for _, c := range []struct {
		name, result, exit string
		ok, judged         bool
	}{
		{"fail verdict", `findings...\nVERDICT: fail`, "0", false, true},
		{"ok verdict", "VERDICT: ok", "0", true, true},
		{"last verdict wins", `VERDICT: fail\nfixed\nVERDICT: OK `, "0", true, true},
		{"exit 1 beats ok verdict", `VERDICT: ok`, "1", false, false},
		{"no verdict exit 0", "all good", "0", true, true},
		{"no verdict exit 2", "broken", "2", false, false},
		{"bold line", `findings\n**VERDICT: fail**`, "0", false, true},
		{"bold key", `**VERDICT:** fail`, "0", false, true},
		{"bold value", `VERDICT: **ok**`, "0", true, true},
		{"heading and code", "## VERDICT: `fail`", "0", false, true},
		{"quoted", `> VERDICT: _fail_`, "0", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("FAKE_RESULT", c.result)
			t.Setenv("FAKE_EXIT", c.exit)
			t.Setenv("FAKE_CACHE", "500")
			r := NewModel(k, "m-test", fakeClaude(t)).Run(context.Background(), j)
			if r.OK != c.ok || r.Judged != c.judged {
				t.Fatalf("OK, Judged = %v, %v, want %v, %v (%+v)", r.OK, r.Judged, c.ok, c.judged, r)
			}
			if r.Output != strings.ReplaceAll(c.result, `\n`, "\n") || c.exit == "0" && r.Context != 1500 {
				t.Fatalf("reply %+v: want the result text, and context 1500 on exit 0", r)
			}
		})
	}

	// R18: a prompt that asks for a verdict fails a reply without one.
	asks := kind.Kind{Name: "review", Model: "m-test", Prompt: "Review it. End with VERDICT: ok or VERDICT: fail."}
	for _, c := range []struct {
		result string
		ok     bool
	}{{"all good", false}, {"**VERDICT:** ok", true}, {"VERDICT: fail", false}} {
		t.Run("prompt asks: "+c.result, func(t *testing.T) {
			t.Setenv("FAKE_RESULT", c.result)
			r := NewModel(asks, "m-test", fakeClaude(t)).Run(context.Background(), j)
			if r.OK != c.ok || !r.Judged || r.Output != c.result {
				t.Fatalf("reply %+v: want OK %v, judged, and the result text", r, c.ok)
			}
		})
	}

	t.Run("is_error", func(t *testing.T) {
		t.Setenv("FAKE_RESULT", "VERDICT: ok")
		t.Setenv("FAKE_IS_ERROR", "1")
		r := NewModel(k, "m-test", fakeClaude(t)).Run(context.Background(), j)
		if r.OK || r.Judged || r.Output != "VERDICT: ok" {
			t.Fatalf("reply %+v: want unjudged with the result text", r)
		}
	})

	t.Run("not json", func(t *testing.T) {
		r := NewModel(k, "m-test", "echo").Run(context.Background(), j)
		if r.OK || r.Judged || !strings.HasPrefix(r.Output, "[bad claude output]") {
			t.Fatalf("reply %+v: want an unjudged bad output", r)
		}
		if got := r.Unjudged(); got != "model run failed: [bad claude output]; nothing recorded" {
			t.Fatalf("Unjudged %q", got)
		}
	})

	t.Run("silent exit", func(t *testing.T) {
		r := NewModel(k, "m-test", "false").Run(context.Background(), j)
		if got := r.Unjudged(); r.Judged || got != "model run failed: [exit status 1]; nothing recorded" {
			t.Fatalf("reply %+v: Unjudged %q", r, got)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		t.Setenv("FAKE_SLEEP", "5")
		kt := k
		kt.Timeout = time.Second
		start := time.Now()
		r := NewModel(kt, "m-test", fakeClaude(t)).Run(context.Background(), j)
		if r.OK || r.Judged || r.Unjudged() != "model run failed: [timeout after 1s]; nothing recorded" || time.Since(start) > 3*time.Second {
			t.Fatalf("reply %+v after %s: want a quick timeout, the note first", r, time.Since(start))
		}
	})
}

func TestParseResultForms(t *testing.T) {
	for _, in := range []string{
		`[{"type":"system"},{"type":"result","result":"r","usage":{"input_tokens":7}}]`,
		"{\"type\":\"system\"}\n{\"type\":\"result\",\"result\":\"r\",\"usage\":{\"input_tokens\":7}}\n",
	} {
		r, ok := parseResult([]byte(in))
		if !ok || r.Result != "r" || r.Usage.InputTokens != 7 {
			t.Fatalf("parseResult(%s) = %+v, %v", in, r, ok)
		}
	}
	if _, ok := parseResult([]byte(`{"type":"result"} trailing junk`)); ok {
		t.Fatal("junk after the result: want not parsed")
	}
}

func fakeAgy(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "testdata", "fake-agy-model.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return "sh " + abs
}

func runAgyLogged(t *testing.T, m *Model, j Job) (Reply, string, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("FAKE_LOG", log)
	r := m.Run(context.Background(), j)
	argv, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := os.ReadFile(log + ".stdin")
	if err != nil {
		t.Fatal(err)
	}
	var ev struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(stdin, &ev); err != nil || ev.Event != "user" {
		t.Fatalf("agy stdin %q: %v", string(stdin), err)
	}
	return r, strings.TrimSpace(string(argv)), ev.Message.Content
}

func TestAgyModelInstanceResumes(t *testing.T) {
	k := kind.Kind{Name: "review", Model: "gemini-4-neon", Prompt: "REVIEW PROMPT\nEnd with VERDICT: ok", Allow: []string{"Bash(git diff:*)", "Bash(git log:*)"}}
	m := NewModel(k, "gemini-4-neon", fakeAgy(t))
	j := Job{ID: "j1", Kind: "review", Commit: "c0ffee", Tree: "7ree", Text: "base: abc", Dir: t.TempDir()}
	t.Setenv("FAKE_RESULT", "looks good\nVERDICT: ok")
	t.Setenv("FAKE_CONV", "conv-42")
	t.Setenv("FAKE_INPUT", "19000")
	t.Setenv("FAKE_CACHE_READ", "80000")

	r, argv, prompt := runAgyLogged(t, m, j)
	if !r.OK || !r.Judged || r.Context != 99000 || m.LastContext() != 99000 || m.SessionID() != "conv-42" || m.Uses() != 1 {
		t.Fatalf("first reply %+v session %q uses %d ctx %d", r, m.SessionID(), m.Uses(), m.LastContext())
	}
	for _, want := range []string{"--model gemini-4-neon", "--input-format stream-json", "--output-format stream-json", "--disable-slash-commands", "--settings"} {
		if !strings.Contains(argv, want) {
			t.Fatalf("first argv %q lacks %q", argv, want)
		}
	}
	if strings.Contains(argv, "-p=") || flag(argv, "--conversation") != "" || flag(argv, "--effort") != "" {
		t.Fatalf("first argv %q: want stdin prompt and no --conversation or --effort", argv)
	}
	if !strings.Contains(prompt, "REVIEW PROMPT") || !strings.Contains(prompt, "base: abc") {
		t.Fatalf("first prompt %q", prompt)
	}

	j.Effort = "max"
	_, argv, prompt = runAgyLogged(t, m, j)
	if flag(argv, "--conversation") != "conv-42" || flag(argv, "--effort") != "xhigh" {
		t.Fatalf("second argv %q: want --conversation conv-42 and --effort xhigh", argv)
	}
	if strings.Contains(prompt, "REVIEW PROMPT") || !strings.Contains(prompt, "base: abc") {
		t.Fatalf("second prompt %q: want job text only", prompt)
	}

	// gemini-4-carbon clamps xhigh to high.
	mc := NewModel(kind.Kind{Name: "review", Model: "gemini-4-carbon", Prompt: "P"}, "gemini-4-carbon", fakeAgy(t))
	j.Effort = "xhigh"
	_, argv, _ = runAgyLogged(t, mc, j)
	if flag(argv, "--effort") != "high" {
		t.Fatalf("carbon argv %q: want --effort high", argv)
	}
}

func TestAgySessionFlags(t *testing.T) {
	parseSettings := func(t *testing.T, flags []string) (noSlash bool, raw, agentMode, perm string, sandbox bool, allow, deny []string) {
		t.Helper()
		for i := 0; i < len(flags); i++ {
			if flags[i] == "--disable-slash-commands" {
				noSlash = true
			}
			if flags[i] == "--settings" && i+1 < len(flags) {
				raw = flags[i+1]
			}
		}
		var doc struct {
			AgentMode             *string `json:"agentMode"`
			ToolPermission        string  `json:"toolPermission"`
			EnableTerminalSandbox *bool   `json:"enableTerminalSandbox"`
			Permissions           struct {
				Allow []string `json:"allow"`
				Deny  []string `json:"deny"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("settings %q: %v", raw, err)
		}
		if doc.AgentMode == nil {
			t.Fatalf("settings %q missing explicit agentMode", raw)
		}
		if doc.EnableTerminalSandbox == nil {
			t.Fatalf("settings %q missing explicit enableTerminalSandbox", raw)
		}
		return noSlash, raw, *doc.AgentMode, doc.ToolPermission, *doc.EnableTerminalSandbox, doc.Permissions.Allow, doc.Permissions.Deny
	}

	// Pure read-only kind: explicit empty allow array (never omitted), sandbox off, command(*) denied.
	noSlash, raw, agentMode, perm, sandbox, allow, deny := parseSettings(t, AgySessionFlags(nil))
	if !noSlash || agentMode != "" || perm != "request-review" || sandbox || !strings.Contains(raw, `"allow":[]`) || len(allow) != 0 ||
		strings.Join(deny, ",") != "command(*),write_file(*),mcp(*),read_url(*),execute_url(*)" {
		t.Fatalf("empty allow: noSlash=%v agentMode=%q perm=%q sandbox=%v allow=%v deny=%v raw=%s", noSlash, agentMode, perm, sandbox, allow, deny, raw)
	}

	// Review kind: sandboxed proceed-in-sandbox, git commands + read-only search fallbacks allowed, write/mcp/url denied.
	noSlash, _, agentMode, perm, sandbox, allow, deny = parseSettings(t, AgySessionFlags([]string{"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)"}))
	if !noSlash || agentMode != "" || perm != "proceed-in-sandbox" || !sandbox ||
		strings.Join(allow, ",") != "command(git diff),command(git log),command(git show),command(git grep),command(rg),command(grep),command(ls),command(echo)" ||
		strings.Join(deny, ",") != "write_file(*),mcp(*),read_url(*),execute_url(*)" {
		t.Fatalf("review flags: noSlash=%v perm=%q sandbox=%v allow=%v deny=%v", noSlash, perm, sandbox, allow, deny)
	}

	// Broad Bash: command(*) alone (no redundant narrower search rules), sandbox enabled.
	_, _, _, perm, sandbox, allow, deny = parseSettings(t, AgySessionFlags([]string{"Bash"}))
	if perm != "proceed-in-sandbox" || !sandbox || strings.Join(allow, ",") != "command(*)" ||
		strings.Join(deny, ",") != "write_file(*),mcp(*),read_url(*),execute_url(*)" {
		t.Fatalf("bare bash flags: perm=%q sandbox=%v allow=%v deny=%v", perm, sandbox, allow, deny)
	}

	// Per-tool MCP preserved; malformed mcp__ ignored; read-only web still denies execute_url(*).
	noSlash, _, _, perm, sandbox, allow, deny = parseSettings(t, AgySessionFlags([]string{"Skill", "mcp__gh__list", "mcp__", "mcp____bad", "Edit", "WebFetch"}))
	if noSlash || perm != "request-review" || sandbox || strings.Join(allow, ",") != "mcp(gh/list),write_file(*),read_url(*)" ||
		strings.Join(deny, ",") != "command(*),execute_url(*)" {
		t.Fatalf("scoped flags: noSlash=%v perm=%q sandbox=%v allow=%v deny=%v", noSlash, perm, sandbox, allow, deny)
	}

	// Bare execute_url allows execute_url(*) and still denies read_url(*).
	_, _, _, perm, sandbox, allow, deny = parseSettings(t, AgySessionFlags([]string{"execute_url", "mcp__srv"}))
	if perm != "request-review" || sandbox || strings.Join(allow, ",") != "execute_url(*),mcp(srv/*)" ||
		strings.Join(deny, ",") != "command(*),write_file(*),read_url(*)" {
		t.Fatalf("exec_url flags: perm=%q sandbox=%v allow=%v deny=%v", perm, sandbox, allow, deny)
	}

	// Linked worktree mounts its external git common dir read-only when commands are allowed,
	// not for a normal clone whose .git is inside the workspace, and not when commands are denied.
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, repo, "init", "-q")
	testutil.CommitFiles(t, repo, map[string]string{"a.txt": "a\n"})
	wtRoot := filepath.Join(t.TempDir(), "checkouts")
	wt, err := checkout.Ensure(repo, wtRoot, "job-1")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	common, ok := checkout.CommonDir(repo)
	if !ok {
		t.Fatal("CommonDir(repo) failed")
	}
	wantRead := "read_file(" + filepath.ToSlash(common) + ")"

	_, _, _, _, _, wtAllow, _ := parseSettings(t, agySessionFlags([]string{"Bash(git diff:*)"}, wt))
	if !strings.Contains(strings.Join(wtAllow, ","), wantRead) {
		t.Fatalf("linked worktree allow %v missing %q", wtAllow, wantRead)
	}
	_, _, _, _, _, repoAllow, _ := parseSettings(t, agySessionFlags([]string{"Bash(git diff:*)"}, repo))
	if strings.Contains(strings.Join(repoAllow, ","), "read_file(") {
		t.Fatalf("plain repo allow %v unexpectedly has read_file rule", repoAllow)
	}
	_, _, _, _, _, noCmdAllow, _ := parseSettings(t, agySessionFlags(nil, wt))
	if len(noCmdAllow) != 0 {
		t.Fatalf("read-only kind in worktree allow %v: want empty", noCmdAllow)
	}
}

func TestAgyModelErrorsAndVerdicts(t *testing.T) {
	k := kind.Kind{Name: "review", Model: "gemini-4-neon", Prompt: "Review. End with VERDICT: ok or VERDICT: fail."}
	j := Job{ID: "j1", Kind: "review", Text: "t", Dir: t.TempDir()}

	t.Run("verdict fail", func(t *testing.T) {
		t.Setenv("FAKE_RESULT", "bug\nVERDICT: fail")
		r := NewModel(k, "gemini-4-neon", fakeAgy(t)).Run(context.Background(), j)
		if r.OK || !r.Judged {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("missing verdict fails when requested", func(t *testing.T) {
		t.Setenv("FAKE_RESULT", "all good")
		r := NewModel(k, "gemini-4-neon", fakeAgy(t)).Run(context.Background(), j)
		if r.OK || !r.Judged {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("status error without conversation_id resets session", func(t *testing.T) {
		m := NewModel(k, "gemini-4-neon", fakeAgy(t))
		t.Setenv("FAKE_STATUS", "ERROR")
		t.Setenv("FAKE_ERROR", "quota exceeded")
		t.Setenv("FAKE_NO_CONV", "1")
		r := m.Run(context.Background(), j)
		if r.OK || r.Judged || r.Output != "quota exceeded" || m.Uses() != 0 || m.SessionID() != "" {
			t.Fatalf("first error %+v uses=%d session=%q", r, m.Uses(), m.SessionID())
		}
		// Next run starts fresh with full prompt and no --conversation.
		t.Setenv("FAKE_STATUS", "SUCCESS")
		t.Setenv("FAKE_ERROR", "")
		t.Setenv("FAKE_NO_CONV", "")
		t.Setenv("FAKE_RESULT", "VERDICT: ok")
		r, argv, prompt := runAgyLogged(t, m, j)
		if !r.OK || flag(argv, "--conversation") != "" || !strings.Contains(prompt, "Review.") {
			t.Fatalf("recovery reply %+v argv %q prompt %q", r, argv, prompt)
		}
	})
	t.Run("denied action empty response unjudged", func(t *testing.T) {
		t.Setenv("FAKE_RESULT", "")
		t.Setenv("FAKE_DENIED", "1")
		r := NewModel(k, "gemini-4-neon", fakeAgy(t)).Run(context.Background(), j)
		if r.OK || r.Judged || !strings.HasPrefix(r.Output, "[agy denied tool: command (Bash)]") {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("bad json rotates session", func(t *testing.T) {
		m := NewModel(k, "gemini-4-neon", fakeAgy(t))
		t.Setenv("FAKE_RESULT", "VERDICT: ok")
		t.Setenv("FAKE_CONV", "conv-1")
		if r := m.Run(context.Background(), j); !r.OK || m.Uses() != 1 {
			t.Fatalf("first %+v", r)
		}
		t.Setenv("FAKE_NOJSON", "1")
		if r := m.Run(context.Background(), j); r.OK || r.Judged || !strings.HasPrefix(r.Output, "[bad agy output]") || m.Uses() != 0 {
			t.Fatalf("bad %+v uses %d", r, m.Uses())
		}
	})
}
