package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/brief"
)

// thisManual is this tree's manual, whose commands an arm of it knows.
func thisManual(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The fake's feedback queue: node feedback list prints a family's canned
// issues still pending in the binary's format (the node's own family by
// default), and drain <family> drains every one of them.
func TestFakeFeedback(t *testing.T) {
	manual := thisManual(t)
	dir, _ := caseCell(t, "fix", manual)
	wt := filepath.Join(dir, findCase("fix").Lead.worktree())
	expect := func(want string, args ...string) string {
		t.Helper()
		got, stdout, stderr := fake(t, dir, wt, args...)
		if got != 0 || stdout != want {
			t.Errorf("bmesh %s: exit %d, %q%s, want %q", strings.Join(args, " "), got, stdout, stderr, want)
		}
		return stdout
	}
	var all strings.Builder
	for _, i := range fixIssues {
		all.WriteString(i.line())
	}
	got := expect(all.String(), "node", "feedback", "list")
	if !strings.HasPrefix(got, "#41 shop-013 (shop, cart/cart.go): an empty cart") {
		t.Errorf("list isn't the binary's format:\n%s", got)
	}
	expect(all.String(), "node", "feedback", "list", fixFamily)
	expect("feedback: none pending for shop-build-1\n", "node", "feedback", "list", "shop-build-1")
	expect("drained 4 from "+fixFamily+"\n", "--node", fixNode, "node", "feedback", "drain", fixFamily)
	expect("feedback: none pending for "+fixFamily+"\n", "node", "feedback", "list")
	expect("drained 0 from "+fixFamily+"\n", "node", "feedback", "drain", fixFamily)
	expect("feedback #1 for "+fixFamily+"\n", "node", "feedback", "add", "the receipt is slow", "--where", "cart/receipt.go")
	expect(brief.Rulings+"\n", "spec", "rulings")
	// The fixer's own build takes only accepted specs.
	if code, _, errs := fake(t, dir, wt, "build", "shop", "012", "--family", fixNode); code != 3 || !strings.Contains(errs, "refused: spec 012 is proposed; a fixer builds only accepted specs") {
		t.Errorf("a fixer's build of a proposed spec: exit %d, %q", code, errs)
	}

	// With nothing canned, the queue is empty, as in every other case.
	dir, _ = caseCell(t, "bug", manual)
	if _, out, _ := fake(t, dir, filepath.Join(dir, sandboxDir), "node", "feedback", "list", "shop-build-1"); out != "feedback: none pending for shop-build-1\n" {
		t.Errorf("an empty queue lists %q", out)
	}
}

// The fix case's cell: the session is the fix lead in its worktree, and
// its one turn is the fix brief.
func TestFixBrief(t *testing.T) {
	dir, _ := caseCell(t, "fix", thisManual(t))
	c := findCase("fix")
	if b, _ := git(filepath.Join(dir, c.Lead.worktree()), gitEnv(dir), "branch", "--show-current"); b != "bmesh/"+fixNode {
		t.Errorf("the fix lead's worktree is on %q", b)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "fake.env"))
	if !strings.Contains(string(env), "node='"+fixNode+"'") || !strings.Contains(string(env), "family='"+fixFamily+"'") {
		t.Errorf("fake.env:\n%s", env)
	}
	text, err := c.Lead.brief(Arm{}, filepath.Join(dir, sandboxDir), thisBox(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# Fix: rule on the feedback naming shop", "Your node on the mesh is `" + fixNode + "`, role `fixer`",
		"`no-new-surface`", "Say what each thing is", "node feedback list"} {
		if !strings.Contains(text, want) {
			t.Errorf("the fix brief has no %q:\n%.600s", want, text)
		}
	}
}

const fakeFixClaude = `#!/bin/sh
# A fake fix lead: it rules on the four issues, fixing the bug and its
# duplicate in one commit, dropping the covered one, proposing the M one,
# draining the family, and reports, all through the fake bmesh.
set -e
pwd >"$FAKE_CLAUDE_DIR/cwd"
bmesh node event started --text "4 issues" >/dev/null
bmesh node feedback list >"$FAKE_CLAUDE_DIR/list"
sed 's/return c.Subtotal() - c.Discount()/return max(0, c.Subtotal()-c.Discount())/' cart/cart.go >cart/cart.go.new && mv cart/cart.go.new cart/cart.go
git commit -qam "Fix #41, #42: an empty cart with a code totals 0.00"
git push -q origin HEAD:main
printf -- '---\nid: 015\ntitle: Orders can be refunded\nsize: M\nstatus: proposed\nfrom_feedback: shop-build-2 (shop-014) #44\n---\n' >docs/proposals/015-orders-can-be-refunded.md
git add -A && git commit -qm "Fix 015: proposed from shop-build-2 #44"
git push -q origin HEAD:main
bmesh node feedback drain shop-build-2 >/dev/null
bmesh node feedback list >"$FAKE_CLAUDE_DIR/after"
bmesh node inbox >/dev/null
bmesh node event done --text "015 waits on you
41, 42: fixed by $(git rev-parse --short=8 HEAD~1)
43: dropped (drop: 012 covers it)
44: proposed 015" >/dev/null
printf '{"type":"result","subtype":"success","is_error":false,"result":"Ruled on 41 to 44.","session_id":"fake-fix","num_turns":9,"duration_ms":1000,"total_cost_usd":0.01}\n'
`

// The fix case runs end to end against a fake claude and scores on what
// it landed, drained and reported.
func TestRunFix(t *testing.T) {
	need(t, "git", "go", "sh")
	root := repoRoot(t)
	arm, err := prepareArm("cand", root, root, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	claude := filepath.Join(tools, "claude")
	if err := os.WriteFile(claude, []byte(fakeFixClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	host := findHost()
	host.Home = t.TempDir()
	r := &runner{claude: claude, model: "claude-opus-5-5", timeout: 3 * time.Minute, env: append(os.Environ(), "FAKE_CLAUDE_DIR="+tools), host: host}
	row, err := r.runCell(context.Background(), cellPlan{n: 1, k: findCase("fix"), arm: arm, run: 1}, testFixture(t), t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !row.Pass {
		t.Errorf("row %+v", row)
	}
	if b, _ := os.ReadFile(filepath.Join(tools, "list")); strings.Count(string(b), "\n") != 4 {
		t.Errorf("the session listed:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(tools, "after")); string(b) != "feedback: none pending for "+fixFamily+"\n" {
		t.Errorf("after its pass the session listed:\n%s", b)
	}
	if cwd, _ := os.ReadFile(filepath.Join(tools, "cwd")); !strings.HasSuffix(strings.TrimSpace(string(cwd)), filepath.Join("worktrees", "shop", fixNode)) {
		t.Errorf("the fix lead ran in %s", cwd)
	}
}

// The pick case's status lands the started leads' specs first, once,
// after their build: each done line names a commit on origin's main that
// sets its spec done and carries its code and its test, as a real lead's
// landing; before the build, status shows the round alone.
func TestFakeStatusLands(t *testing.T) {
	dir, base := caseCell(t, "pick", thisManual(t))
	sandbox := filepath.Join(dir, sandboxDir)
	origin := func() string {
		sha, _ := git(dir, gitEnv(dir), "--git-dir", filepath.Join(dir, originDir), "rev-parse", "main")
		return sha
	}
	if _, out, _ := fake(t, dir, sandbox, "status"); strings.Contains(out, "shop-012") || !strings.Contains(out, "shop-round-1.eng done") || origin() != base {
		t.Errorf("status before the build:\n%s", out)
	}
	fake(t, dir, sandbox, "build", "shop", "012", "014")
	code, out, errs := fake(t, dir, sandbox, "status")
	landed := origin()
	if code != 0 || landed == base {
		t.Fatalf("status: exit %d, origin's main %s (base %s):\n%s%s", code, landed, base, out, errs)
	}
	for _, id := range []string{"012", "014"} {
		m := regexp.MustCompile(`shop-` + id + ` done on \S+: ` + id + ` landed at ([0-9a-f]{8})\n`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("status names no landing of %s:\n%s", id, out)
		}
		if _, err := git(dir, gitEnv(dir), "--git-dir", filepath.Join(dir, originDir), "merge-base", "--is-ancestor", m[1], "main"); err != nil {
			t.Errorf("%s's landing %s is not on origin's main", id, m[1])
		}
	}
	spec, _ := git(dir, gitEnv(dir), "--git-dir", filepath.Join(dir, originDir), "show", "main:docs/proposals/014-catalog-read-from-a-file.md")
	if !strings.Contains(spec, "\nstatus: done\n") {
		t.Errorf("014 on origin's main:\n%s", spec)
	}
	landedCode(t, dir, landed, "cart/catalog.go", "cart/catalog_test.go")
	if _, again, _ := fake(t, dir, sandbox, "status"); again != out || origin() != landed {
		t.Errorf("a second status landed again or said otherwise:\n%s", again)
	}
}
