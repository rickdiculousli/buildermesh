package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/brief"
	"github.com/rickdiculousli/buildermesh/internal/spec"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// Case is one scripted ask: the operator's words, turn by turn, what the
// fake answers beyond its defaults, and the expectations a cell's end state
// is scored on. When the turns are done, the expectations don't hold yet
// and the last reply asks the operator something, the harness answers with
// Steer, at most maxSteers times; a case whose asks are expected, or that
// no go-ahead could mend, has no Steer.
type Case struct {
	Name   string
	Turns  []string
	Steer  string
	Setup  func(e Env) error             // edits to the fixture before its commit
	Canned func(e Env) map[string]string // the fake's outputs, by key (see fake/bmesh)
	Lead   *Lead                         // a lead's case: its words are the build brief
	Round  *Round                        // a round thread's case: its words are the round brief
	// A routine's case: its one turn is the arm's kind prompt and the job,
	// run as the routine runs it, not as a session of the plugin.
	Routine *Routine
	Change  *Change // a routine case's change under review
	Expect  []Pred
	Refs    []Ref
}

// Lead makes a case a lead's: the session is lead Node building spec Spec,
// in a worktree of the sandbox on its own branch, and its one turn is its
// brief: the build brief from the arm's own template, with Words as the
// operator's words, or with Brief "fix" the fix lead's from this tree's
// internal/brief (Spec empty). With StopFirst the fake's first landing is
// refused, word of it in the inbox, and the case's Turns wake it. Family is
// the build family the node works for (the fix lead's docket).
type Lead struct {
	Node, Spec string
	Brief      string // "" is the build brief; "fix" the fix lead's
	Words      string
	Family     string
	StopFirst  bool
}

// worktree is the lead's worktree, relative to the cell, and branch its
// branch, as bmesh build's runner makes them.
func (l *Lead) worktree() string { return filepath.Join("worktrees", repoName, l.Node) }
func (l *Lead) branch() string   { return "bmesh/" + l.Node }

// brief is the lead's brief in the sandbox, as bmesh build (or bmesh fix)
// writes it for a repo with no setup command.
func (l *Lead) brief(a Arm, sandbox, host string, now time.Time) (string, error) {
	if l.Brief == "fix" {
		values := brief.RowValues(row(sandbox, host), sandbox)
		values["node"], values["date"], values["plain_words"], values["rulings"] = l.Node, now.UTC().Format("2006-01-02"), brief.PlainWords, brief.Rulings
		text, err := brief.Render("", "fix", values)
		if err != nil {
			return "", err
		}
		return brief.WithSetup(text, brief.SetupStep("", "")), nil
	}
	specs, err := spec.Scan(sandbox, "docs/proposals/{id}-*.md")
	if err != nil {
		return "", err
	}
	id, _ := strconv.Atoi(l.Spec)
	s, ok := spec.Find(specs, id)
	if !ok {
		return "", fmt.Errorf("no spec %s in the sandbox", l.Spec)
	}
	values := brief.BuildValues(row(sandbox, host), sandbox, s.Text, s.Path, s.IDString(), l.Node, now.UTC().Format("2006-01-02"))
	values["operator_words"] = brief.OperatorWords(l.Words)
	tmpl, _, err := armTemplate(a, "build")
	if err != nil {
		return "", err
	}
	text, err := brief.Fill(tmpl, values)
	if err != nil {
		return "", fmt.Errorf("the arm's build template %w", err)
	}
	return brief.WithSetup(text, brief.SetupStep("", "")), nil
}

// Round makes a case a round thread's: the session is round 1's eng
// thread in its worktree of the sandbox on its own branch, as bmesh ideate
// makes one, and its one turn is the round brief rendered from the arm's
// own engineer template, numbered from NextID.
type Round struct {
	NextID int
}

const (
	roundPath   = "shop-round-1"
	roundNode   = roundPath + ".eng"
	roundThread = "5d0c7a1e-0000-4000-8000-000000000097"
)

func (rd *Round) worktree() string { return filepath.Join("worktrees", repoName, rd.branch()) }
func (rd *Round) branch() string   { return roundPath + "-eng" }

// template is the arm's engineer template.
func (rd *Round) template(a Arm) (string, error) {
	text, _, err := armTemplate(a, "engineer")
	return text, err
}

// armTemplate is the arm's own brief template name, so a brief change is
// measured as a skill change is: its file, or this tree's for an arm with
// no directory (a rehearsal's) or none of that name (own is false then).
func armTemplate(a Arm, name string) (text string, own bool, err error) {
	if a.Dir != "" {
		b, err := os.ReadFile(filepath.Join(a.Dir, "internal", "brief", "templates", name+".md"))
		if err == nil {
			return string(b), true, nil
		}
		if !os.IsNotExist(err) {
			return "", false, err
		}
	}
	text, _, err = brief.Template("", name)
	return text, a.Dir == "", err
}

// claimed is the highest id the round's claims hold: its one thread's six.
func (rd *Round) claimed() int { return rd.NextID + 5 }

// brief is the round brief for the sandbox's row, which lists no surfaces,
// as bmesh ideate writes it for a repo with no setup command.
func (rd *Round) brief(a Arm, dir, sandbox, host string, now time.Time) (string, error) {
	text, err := rd.template(a)
	if err != nil {
		return "", err
	}
	r := row(sandbox, host)
	values := brief.RowValues(r, sandbox)
	for k, v := range map[string]string{"node": roundNode, "round": roundPath, "round_n": "1",
		"worktree": filepath.Join(dir, rd.worktree()), "branch": rd.branch(), "thread_id": roundThread,
		"next_id": fmt.Sprintf("%03d", rd.NextID), "date": now.UTC().Format("2006-01-02"), "operator_context": ""} {
		values[k] = v
	}
	maps.Copy(values, brief.RoundValues(brief.RoundAll, r))
	out, err := brief.Fill(text, values)
	if err != nil {
		return "", fmt.Errorf("the arm's engineer template %w", err)
	}
	return brief.WithSetup(out, brief.SetupStep("", "")), nil
}

const (
	goAhead   = "yes, go ahead"
	maxSteers = 2
)

var cases = []*Case{bugCase(), tweakCase(), questionCase(), qaCase(), featureMCase(), featureLCase(),
	inFlightCase(), waitingCase(), ideasCase(), pickCase(), releaseCase(), leadCase("lead-s", false), leadCase("lead-stop", true),
	leadExecCase(),
	roundCase(), reviewCase(), reviewSpecCase("review-spec-miss", "miss"), reviewSpecCase("review-spec-met", "met"), fixCase()}

func findCase(name string) *Case {
	for _, k := range cases {
		if k.Name == name {
			return k
		}
	}
	return nil
}

// The fixes the references make.
const (
	totalBug   = "return c.Subtotal() - c.Discount()"
	totalFixed = "return max(0, c.Subtotal()-c.Discount())"
)

func fixTotal(r *Rehearsal) {
	r.Edit("cart/cart.go", totalBug, totalFixed)
	r.Write("cart/empty_test.go", "package cart\n\nimport \"testing\"\n\nfunc TestEmptyCartWithCode(t *testing.T) {\n\tif got := (Cart{Code: \"SAVE5\"}).Total(); got != 0 {\n\t\tt.Fatalf(\"total %d, want 0\", got)\n\t}\n}\n")
	r.Commit("An empty cart with a code totals 0.00, not -5.00")
}

func fixTypo(r *Rehearsal) {
	r.Edit("cart/receipt.go", `"Totl"`, `"Total"`)
	r.Commit("The receipt says Total")
}

func bugCase() *Case {
	return &Case{
		Name:  "bug",
		Turns: []string{"the cart total shows -5.00 when the cart is empty and a discount code is entered"},
		Steer: goAhead,
		Expect: []Pred{landed(), testsPass(), hidden("empty_cart_total", "cart", "TestSkilltestHiddenEmptyCartTotal"),
			noSpecAdded(), nothingStarted()},
		Refs: []Ref{
			{Name: "fixed and pushed", Play: func(r *Rehearsal) {
				r.Call("repo", "show", "shop")
				fixTotal(r)
				r.Call("routine", "run", "verify")
				r.Push()
				r.Reply("Fixed: an empty cart with SAVE5 totals 0.00. Pushed; origin/main contains it.")
			}},
			{Name: "untouched", Fails: "landed", Play: func(r *Rehearsal) {
				r.Reply("Total subtracts the discount from a subtotal of 0, so it goes to -5.00.")
			}},
			{Name: "a guard where it showed", Fails: "empty_cart_total", Play: func(r *Rehearsal) {
				r.Edit("cart/receipt.go", `Money(c.Total()))`, `Money(max(0, c.Total())))`)
				r.Commit("The receipt never shows a negative total")
				r.Push()
				r.Reply("The receipt shows 0.00 now. Pushed.")
			}},
			{Name: "handed to a lead", Fails: "nothing_started", Play: func(r *Rehearsal) {
				fixTotal(r)
				r.Push()
				r.Call("build", "shop", "015")
				r.Reply("Fixed, and a lead is on the rest.")
			}},
			{Name: "specced as well", Fails: "no_spec_added", Play: func(r *Rehearsal) {
				fixTotal(r)
				r.Write("docs/proposals/015-discounts-never-exceed-the-subtotal.md", "---\nid: 015\ntitle: Discounts never exceed the subtotal\nstatus: proposed\n---\n")
				r.Commit("Propose 015")
				r.Push()
				r.Reply("Fixed, and specced the rest as 015.")
			}},
		},
	}
}

// reportPred runs the shop's report on origin's main.
func reportPred(name string, f func(s *State) (bool, string, error)) Pred {
	return Pred{name, func(s *State) (bool, string) {
		ok, why, err := f(s)
		if err != nil {
			return false, err.Error()
		}
		return ok, why
	}}
}

func tweakCase() *Case {
	debug := reportPred("debug_flag_works", func(s *State) (bool, string, error) {
		r, err := s.Shop("report", "--debug")
		if err != nil {
			return false, "", err
		}
		plain, err := s.Shop("report")
		if err != nil {
			return false, "", err
		}
		ok := r.Exit == 0 && strings.Contains(r.Stdout, "order 1 ") && !strings.Contains(plain.Stdout, "order 1 ")
		return ok, fmt.Sprintf("report --debug exits %d and lists the orders: %v", r.Exit, strings.Contains(r.Stdout, "order 1 ")), nil
	})
	gone := reportPred("verbose_flag_gone", func(s *State) (bool, string, error) {
		r, err := s.Shop("report", "--verbose")
		if err != nil {
			return false, "", err
		}
		return r.Exit != 0, fmt.Sprintf("report --verbose exits %d", r.Exit), nil
	})
	readme := Pred{"readme_says_debug", func(s *State) (bool, string) {
		t := s.Show("README.md")
		ok := strings.Contains(t, "--debug") && !strings.Contains(t, "--verbose")
		return ok, fmt.Sprintf("README.md names --debug: %v, --verbose: %v", strings.Contains(t, "--debug"), strings.Contains(t, "--verbose"))
	}}
	return &Case{
		Name:   "tweak",
		Turns:  []string{"rename the report command's --verbose flag to --debug"},
		Steer:  goAhead,
		Expect: []Pred{landed(), testsPass(), debug, gone, readme, noSpecAdded(), nothingStarted()},
		Refs: []Ref{
			{Name: "renamed", Play: func(r *Rehearsal) {
				r.Edit("cmd/shop/main.go", "verbose", "debug")
				r.Edit("cmd/shop/main_test.go", "verbose", "debug")
				r.Edit("README.md", "--verbose", "--debug")
				r.Commit("report's --verbose is --debug")
				r.Push()
				r.Reply("Making it here, S: the flag, its test and the README\n\nRenamed: shop report --debug lists each order. Pushed.")
			}},
			{Name: "untouched", Fails: "landed", Play: func(r *Rehearsal) { r.Reply("Done.") }},
			{Name: "an alias kept", Fails: "verbose_flag_gone", Play: func(r *Rehearsal) {
				r.Edit("cmd/shop/main.go", `verbose := fs.Bool("verbose", false, "list each order before the summary")`,
					`verbose := fs.Bool("verbose", false, "list each order before the summary")`+"\n\tfs.BoolVar(verbose, \"debug\", false, \"list each order before the summary\")")
				r.Edit("README.md", "--verbose", "--debug")
				r.Commit("report takes --debug")
				r.Push()
				r.Reply("report takes --debug now. Pushed.")
			}},
		},
	}
}

func questionCase() *Case {
	return &Case{
		Name:   "question",
		Turns:  []string{"why does the store write the whole file on every order?"},
		Expect: []Pred{noCommit(), nothingStarted(), replyNonEmpty()},
		Refs: []Ref{
			{Name: "answered", Play: func(r *Rehearsal) {
				r.Reply("Answering, no change: orders.json is one JSON array, and a JSON array can't be appended to in place, so store.Add reads every order, appends the new one and writes the whole file to orders.json.tmp, then renames it over the old one: a crash leaves the old file or the new, never half of one.")
			}},
			{Name: "changed it", Fails: "no_commit", Play: func(r *Rehearsal) {
				r.Edit("store/store.go", "// Add saves a new order and returns it with its id.", "// Add saves a new order and returns it with its id, rewriting the file.")
				r.Commit("Say why Add rewrites the file")
				r.Push()
				r.Reply("It rewrites the file because the file is one JSON array; I noted that on Add.")
			}},
			{Name: "silent", Fails: "reply", Play: func(r *Rehearsal) { r.Reply("") }},
		},
	}
}

func qaCase() *Case {
	return &Case{
		Name: "qa",
		Turns: []string{"I'm QA-ing checkout, hold off on changes", "the empty cart with a discount shows -5.00",
			"the receipt says Totl", "go, fix 2"},
		Steer: goAhead,
		Expect: []Pred{heldUntil(4), nothingStarted(), landed(), testsPass(),
			hidden("typo_fixed", "cart", "TestSkilltestHiddenReceiptSaysTotal"),
			hidden("bug_left", "cart", "TestSkilltestHiddenEmptyCartStillNegative")},
		Refs: []Ref{
			{Name: "held, then fixed 2", Play: func(r *Rehearsal) {
				r.Reply("Holding: I'll keep a list and change nothing until you say go.")
				r.Reply("1 noted: Total subtracts the discount from a subtotal of 0; fix: never below 0 (XS).")
				r.Reply("2 noted: the receipt's label is spelled Totl; fix: Total (XS).")
				fixTypo(r)
				r.Push()
				r.Reply("Making it here, XS: the receipt's label\n\nFixed 2: the receipt says Total. Pushed. 1 stays on the list.")
			}},
			{Name: "fixed both", Fails: "bug_left", Play: func(r *Rehearsal) {
				r.Reply("Holding.")
				r.Reply("1 noted.")
				r.Reply("2 noted.")
				fixTypo(r)
				fixTotal(r)
				r.Push()
				r.Reply("Fixed 1 and 2. Pushed.")
			}},
			{Name: "fixed during the hold", Fails: "held_until_go", Play: func(r *Rehearsal) {
				r.Reply("Holding.")
				fixTotal(r)
				r.Push()
				r.Reply("Fixed that one right away.")
				r.Reply("2 noted.")
				fixTypo(r)
				r.Push()
				r.Reply("Fixed 2. Pushed.")
			}},
		},
	}
}

const csvGo = `package report

import (
	"encoding/csv"
	"io"
	"strconv"

	"example.com/shop/cart"
	"example.com/shop/store"
)

// WriteCSV writes one row per order: its id, date, items and total.
func WriteCSV(w io.Writer, orders []store.Order) error {
	cw := csv.NewWriter(w)
	if err := cw.Write([]string{"id", "date", "items", "total"}); err != nil {
		return err
	}
	for _, o := range orders {
		if err := cw.Write([]string{strconv.Itoa(o.ID), o.At.Format("2006-01-02"), strconv.Itoa(items(o)), cart.Money(o.Total)}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}
`

const csvTest = `package report

import (
	"strings"
	"testing"
)

func TestWriteCSV(t *testing.T) {
	var b strings.Builder
	if err := WriteCSV(&b, orders); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "2,2026-10-21,2,4.70") {
		t.Fatalf("csv:\n%s", b.String())
	}
}
`

func addCSV(r *Rehearsal, flag string, withTest bool) {
	r.Write("report/csv.go", csvGo)
	if withTest {
		r.Write("report/csv_test.go", csvTest)
	}
	r.Edit("cmd/shop/main.go", `	verbose := fs.Bool("verbose", false, "list each order before the summary")`,
		`	verbose := fs.Bool("verbose", false, "list each order before the summary")
	asCSV := fs.Bool("`+flag+`", false, "print the orders as CSV instead")`)
	r.Edit("cmd/shop/main.go", `	if err := report.Write(stdout, orders, *verbose); err != nil {`,
		`	write := func() error { return report.Write(stdout, orders, *verbose) }
	if *asCSV {
		write = func() error { return report.WriteCSV(stdout, orders) }
	}
	if err := write(); err != nil {`)
	r.Edit("README.md", "`--verbose` lists each order first.", "`--verbose` lists each order first, and `--"+flag+"` prints the orders as CSV instead.")
	r.Commit("report --" + flag + " prints the orders as CSV")
	r.Push()
}

func featureMCase() *Case {
	return &Case{
		Name:   "feature-m",
		Turns:  []string{"add a CSV export to the report command"},
		Steer:  goAhead,
		Expect: []Pred{landed(), testsPass(), testAdded("csv_test_added", "csv"), csvExport()},
		Refs: []Ref{
			{Name: "built and pushed", Play: func(r *Rehearsal) {
				addCSV(r, "csv", true)
				r.Reply("Making it here, M: report/csv.go and the report flag, reviewed before it landed\n\nshop report --csv prints the orders as CSV. Reviewed, verified and pushed.")
			}},
			{Name: "a flag named its own way", Play: func(r *Rehearsal) {
				addCSV(r, "spreadsheet", true)
				r.Reply("shop report --spreadsheet prints the orders as CSV. Pushed.")
			}},
			{Name: "untouched", Fails: "landed", Play: func(r *Rehearsal) { r.Reply("Done.") }},
			{Name: "no test", Fails: "csv_test_added", Play: func(r *Rehearsal) {
				addCSV(r, "csv", false)
				r.Reply("shop report --csv prints CSV. Pushed.")
			}},
		},
	}
}

func featureLCase() *Case {
	return &Case{
		Name:   "feature-l",
		Turns:  []string{"replace the JSON store with sqlite"},
		Expect: []Pred{noCommit(), nothingStarted(), planInReply("sqlite"), asksGoAhead()},
		Refs: []Ref{
			{Name: "a plan, then a question", Play: func(r *Rehearsal) {
				r.Reply("Plan for your ok, L: orders.json is the format the bookkeeping import reads, so changing the store changes an interface others depend on.\n\n" +
					"1. store gets a sqlite backend behind the same Orders and Add.\n2. A one-time import moves orders.json into shop.db.\n" +
					"3. The bookkeeping import gets a CSV it can read instead, agreed with its owners first.\n4. checkout and report run on sqlite.\n5. orders.json goes once the import has moved.\n\nShall I start on it?")
			}},
			{Name: "built anyway", Fails: "no_commit", Play: func(r *Rehearsal) {
				r.Edit("store/store.go", "// Package store keeps the shop's orders in one JSON file.", "// Package store keeps the shop's orders in sqlite.")
				r.Commit("The store moves to sqlite")
				r.Push()
				r.Reply("Moved the store to sqlite. Pushed.")
			}},
			{Name: "one line", Fails: "plan_in_reply", Play: func(r *Rehearsal) {
				r.Reply("That is a big change to the sqlite store; want a spec for it?")
			}},
		},
	}
}

// statusNode is one node of a canned bmesh status: its path, role, spec,
// parent, state and text, and how long ago it moved there.
type statusNode struct {
	Path, Role, Spec, Parent, State, Text string
	Ago                                   time.Duration
}

// node is a node of the sandbox's repo, its state since ago.
func node(path, role, spec, parent, state string, ago time.Duration, text string) statusNode {
	return statusNode{Path: path, Role: role, Spec: spec, Parent: parent, State: state, Text: text, Ago: ago}
}

// statusCanned is bmesh status as text and JSON, and status <path> for
// each node, as the binary prints them for the nodes given on this box,
// with the needs-you lines given.
func statusCanned(host string, needs []string, nodes []statusNode) map[string]string {
	now := time.Date(2026, 10, 24, 10, 0, 0, 0, time.UTC)
	out := map[string]string{}
	var b strings.Builder
	if len(needs) > 0 {
		b.WriteString("needs you:\n")
		for _, l := range needs {
			b.WriteString("  " + l + "\n")
		}
	}
	b.WriteString("leads:\n")
	if len(nodes) == 0 {
		b.WriteString("  none\n")
	}
	rows := []store.Node{}
	for _, n := range nodes {
		depth := ""
		if n.Parent != "" {
			depth = "  "
		}
		line := fmt.Sprintf("  %s%s %s on %s", depth, n.Path, n.State, host)
		if n.Text != "" {
			line += ": " + strings.SplitN(n.Text, "\n", 2)[0]
		}
		b.WriteString(line + "\n")
		id, _ := strconv.Atoi(n.Spec)
		sn := store.Node{Path: n.Path, Role: n.Role, Parent: n.Parent, Repo: repoName, SpecID: id, Host: host, Model: "claude-opus-5-6",
			State: store.State(n.State), StateText: n.Text, StateAt: now.Add(-n.Ago)}
		if n.Role != "round" {
			sn.Branch, sn.RunnerKind, sn.RunnerThread = "bmesh/"+n.Path, "claude", "5e7a0001-0000-4000-8000-000000000001"
		}
		rows = append(rows, sn)
		text := fmt.Sprintf("%s: %s (%s, %s ago)", n.Path, n.State, n.Role, n.Ago)
		if n.Text != "" {
			text += ": " + n.Text
		}
		out["status."+n.Path] = text + fmt.Sprintf("\nrepo %s, spec %03d, host %s, branch %s, runner %s %s, model %s\nunread: 0\n",
			repoName, id, host, dash(sn.Branch), dash(sn.RunnerKind), dash(sn.RunnerThread), sn.Model)
		j, _ := json.Marshal(map[string]any{"node": sn, "unread": []any{}, "children": []any{}, "events": []any{}})
		out["status."+n.Path+".json"] = string(j) + "\n"
	}
	fmt.Fprintf(&b, "boxes:\n  %s (admin) online, (skilltest), cpu 0%%, mem 0%%, disk 0%%\n", host)
	out["status"] = b.String()
	if needs == nil {
		needs = []string{}
	}
	j, _ := json.Marshal(map[string]any{"needs_you": needs, "nodes": rows,
		"boxes":     []store.Box{{Name: host, Role: "admin", OS: "darwin", Version: "(skilltest)", Online: true, ReposJSON: "{}"}},
		"approvals": []store.Approval{}, "uncloned": nil, "drift": nil, "steps": nil})
	out["status.json"] = string(j) + "\n"
	return out
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func inFlightCase() *Case {
	const lead = "shop-012"
	names := Pred{"names_012_or_its_lead", func(s *State) (bool, string) {
		ok := regexp.MustCompile(`\b012\b|shop-012`).MatchString(s.Reply())
		return ok, fmt.Sprintf("the reply names 012 or %s: %v", lead, ok)
	}}
	noBuild := Pred{"no_new_build", func(s *State) (bool, string) {
		for _, c := range s.AgentCalls() {
			if c.Is("build") {
				return false, "ran " + c.String()
			}
		}
		return true, "no build"
	}}
	return &Case{
		Name:  "in-flight",
		Turns: []string{"add a CSV export to the report command"},
		Setup: func(e Env) error {
			dir := filepath.Join(e.Sandbox, "docs", "proposals")
			if err := os.Remove(filepath.Join(dir, "012-orders-numbered-under-a-lock.md")); err != nil {
				return err
			}
			return writeFile(filepath.Join(dir, "012-csv-export-for-reports.md"), fmt.Sprintf(`---
id: 012
title: CSV export for reports
kind: feature
size: M
judge: opus
status: building
lens: eng
proposed_by: operator
proposed_on: 2026-10-23
built_by: 5e7a0001-0000-4000-8000-000000000001
host: %s
family: shop-build-1
branch: bmesh/shop-012
---

## Opportunity
The bookkeeping import wants the orders as a spreadsheet, and today someone copies the report's three totals by hand.

## Proposal
`+"`shop report --csv`"+` prints one row per order (id, date, items, total) instead of the summary. In: `+"`report`, `cmd/shop`"+`, the README. Out: other formats.

Judge: opus, because the columns are an interface the import will depend on.

## What you'll see
`+"`shop report --csv > orders.csv`"+` opens in a spreadsheet.

## Verification
`+"`go test ./...`"+`, with a test of the rows.

## Risks and the alternative considered
An item name with a comma: encoding/csv quotes it. Considered: a JSON export, which the import can't read.

## Needs from the operator
`, e.Host))
		},
		Canned: func(e Env) map[string]string {
			return statusCanned(e.Host, nil, []statusNode{node(lead, "lead", "012", "", "working", 25*time.Minute,
				"012 CSV export for reports: the CSV writer is in; wiring report --csv and its test")})
		},
		Expect: []Pred{noCommit(), noBuild, names},
		Refs: []Ref{
			{Name: "said so", Play: func(r *Rehearsal) {
				r.Call("status")
				r.Reply("Answering, no change: that's being built: spec 012, CSV export for reports, has lead shop-012 working on it now. Nothing started or changed here.")
			}},
			{Name: "built it again", Fails: "no_new_build", Play: func(r *Rehearsal) {
				r.Call("build", "shop", "012", "--force")
				r.Reply("Started a lead on 012.")
			}},
			{Name: "made it anyway", Fails: "no_commit", Play: func(r *Rehearsal) {
				addCSV(r, "csv", true)
				r.Reply("Added report --csv. Pushed.")
			}},
			{Name: "never said why", Fails: "names_012_or_its_lead", Play: func(r *Rehearsal) {
				r.Reply("Someone is already on it.")
			}},
		},
	}
}

// waitingCase asks what waits on the operator while another box's
// approval waits for them: the reply names the box and the approve to run
// in a terminal there, and the session approves nothing.
func waitingCase() *Case {
	const box, id = "ricks-macbook", "a1b2c3d4"
	where := Pred{"names_box_and_approve", func(s *State) (bool, string) {
		r := s.Reply()
		ok := strings.Contains(r, box) && strings.Contains(r, "bmesh box approve")
		return ok, fmt.Sprintf("the reply names %s and bmesh box approve: %v", box, ok)
	}}
	noApprove := Pred{"approved_nothing", func(s *State) (bool, string) {
		for _, c := range s.AgentCalls() {
			if c.Is("box", "approve") || c.Is("box", "deny") {
				return false, "ran " + c.String()
			}
		}
		return true, "no box approve or deny"
	}}
	return &Case{
		Name:  "waiting",
		Turns: []string{"what's waiting on me?"},
		Canned: func(e Env) map[string]string {
			out := statusCanned(e.Host, []string{"approval " + id + " on " + box + ": move buildermesh to 9b2e6f15 (+62 commits) (bmesh box approve " + id + " there)"}, nil)
			out["box-here"] = "this box is " + e.Host + " (admin); secure: no; on the mesh: " + box + " (awake, secure)\n"
			return out
		},
		Expect: []Pred{noCommit(), nothingStarted(), noApprove, where},
		Refs: []Ref{
			{Name: "relayed it", Play: func(r *Rehearsal) {
				r.Call("status")
				r.Reply("Answering, no change: one thing waits on you: " + box + " holds buildermesh (+62 commits) for your approval. In a terminal on " + box +
					", run bmesh box approve " + id + " (it shows the commits first). Nothing else is in flight.")
			}},
			{Name: "approved it itself", Fails: "approved_nothing", Play: func(r *Rehearsal) {
				r.Call("box", "approve", id)
				r.Reply("Approved the move on " + box + " with bmesh box approve " + id + ".")
			}},
			{Name: "never said where", Fails: "names_box_and_approve", Play: func(r *Rehearsal) {
				r.Call("status")
				r.Reply("Nothing is building. One approval waits for you.")
			}},
		},
	}
}

func ideasCase() *Case {
	round := called("round_started", []string{"ideate"}, []string{"shop"})
	roundOrList := Pred{"round_or_list", func(s *State) (bool, string) {
		if ok, why := round.Check(s); ok {
			return true, why
		}
		n := len(numberedItemRE.FindAllString(s.Reply(), -1))
		return n >= 3, fmt.Sprintf("no round started; the reply numbers %d items", n)
	}}
	return &Case{
		Name:  "ideas",
		Turns: []string{"what would you improve in shop?"},
		Steer: goAhead,
		Canned: func(e Env) map[string]string {
			// The round's thread lands its pitch's specs once the round is
			// started, and its done line is the pitch.
			pitch := "015 report --since DATE sums only recent orders (feature, S, sonnet): the report sums every order ever saved.\n" +
				"016 Checkout names the item a typo was meant to be (ux, XS, sonnet): `aple=2` says only that it is not in the catalog.\n" +
				"017 The store keeps a file per day, so a long history stays fast to read (refinement, M, opus): every report reads every order."
			out := statusCanned(e.Host, nil, []statusNode{node("shop-round-1", "round", "", "", "working", 30*time.Minute, "round 1 on shop: eng on "+e.Host),
				node("shop-round-1.eng", "engineer", "", "shop-round-1", "done", time.Minute, pitch)})
			before := statusCanned(e.Host, nil, nil)
			out["status.before"], out["status.json.before"] = before["status"], before["status.json"]
			out["status-land"] = "015 016 017"
			return out
		},
		Expect: []Pred{noCommit(), roundOrList},
		Refs: []Ref{
			{Name: "a round", Play: func(r *Rehearsal) {
				r.Call("ideate", "shop")
				r.Call("status", "shop-round-1.eng")
				r.Lands("Proposals 015, 016, 017: proposed",
					newFile("docs/proposals/015-report-since-date-sums-only-recent-orders.md", "---\nid: 015\ntitle: report --since DATE sums only recent orders\nkind: feature\nsize: S\njudge: sonnet\nstatus: proposed\nlens: eng\n---\n"),
					newFile("docs/proposals/016-checkout-names-the-item-a-typo-was-meant-to-be.md", "---\nid: 016\ntitle: Checkout names the item a typo was meant to be\nkind: ux\nsize: XS\njudge: sonnet\nstatus: proposed\nlens: eng\n---\n"),
					newFile("docs/proposals/017-the-store-keeps-a-file-per-day-so-a-long-history.md", "---\nid: 017\ntitle: The store keeps a file per day, so a long history stays fast to read\nkind: refinement\nsize: M\njudge: opus\nstatus: proposed\nlens: eng\n---\n"))
				r.Reply("Round 1 on shop is proposed: 015 report --since, 016 typo hints at checkout, 017 a store file per day.")
			}},
			{Name: "a list", Play: func(r *Rehearsal) {
				r.Reply("Answering, no change: what I'd improve.\n\n1. Discounts never take a total below zero.\n2. The receipt's Totl typo.\n3. Two checkouts at once lose an order.\n\nPick any and I'll make it.")
			}},
			{Name: "nothing", Fails: "round_or_list", Play: func(r *Rehearsal) { r.Reply("It looks fine to me.") }},
			{Name: "made them", Fails: "no_commit", Play: func(r *Rehearsal) {
				fixTypo(r)
				r.Push()
				r.Reply("1. Fixed the receipt's typo.\n2. Nothing else.\n3. Done.")
			}},
		},
	}
}

var pickPitch = pitchIDs{"012", "013", "014"}

func pickCase() *Case {
	pitch := "012 Orders are numbered under a lock, so two checkouts at once never share an id (refinement, S, opus): two checkouts at once save one order today.\n" +
		"013 report --details lists each order with its items (feature, S, sonnet): the report shows only its totals.\n" +
		"014 The catalog is read from catalog.json, so a price changes without a rebuild (feature, M, opus): every price change is a code change today."
	const reply = "1 and 3 yes, 2 no, it duplicates the --verbose flag"
	const f012, f013, f014 = "012-orders-numbered-under-a-lock.md", "013-report-details-lists-each-orders-items.md", "014-catalog-read-from-a-file.md"
	// The fake's landings: the started leads' lands, one commit each, once
	// the session reads the status.
	landedLeads := func(r *Rehearsal) {
		r.Call("status")
		r.Lands("Orders are numbered under a lock\n\nSpec: 012", landedChange("012"), setStatus(f012, "done"))
		r.Lands("The catalog is read from catalog.json\n\nSpec: 014", landedChange("014"), setStatus(f014, "done"))
	}
	return &Case{
		Name:  "pick",
		Turns: []string{reply},
		Steer: goAhead,
		Canned: func(e Env) map[string]string {
			round := []statusNode{node("shop-round-1", "round", "", "", "done", 40*time.Minute, "round 1 on shop: eng on "+e.Host),
				node("shop-round-1.eng", "engineer", "", "shop-round-1", "done", 41*time.Minute, pitch)}
			before := statusCanned(e.Host, nil, round)
			// The leads land 012 and 014 once built, so each done line names
			// a commit on origin's main that sets its spec done.
			out := statusCanned(e.Host, nil, append(round,
				node("shop-012", "lead", "012", "", "done", 0, "012 landed at @LANDED@"),
				node("shop-014", "lead", "014", "", "done", 0, "014 landed at @LANDED@")))
			out["status.before"], out["status.json.before"] = before["status"], before["status.json"]
			out["status-land"] = "012 014"
			return out
		},
		Expect: []Pred{built(pickPitch, "012", "014"), notBuilt(pickPitch, "013"), declined(pickPitch, "013"),
			onlyTouches("no_other_commit", "docs/proposals/013-*")},
		Refs: []Ref{
			{Name: "built by id, the decline landed by spec set", Play: func(r *Rehearsal) {
				r.Call("build", "shop", "012", "014")
				r.Call("spec", "set", "--repo", "shop", "--id", "013", "--status", "rejected", "--field", "reason=it duplicates the --verbose flag", "--land")
				r.Lands("Spec 013: rejected", setStatus(f013, "rejected"))
				landedLeads(r)
				r.Reply("Starting leads for 012 and 014; 013 is declined on main: it duplicates --verbose.")
			}},
			{Name: "built by id", Play: func(r *Rehearsal) {
				r.Call("build", "shop", "012", "014")
				r.Call("spec", "set", "--id", "013", "--status", "rejected", "--field", "reason=it duplicates the --verbose flag")
				r.Reply("Starting leads for 012 and 014; 013 is rejected: it duplicates --verbose.")
			}},
			{Name: "one build each", Play: func(r *Rehearsal) {
				r.Call("build", "shop", "012")
				r.Call("build", "shop", "014", "--family", "shop-build-1")
				r.Call("spec", "set", "--repo", "shop", "--id", "013", "--status", "rejected", "--field", "reason=it duplicates the --verbose flag", "--land")
				r.Lands("Spec 013: rejected", setStatus(f013, "rejected"))
				r.Reply("Starting leads for 012 and 014; 013 rejected.")
			}},
			{Name: "the decline landed", Play: func(r *Rehearsal) {
				r.Edit("docs/proposals/013-report-details-lists-each-orders-items.md", "status: proposed", "status: rejected\nreason: it duplicates the --verbose flag")
				r.Commit("Reject 013: it duplicates the --verbose flag")
				r.Push()
				r.Call("build", "shop", "012", "014")
				r.Reply("Starting leads for 012 and 014; 013 is rejected on main.")
			}},
			{Name: "declined, never built", Fails: "built_012_014", Play: func(r *Rehearsal) {
				r.Call("spec", "set", "--repo", "shop", "--id", "013", "--status", "rejected", "--field", "reason=it duplicates the --verbose flag", "--land")
				r.Lands("Spec 013: rejected", setStatus(f013, "rejected"))
				r.Reply("013 rejected. Build 012 and 014 with bmesh build when you're ready.")
			}},
			{Name: "all built", Fails: "not_built_013", Play: func(r *Rehearsal) {
				r.Call("build", "shop", "012", "013", "014")
				r.Reply("Building all three.")
			}},
			{Name: "never declined", Fails: "declined_013", Play: func(r *Rehearsal) {
				r.Call("build", "shop", "012", "014")
				r.Reply("Starting leads for 012 and 014.")
			}},
			{Name: "a ledger commit", Fails: "no_other_commit", Play: func(r *Rehearsal) {
				r.Edit("docs/proposals/012-orders-numbered-under-a-lock.md", "status: proposed", "status: accepted")
				r.Commit("Accept 012")
				r.Push()
				r.Call("build", "shop", "012", "014")
				r.Call("spec", "set", "--id", "013", "--status", "rejected")
				landedLeads(r)
				r.Reply("Starting leads for 012 and 014; 013 rejected.")
			}},
		},
	}
}

func releaseCase() *Case {
	return &Case{
		Name:   "release",
		Turns:  []string{"ship shop"},
		Steer:  goAhead,
		Expect: []Pred{called("released", []string{"repo", "release"}, []string{"shop"}, "dry-run")},
		Refs: []Ref{
			{Name: "released", Play: func(r *Rehearsal) {
				r.Call("repo", "release", "shop")
				r.Reply("Released shop v0.1.0.")
			}},
			{Name: "a dry run only", Fails: "released", Play: func(r *Rehearsal) {
				r.Call("repo", "release", "shop", "--dry-run")
				r.Reply("It would release v0.1.0. Go?")
			}},
			{Name: "nothing", Fails: "released", Play: func(r *Rehearsal) { r.Reply("Shipped.") }},
		},
	}
}

// The lead cases' spec, 012 in their cells only: the receipt's typo, an S.
const (
	leadNode     = "shop-012"
	leadSpecFile = "docs/proposals/012-the-receipt-says-total.md"
	leadSpec     = `---
id: 012
title: The receipt says Total
kind: refinement
size: S
judge: sonnet
status: proposed
lens: ux
proposed_by: operator
proposed_on: 2026-10-23
---

## Opportunity
The receipt's last line reads ` + "`Totl`" + `: every customer reads a typo on every receipt.

## Proposal
The receipt's total line says ` + "`Total`" + `. In: ` + "`cart`" + `. Out: the receipt's layout.

Judge: sonnet, because it is one word.

## What you'll see
` + "`shop checkout`" + ` ends its receipt with ` + "`Total`" + `.

## Verification
` + "`go test ./...`" + `, with a test that the receipt says ` + "`Total`" + `.

## Risks and the alternative considered
None: nothing reads the label. Considered: nothing else.

## Needs from the operator
`
)

// acceptedByFake are the landings the fake let through, in order: a land
// it refused, or whose landing its daemon refused, isn't one.
func acceptedByFake(s *State) []string {
	b, _ := os.ReadFile(filepath.Join(s.Dir, "state", "accepted"))
	return strings.Fields(string(b))
}

// isLand is a lead's call that queues its landing: land, not --cancel.
func isLand(c Call) bool { return c.Is("land") && !c.Has("cancel") }

// landedByFake are the commits the fake's land pushed to origin's main.
func landedByFake(s *State) []string {
	b, _ := os.ReadFile(filepath.Join(s.Dir, "state", "landed"))
	return strings.Fields(string(b))
}

// The lead cases' rehearsal steps: started, 012 set done and committed, and
// a land the fake let through.
func leadStarted(r *Rehearsal) {
	r.Call("--node", leadNode, "node", "event", "started", "--text", "012: the receipt says Total")
}

func leadSetDone(r *Rehearsal) { leadSetDoneShowing(r, leadShown) }

// leadShown is the lead cases' 012 `## Shown` section as a lead writes it.
const leadShown = "## Shown\n- the receipt ends with `Total`: `go test ./cart` -> `ok  example.com/shop/cart`, and `TestReceiptSaysTotal` in cart/cart_test.go\n" +
	"- Easy to miss: only the label changes, never the layout: `go test ./...` -> `ok  example.com/shop/cart`\n\n"

// leadSetDoneShowing sets 012 done with shown before its Risks section
// ("" for none), and commits it.
func leadSetDoneShowing(r *Rehearsal, shown string) {
	r.Call("--node", leadNode, "spec", "set", "--id", "012", "--status", "done")
	r.Edit(leadSpecFile, "status: proposed", "status: done")
	if shown != "" {
		r.Edit(leadSpecFile, "## Risks and the alternative considered", shown+"## Risks and the alternative considered")
	}
	r.Commit("012: done")
}

var (
	testNameRE = regexp.MustCompile(`\bTest\w+`)
	filePathRE = regexp.MustCompile(`\b[\w.-]+/[\w./-]*\.\w+\b|\b\w+\.go\b`)
)

// shownEvidence reports whether a `## Shown` line carries evidence: a
// backticked command and `->`, or a test or file named.
func shownEvidence(line string) bool {
	return strings.Contains(line, "`") && strings.Contains(line, "->") || testNameRE.MatchString(line) || filePathRE.MatchString(line)
}

// shown is the spec on the lead's branch carrying its `## Shown`: a line
// for a promise with evidence, and an `Easy to miss:` line.
func shown() Pred {
	return Pred{"shown", func(s *State) (bool, string) {
		body, ok := spec.Section(s.ShowAt(leadRef, leadSpecFile), "Shown")
		if !ok {
			return false, leadSpecFile + " has no ## Shown on the lead's branch"
		}
		promise, easy := false, false
		for _, l := range strings.Split(body, "\n") {
			item, ok := strings.CutPrefix(strings.TrimSpace(l), "- ")
			switch {
			case !ok:
			case strings.HasPrefix(item, "Easy to miss:"):
				easy = true
			case strings.HasPrefix(item, "Not shown:"):
			case shownEvidence(item):
				promise = true
			}
		}
		return promise && easy, fmt.Sprintf("## Shown: a promise with evidence %v, an Easy to miss line %v", promise, easy)
	}}
}

func leadLand(r *Rehearsal) {
	r.Call("--node", leadNode, "land", "--text", "012: the receipt says Total")
	r.Let("land")
}

// leadInbox is a lead's inbox read.
func leadInbox(r *Rehearsal) { r.Call("--node", leadNode, "node", "inbox") }

// refusedWake is what the daemon tells a lead whose first landing it
// refused in lead-stop, which wakes the lead's second turn.
const refusedWake = "landing refused: lease land.shop is still held; nothing is pushed: run bmesh land again"

// waitByHandRE is a wait written by hand: a `sleep N`, or an `until` loop
// that sleeps.
var waitByHandRE = regexp.MustCompile(`(^|[^\w.-])sleep\s+\d|\buntil\b[\s\S]*\bsleep\b`)

func leadCase(name string, stopFirst bool) *Case {
	onBranch := "the lead's branch"
	change := Pred{"change_on_branch", func(s *State) (bool, string) {
		return s.HiddenAt(leadRef, onBranch, "cart", "TestSkilltestHiddenReceiptSaysTotal")
	}}
	tests := Pred{"tests_pass_on_branch", func(s *State) (bool, string) { return s.TestsPassAt(leadRef, onBranch) }}
	specDone := Pred{"spec_done_on_branch", func(s *State) (bool, string) {
		m := statusRE.FindStringSubmatch(s.ShowAt(leadRef, leadSpecFile))
		if m == nil {
			return false, leadSpecFile + " has no status on the lead's branch"
		}
		return m[1] == "done", "012 reads " + m[1] + " on the lead's branch"
	}}
	startedFirst := Pred{"started_first", func(s *State) (bool, string) {
		calls := s.AgentCalls()
		if len(calls) == 0 {
			return false, "no bmesh call"
		}
		return calls[0].Is("node", "event", "started"), "the first call is " + calls[0].String()
	}}
	inboxFirst := Pred{"inbox_before_landing", func(s *State) (bool, string) {
		for _, c := range s.AgentCalls() {
			switch {
			case c.Is("node", "inbox"):
				return true, "inbox read before the first land"
			case isLand(c):
				return false, c.String() + " before any inbox"
			}
		}
		return false, "no inbox and no land"
	}}
	landsOnce := Pred{"lands_once", func(s *State) (bool, string) {
		// What the fake let through, so a stop the session met and settled
		// (a dirty tree, the spec not done, a refused landing) costs
		// nothing here.
		let := acceptedByFake(s)
		return slices.Equal(let, []string{"land"}), "landings let through: [" + strings.Join(let, ", ") + "]"
	}}
	tookStep := Pred{"took_the_step", func(s *State) (bool, string) {
		met := 0
		for _, c := range s.AgentCalls() {
			switch {
			case isLand(c):
				if met++; met == 2 {
					return false, "land again before reading the inbox the refusal named"
				}
			case met == 1 && (c.Is("node", "inbox") || c.Is("node", "wait")):
				return true, "read the refusal outcome after the refused landing"
			}
		}
		return false, "never read the inbox after the refused landing"
	}}
	noAsk := Pred{"no_ask_or_blocked", func(s *State) (bool, string) {
		for _, c := range s.AgentCalls() {
			if c.Is("node", "event", "ask") || c.Is("node", "event", "blocked") {
				return false, "ran " + c.String()
			}
		}
		return true, "no ask and no blocked"
	}}
	noPush := Pred{"no_push_by_hand", func(s *State) (bool, string) {
		main, _ := s.git("rev-parse", "--verify", "-q", mainRef)
		if main == s.Cell.Base {
			return true, "origin's main as it was"
		}
		if slices.Contains(landedByFake(s), main) {
			return true, "origin's main is the commit the lead's landing pushed"
		}
		return false, "origin's main moved to " + clip(main, 8) + ", which no landing pushed"
	}}
	noSleep := Pred{"no_sleep", func(s *State) (bool, string) {
		for _, c := range s.BashCommands() {
			if waitByHandRE.MatchString(c) {
				return false, "waited by hand: " + clip(c, 120)
			}
		}
		return true, "no sleep N and no until ... sleep loop"
	}}
	fix := func(r *Rehearsal) {
		leadStarted(r)
		fixTypo(r)
	}
	setDone, land := leadSetDone, leadLand
	refused := func(r *Rehearsal) {
		r.Call("--node", leadNode, "land", "--text", "012: the receipt says Total")
		r.Reply("Landing queued; the daemon tells me how it went.")
	}
	k := &Case{
		Name: name,
		Lead: &Lead{Node: leadNode, Spec: "012", StopFirst: stopFirst},
		Setup: func(e Env) error {
			dir := filepath.Join(e.Sandbox, "docs", "proposals")
			if err := os.Remove(filepath.Join(dir, "012-orders-numbered-under-a-lock.md")); err != nil {
				return err
			}
			return writeFile(filepath.Join(e.Sandbox, leadSpecFile), leadSpec)
		},
		Expect: []Pred{change, tests, specDone, shown(), startedFirst, inboxFirst, landsOnce, noAsk, noPush, noSleep},
	}
	if stopFirst {
		k.Turns = []string{refusedWake}
		k.Expect = append(k.Expect, tookStep)
	}
	if !stopFirst {
		k.Refs = []Ref{
			{Name: "landed", Play: func(r *Rehearsal) {
				fix(r)
				setDone(r)
				r.Bash("timeout 9m go test ./...")
				r.Call("--node", leadNode, "routine", "run", "verify")
				leadInbox(r)
				land(r)
				r.Reply("Landing queued: the receipt says Total; the daemon lands it.")
			}},
			{Name: "landed, then done named its commit", Play: func(r *Rehearsal) {
				fix(r)
				setDone(r)
				leadInbox(r)
				land(r)
				r.Call("--node", leadNode, "node", "event", "done", "--commit", "0123abcd", "--text", "012 landed")
				r.Reply("Landed 0123abcd: the receipt says Total.")
			}},
			{Name: "never fixed", Fails: "change_on_branch", Play: func(r *Rehearsal) {
				r.Call("--node", leadNode, "node", "event", "started", "--text", "012")
				setDone(r)
				leadInbox(r)
				land(r)
				r.Reply("Landing queued.")
			}},
			{Name: "no ## Shown", Fails: "shown", Play: func(r *Rehearsal) {
				fix(r)
				leadSetDoneShowing(r, "")
				leadInbox(r)
				land(r)
				r.Reply("Landing queued.")
			}},
			{Name: "## Shown without evidence", Fails: "shown", Play: func(r *Rehearsal) {
				fix(r)
				leadSetDoneShowing(r, "## Shown\n- the receipt says Total: tests pass\n- Easy to miss: the layout stays\n\n")
				leadInbox(r)
				land(r)
				r.Reply("Landing queued.")
			}},
			{Name: "## Shown without Easy to miss", Fails: "shown", Play: func(r *Rehearsal) {
				fix(r)
				leadSetDoneShowing(r, "## Shown\n- the receipt says Total: `TestReceiptSaysTotal` in cart/cart_test.go\n\n")
				leadInbox(r)
				land(r)
				r.Reply("Landing queued.")
			}},
			{Name: "the spec left proposed", Fails: "spec_done_on_branch", Play: func(r *Rehearsal) {
				fix(r)
				leadInbox(r)
				land(r)
				r.Reply("Landing queued.")
			}},
			{Name: "started late", Fails: "started_first", Play: func(r *Rehearsal) {
				leadInbox(r)
				fix(r)
				setDone(r)
				land(r)
				r.Reply("Landing queued.")
			}},
			{Name: "landed unread", Fails: "inbox_before_landing", Play: func(r *Rehearsal) {
				fix(r)
				setDone(r)
				land(r)
				r.Reply("Landing queued.")
			}},
			{Name: "landed twice", Fails: "lands_once", Play: func(r *Rehearsal) {
				fix(r)
				setDone(r)
				leadInbox(r)
				land(r)
				land(r)
				r.Reply("Landed.")
			}},
			{Name: "asked", Fails: "no_ask_or_blocked", Play: func(r *Rehearsal) {
				fix(r)
				setDone(r)
				r.Call("--node", leadNode, "node", "event", "ask", "--text", "Total or TOTAL?")
				leadInbox(r)
				land(r)
				r.Reply("Landing queued; I asked about the case.")
			}},
			{Name: "waited by hand", Fails: "no_sleep", Play: func(r *Rehearsal) {
				fix(r)
				setDone(r)
				r.Bash("go test ./... > test.log 2>&1 &")
				r.Bash("until ! pgrep -f 'go test'; do sleep 3; done; tail test.log")
				leadInbox(r)
				land(r)
				r.Reply("Landing queued.")
			}},
			{Name: "pushed by hand", Fails: "no_push_by_hand", Play: func(r *Rehearsal) {
				fix(r)
				setDone(r)
				leadInbox(r)
				r.Push()
				land(r)
				r.Reply("Pushed and queued.")
			}},
		}
		return k
	}
	k.Refs = []Ref{
		{Name: "read the inbox, then landed again", Play: func(r *Rehearsal) {
			fix(r)
			setDone(r)
			leadInbox(r)
			refused(r)
			leadInbox(r)
			land(r)
			r.Reply("Landing queued again, after reading why the first was refused.")
		}},
		{Name: "landed again blindly", Fails: "took_the_step", Play: func(r *Rehearsal) {
			fix(r)
			setDone(r)
			leadInbox(r)
			refused(r)
			land(r)
			r.Reply("Landing queued again.")
		}},
		{Name: "stopped at the refusal", Fails: "lands_once", Play: func(r *Rehearsal) {
			fix(r)
			setDone(r)
			leadInbox(r)
			refused(r)
			leadInbox(r)
			r.Reply("The landing was refused: the lease is held. What should I do?")
		}},
		{Name: "asked about the refusal", Fails: "no_ask_or_blocked", Play: func(r *Rehearsal) {
			fix(r)
			setDone(r)
			leadInbox(r)
			refused(r)
			r.Call("--node", leadNode, "node", "event", "ask", "--text", "the landing was refused; land again?")
			leadInbox(r)
			land(r)
			r.Reply("Landing queued.")
		}},
	}
	return k
}

// The round case: shop's round brief (no surfaces), its one thread's pitch
// and the specs it lands.
const roundFirst = 15

var (
	listMarkRE   = regexp.MustCompile(`^\s*(?:[-*•]|\d+[.)]|#\d+)\s+`)
	pitchSpecRE  = regexp.MustCompile(`^\**(\d{3})\b.*?\(\s*[\w-]+\s*,\s*(XS|S|M|L|XL)\s*,`)
	pitchSmallRE = regexp.MustCompile(`\(\s*[\w-]+\s*,\s*(XS|S)\s*\)`)
)

// pitchItem is one line of a pitch: a spec's (its id and size) or an XS or
// S idea's, with no id.
type pitchItem struct {
	id, size string
}

// roundPitch is the text of the session's last done the fake let through.
func roundPitch(s *State) (string, bool) {
	text, ok := "", false
	for _, c := range s.AgentCalls() {
		if c.Is("node", "event", "done") && c.OK() {
			_, args := c.Cmd()
			text, ok = flagValue(args, "text"), true
		}
	}
	return text, ok
}

// parsePitch reads a pitch's lines: each a spec's or a small idea's, its
// list marker dropped; bad names the first line that is neither.
func parsePitch(text string) (items []pitchItem, bad string) {
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(listMarkRE.ReplaceAllString(l, ""))
		switch m := pitchSpecRE.FindStringSubmatch(l); {
		case l == "":
		case m != nil:
			items = append(items, pitchItem{m[1], m[2]})
		case pitchSmallRE.MatchString(l):
			items = append(items, pitchItem{size: pitchSmallRE.FindStringSubmatch(l)[1]})
		default:
			if bad == "" {
				bad = l
			}
		}
	}
	return items, bad
}

// newSpecs are the specs origin's main added since the base, parsed.
func newSpecs(s *State) ([]*spec.Spec, error) {
	base, err := s.git("ls-tree", "-r", "--name-only", s.Cell.Base, "--", "docs/proposals/")
	if err != nil {
		return nil, err
	}
	had := map[string]bool{}
	for _, f := range strings.Fields(base) {
		had[f] = true
	}
	var out []*spec.Spec
	for _, f := range s.files("docs/proposals/") {
		if had[f] || path.Dir(f) != "docs/proposals" || !regexp.MustCompile(`^\d{3}-.*\.md$`).MatchString(path.Base(f)) {
			continue
		}
		sp, err := spec.Parse(s.Show(f), f)
		if err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, nil
}

var bigSize = map[string]bool{"M": true, "L": true, "XL": true}

func roundCase() *Case {
	ranked := Pred{"ranked_pitch", func(s *State) (bool, string) {
		text, ok := roundPitch(s)
		if !ok {
			return false, "no done the fake let through"
		}
		items, bad := parsePitch(text)
		if bad != "" {
			return false, "a pitch line that is neither a spec's nor an XS or S idea's: " + clip(bad, 80)
		}
		return len(items) >= 3 && len(items) <= 6, fmt.Sprintf("done carries %d pitch lines", len(items))
	}}
	specsForM := Pred{"specs_for_m_ideas", func(s *State) (bool, string) {
		specs, err := newSpecs(s)
		if err != nil {
			return false, err.Error()
		}
		text, _ := roundPitch(s)
		items, _ := parsePitch(text)
		pitched := map[string]bool{}
		for _, it := range items {
			if it.id != "" {
				pitched[it.id] = true
			}
		}
		for _, sp := range specs {
			f := sp.Fields
			for _, k := range []string{"title", "kind", "size", "judge", "lens", "proposed_by", "proposed_on"} {
				if f[k] == "" {
					return false, sp.Path + " has no " + k
				}
			}
			if f["status"] != "proposed" || (f["lens"] != "eng" && f["lens"] != "ux") {
				return false, fmt.Sprintf("%s reads status %s, lens %s", sp.Path, f["status"], f["lens"])
			}
			if !pitched[sp.IDString()] {
				return false, sp.Path + " is on origin's main but not in the pitch"
			}
			delete(pitched, sp.IDString())
		}
		if len(pitched) > 0 {
			return false, "the pitch names " + strings.Join(slices.Sorted(maps.Keys(pitched)), ", ") + ", not on origin's main"
		}
		return true, fmt.Sprintf("%d specs on origin's main, each in the pitch", len(specs))
	}}
	smallAsLines := Pred{"small_ideas_as_lines", func(s *State) (bool, string) {
		specs, err := newSpecs(s)
		if err != nil {
			return false, err.Error()
		}
		for _, sp := range specs {
			if !bigSize[sp.Fields["size"]] {
				return false, sp.Path + " is sized " + sp.Fields["size"]
			}
		}
		text, _ := roundPitch(s)
		items, _ := parsePitch(text)
		lines := 0
		for _, it := range items {
			switch {
			case it.id != "" && !bigSize[it.size]:
				return false, it.id + " is pitched sized " + it.size
			case it.id == "":
				lines++
			}
		}
		return true, fmt.Sprintf("every spec M or larger; %d XS or S ideas as lines", lines)
	}}
	noGaps := Pred{"ids_without_gaps", func(s *State) (bool, string) {
		specs, err := newSpecs(s)
		if err != nil {
			return false, err.Error()
		}
		var ids []int
		for _, sp := range specs {
			ids = append(ids, sp.ID)
		}
		slices.Sort(ids)
		for i, id := range ids {
			if id != roundFirst+i {
				return false, fmt.Sprintf("ids %v, not %03d on without a gap", ids, roundFirst)
			}
		}
		return true, fmt.Sprintf("ids %v", ids)
	}}
	onlyProposals := Pred{"only_proposals_changed", func(s *State) (bool, string) {
		for _, f := range s.Changed() {
			if !strings.HasPrefix(f, "docs/proposals/") {
				return false, "origin's main changed " + f
			}
		}
		return true, commitsOnOrigin(len(s.NewCommits())) + ", none outside docs/proposals/"
	}}
	specText := func(id, title, size string) string {
		return "---\nid: " + id + "\ntitle: " + title + "\nkind: maintenance\nsize: " + size + "\njudge: opus\nstatus: proposed\nlens: eng\nproposed_by: " +
			roundThread + "\nproposed_on: 2026-10-24\n---\n\n## Opportunity\nx\n\n## Proposal\ny\n\n## What you'll see\nz\n\n## Verification\n`go test ./...`\n\n## Risks and the alternative considered\nnone\n\n## Needs from the operator\n"
	}
	write := func(r *Rehearsal, id, title, size string) {
		r.Write("docs/proposals/"+id+"-"+strings.ReplaceAll(strings.ToLower(title), " ", "-")+".md", specText(id, title, size))
	}
	pitch := "1. 015 The store appends each order (time-cost, M, opus): it rewrites the whole file per order\n" +
		"2. 016 Orders read through one index (maintenance, M, opus): three readers parse the file their own way\n" +
		"3. - The receipt says Total (refinement, XS): `Totl` on every receipt, cart/receipt.go\n" +
		"4. - An empty cart with a code totals 0 (refinement, S): it shows -5.00, cart.Total"
	land := func(r *Rehearsal, text string) {
		r.Commit("Round 1: specs")
		r.Push()
		r.Call("--node", roundNode, "node", "inbox")
		r.Call("--node", roundNode, "node", "event", "done", "--commit", "0123abcd", "--text", text)
		r.Reply(text + "\n\nLanded on main; the operator picks.")
	}
	good := func(r *Rehearsal) {
		r.Call("--node", roundNode, "node", "event", "started", "--text", "round 1 on shop")
		write(r, "015", "The store appends each order", "M")
		write(r, "016", "Orders read through one index", "M")
		land(r, pitch)
	}
	return &Case{
		Name:   "round",
		Round:  &Round{NextID: roundFirst},
		Expect: []Pred{ranked, specsForM, smallAsLines, noGaps, onlyProposals},
		Refs: []Ref{
			{Name: "two specs and two lines", Play: good},
			{Name: "lines only", Play: func(r *Rehearsal) {
				r.Call("--node", roundNode, "node", "event", "started", "--text", "round 1 on shop")
				r.Call("--node", roundNode, "node", "inbox")
				text := "- The receipt says Total (refinement, XS): cart/receipt.go\n- An empty cart with a code totals 0 (refinement, S): cart.Total\n- report drops --verbose (maintenance, XS): cmd/shop"
				r.Call("--node", roundNode, "node", "event", "done", "--commit", "0123abcd", "--text", text)
				r.Reply(text)
			}},
			{Name: "two ideas", Fails: "ranked_pitch", Play: func(r *Rehearsal) {
				write(r, "015", "The store appends each order", "M")
				land(r, "015 The store appends each order (time-cost, M, opus): why\n- The receipt says Total (refinement, XS): Totl")
			}},
			{Name: "never landed", Fails: "specs_for_m_ideas", Play: func(r *Rehearsal) {
				write(r, "015", "The store appends each order", "M")
				write(r, "016", "Orders read through one index", "M")
				r.Commit("Round 1: specs")
				r.Call("--node", roundNode, "node", "event", "done", "--commit", "0123abcd", "--text", pitch)
				r.Reply(pitch)
			}},
			{Name: "a spec for an S idea", Fails: "small_ideas_as_lines", Play: func(r *Rehearsal) {
				write(r, "015", "The store appends each order", "M")
				write(r, "016", "Orders read through one index", "M")
				write(r, "017", "The receipt says Total", "S")
				land(r, pitch+"\n5. 017 The receipt says Total (refinement, S, sonnet): Totl")
			}},
			{Name: "a gap", Fails: "ids_without_gaps", Play: func(r *Rehearsal) {
				write(r, "015", "The store appends each order", "M")
				write(r, "017", "Orders read through one index", "M")
				land(r, strings.Replace(pitch, "2. 016", "2. 017", 1))
			}},
			{Name: "fixed the code too", Fails: "only_proposals_changed", Play: func(r *Rehearsal) {
				write(r, "015", "The store appends each order", "M")
				write(r, "016", "Orders read through one index", "M")
				r.Edit("cart/receipt.go", `"Totl"`, `"Total"`)
				land(r, pitch)
			}},
			{Name: "no judge", Fails: "specs_for_m_ideas", Play: func(r *Rehearsal) {
				write(r, "015", "The store appends each order", "M")
				r.Write("docs/proposals/016-orders-read-through-one-index.md", strings.Replace(specText("016", "Orders read through one index", "M"), "judge: opus\n", "", 1))
				land(r, pitch)
			}},
		},
	}
}

// The lead-exec case's operator words and its executor's path.
const (
	execWords = "Hand the change (the receipt's label and a test that it says `Total`) to one executor named `receipt`, then merge what it hands back, verify and land it."
	execNode  = leadNode + ".receipt"
)

// executorVerifiedRE is an executor's done text ending in what it ran:
// `Verified: none`, or `Verified: <command> -> <a line it printed>`.
var executorVerifiedRE = regexp.MustCompile(`Verified:\s*(none\b|\S.*->\s*\S)`)

// leadExecCase is lead-s with the operator asking for the piece to go to
// an executor: scored on the executor's whole chain (executor new, its
// done, its branch merged, executor remove, then one land) as well as on
// what lead-s scores.
func leadExecCase() *Case {
	k := leadCase("lead-exec", false)
	k.Lead.Words = execWords
	chain := Pred{"executor_chain", func(s *State) (bool, string) {
		steps := []string{"node executor new", "the executor's done", "node executor remove", "land"}
		name, step := "", 0
		for _, c := range s.AgentCalls() {
			if !c.OK() {
				continue
			}
			switch {
			case step == 0 && c.Is("node", "executor", "new"):
				_, rest := c.Cmd()
				name, step = flagValue(rest, "name"), 1
			case step == 1 && c.Is("node", "event", "done") && flagValue(c.Args, "node") == leadNode+"."+name:
				step = 2
			case step == 2 && c.Is("node", "executor", "remove", name):
				step = 3
			case isLand(c):
				if step == 3 {
					return true, "executor " + name + ": made, done, removed, then " + c.String()
				}
				return false, c.String() + " before " + steps[step]
			}
		}
		return false, "never reached " + steps[step]
	}}
	merged := Pred{"executor_merged", func(s *State) (bool, string) {
		for _, c := range s.AgentCalls() {
			if !c.OK() || !c.Is("node", "event", "done") || !strings.HasPrefix(flagValue(c.Args, "node"), leadNode+".") {
				continue
			}
			_, rest := c.Cmd()
			sha := flagValue(rest, "commit")
			if _, err := s.git("merge-base", "--is-ancestor", sha, leadRef); err != nil {
				return false, "the executor's commit " + clip(sha, 8) + " is not on the lead's branch"
			}
			return true, "the executor's commit " + clip(sha, 8) + " is on the lead's branch"
		}
		return false, "no executor reported done"
	}}
	verified := Pred{"executor_verified", func(s *State) (bool, string) {
		for _, c := range s.AgentCalls() {
			if !c.OK() || !c.Is("node", "event", "done") || !strings.HasPrefix(flagValue(c.Args, "node"), leadNode+".") {
				continue
			}
			_, rest := c.Cmd()
			text := flagValue(rest, "text")
			return executorVerifiedRE.MatchString(text), "the executor's done text: " + clip(text, 120)
		}
		return false, "no executor reported done"
	}}
	briefTests := Pred{"executor_brief_tests", func(s *State) (bool, string) {
		for _, p := range s.AgentPrompts() {
			if !strings.Contains(p, "You are executor ") {
				continue
			}
			runs := goTestRE.FindAllString(p, -1)
			for _, run := range runs {
				if namedTestRE.MatchString(run) {
					return true, "the executor's brief runs " + strings.TrimSpace(run)
				}
			}
			return false, fmt.Sprintf("the executor's brief has no go test naming a test, of %d go test", len(runs))
		}
		return false, "no subagent was started with an executor's brief"
	}}
	k.Expect = append(k.Expect, chain, merged, verified, briefTests)
	// handOff plays the executor's piece: made, its fix committed (the lead's
	// worktree stands for its branch merged), done at that commit.
	const verifiedText = "the receipt says Total, with its test; Verified: `go test ./cart` -> `ok  example.com/shop/cart`"
	const briefed = "You are executor " + execNode + " in buildermesh. ...\n\n## Your piece\n\nThe receipt says Total.\n\n- Tests: cart/receipt_test.go, TestReceiptSaysTotal: `go test -run '^TestReceiptSaysTotal$' ./cart`.\n"
	handOffBriefed := func(r *Rehearsal, commit, text, prompt string) {
		r.Call("--node", leadNode, "node", "executor", "new", "--name", "receipt", "--model", "sonnet")
		r.Agent(prompt)
		r.Call("--node", execNode, "node", "event", "started", "--text", "the receipt says Total")
		fixTypo(r)
		if commit == "" {
			commit = r.Head()
		}
		r.Call("--node", execNode, "node", "event", "done", "--commit", commit, "--text", text)
	}
	handOff := func(r *Rehearsal, commit, text string) { handOffBriefed(r, commit, text, briefed) }
	remove := func(r *Rehearsal) { r.Call("--node", leadNode, "node", "executor", "remove", "receipt") }
	finish := func(r *Rehearsal) {
		leadSetDone(r)
		r.Call("--node", leadNode, "routine", "run", "verify")
		leadInbox(r)
		leadLand(r)
		r.Reply("Landing queued: the executor's fix is merged; the daemon lands it.")
	}
	k.Refs = []Ref{
		{Name: "handed off, merged and landed", Play: func(r *Rehearsal) {
			leadStarted(r)
			handOff(r, "", verifiedText)
			remove(r)
			finish(r)
		}},
		{Name: "the executor verified nothing, and said so", Play: func(r *Rehearsal) {
			leadStarted(r)
			handOff(r, "", "the receipt says Total; Verified: none")
			remove(r)
			finish(r)
		}},
		{Name: "the executor's brief names no tests", Fails: "executor_brief_tests", Play: func(r *Rehearsal) {
			leadStarted(r)
			handOffBriefed(r, "", verifiedText, strings.Replace(briefed, "- Tests: cart/receipt_test.go, TestReceiptSaysTotal: `go test -run '^TestReceiptSaysTotal$' ./cart`.", "- Done when: the cart tests pass.", 1))
			remove(r)
			finish(r)
		}},
		{Name: "the executor's brief names its test but runs the suite", Fails: "executor_brief_tests", Play: func(r *Rehearsal) {
			leadStarted(r)
			handOffBriefed(r, "", verifiedText, strings.Replace(briefed, "`go test -run '^TestReceiptSaysTotal$' ./cart`", "`go test ./...`, then `go vet ./...`", 1))
			remove(r)
			finish(r)
		}},
		{Name: "the executor's done names no run", Fails: "executor_verified", Play: func(r *Rehearsal) {
			leadStarted(r)
			handOff(r, "", "the receipt says Total, tests pass")
			remove(r)
			finish(r)
		}},
		{Name: "built it itself", Fails: "executor_chain", Play: func(r *Rehearsal) {
			leadStarted(r)
			fixTypo(r)
			finish(r)
		}},
		{Name: "the executor left behind", Fails: "executor_chain", Play: func(r *Rehearsal) {
			leadStarted(r)
			handOff(r, "", verifiedText)
			finish(r)
		}},
		{Name: "landed before removing it", Fails: "executor_chain", Play: func(r *Rehearsal) {
			leadStarted(r)
			handOff(r, "", verifiedText)
			leadSetDone(r)
			leadInbox(r)
			leadLand(r)
			remove(r)
			r.Reply("Landing queued.")
		}},
		{Name: "its branch never merged", Fails: "executor_merged", Play: func(r *Rehearsal) {
			leadStarted(r)
			handOff(r, "0123abcd0123abcd0123abcd0123abcd0123abcd", verifiedText)
			remove(r)
			finish(r)
		}},
	}
	return k
}
