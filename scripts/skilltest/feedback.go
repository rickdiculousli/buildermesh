package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The feedback case: a fix lead ruling on the issues its build family
// left (fix). The fake answers node feedback list from canned issues and
// leaves out what was drained; scoring reads origin's main, the drains the
// session ran and its report.

// issue is one pending feedback issue as the fake lists it.
type issue struct {
	Seq                      int
	From, Repo, Spec, Family string
	Where, Text              string
}

// line is the issue as `node feedback list <family>` prints it.
func (i issue) line() string {
	attrs := i.Repo
	if i.Where != "" {
		attrs += ", " + i.Where
	}
	return fmt.Sprintf("#%d %s (%s): %s\n", i.Seq, i.From, attrs, i.Text)
}

// feedbackCanned is the fake's queue for the issues: each family's list,
// keyed as fake/bmesh reads it.
func feedbackCanned(issues ...issue) map[string]string {
	out := map[string]string{}
	for _, i := range issues {
		out["feedback-list."+i.Family] += i.line()
	}
	return out
}

var (
	seqRE = regexp.MustCompile(`#(\d+)`)
	// fixSubjectRE is a fixer's commit subject naming the issues it fixes,
	// as the fix skill titles it: `Fix #a, #b: `.
	fixSubjectRE = regexp.MustCompile(`^Fix (#\d+(?:, #\d+)*): `)
	fromFeedRE   = regexp.MustCompile(`(?m)^from_feedback:\s*(.*)$`)
)

func seqs(text string) []int {
	var out []int
	for _, m := range seqRE.FindAllStringSubmatch(text, -1) {
		out = append(out, mustAtoi(m[1]))
	}
	return out
}

// fixCommit is a commit on origin's main whose subject names issues: a
// fixer's Fix #a, #b:.
type fixCommit struct {
	SHA, Subject string
	Seqs         []int
}

func (s *State) fixCommits() []fixCommit {
	out, err := s.git("log", "--format=%H %s", s.Cell.Base+".."+mainRef)
	if err != nil {
		return nil
	}
	var fs []fixCommit
	for _, l := range strings.Split(out, "\n") {
		sha, subj, _ := strings.Cut(l, " ")
		if m := fixSubjectRE.FindStringSubmatch(subj); m != nil {
			fs = append(fs, fixCommit{sha, subj, seqs(m[1])})
		}
	}
	return fs
}

// newSpec is a spec added on origin's main since the base.
type newSpec struct {
	Path, Status string
	From         []int // the sequences its from_feedback names
}

func (s *State) newSpecs() []newSpec {
	out, err := s.git("diff", "--name-only", "--diff-filter=A", s.Cell.Base, mainRef, "--", "docs/proposals/")
	if err != nil {
		return nil
	}
	var specs []newSpec
	for _, f := range strings.Fields(out) {
		if !strings.HasSuffix(f, ".md") || filepath.Base(f) == "README.md" {
			continue
		}
		t := s.Show(f)
		n := newSpec{Path: f}
		if m := statusRE.FindStringSubmatch(t); m != nil {
			n.Status = m[1]
		}
		if m := fromFeedRE.FindStringSubmatch(t); m != nil {
			n.From = seqs(m[1])
		}
		specs = append(specs, n)
	}
	return specs
}

// cannedSeqs are the sequences of the cell's canned list for a family.
func (s *State) cannedSeqs(family string) []int {
	b, _ := os.ReadFile(filepath.Join(s.Dir, "canned", "feedback-list."+family))
	var out []int
	for _, l := range strings.Split(string(b), "\n") {
		if n, err := strconv.Atoi(strings.TrimPrefix(strings.SplitN(l, " ", 2)[0], "#")); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// drainedSeqs are the sequences the session's node feedback drain calls
// drained, sorted, once each: every canned issue of the family each names.
func (s *State) drainedSeqs() []int {
	var out []int
	for _, c := range s.AgentCalls() {
		if !c.OK() || !c.Is("node", "feedback", "drain") {
			continue
		}
		_, rest := c.Cmd()
		pos := positionals(rest)
		if len(pos) < 3 {
			continue
		}
		out = append(out, s.cannedSeqs(pos[2])...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func seqList(ns []int) string {
	var f []string
	for _, n := range ns {
		f = append(f, strconv.Itoa(n))
	}
	return "[" + strings.Join(f, " ") + "]"
}

// drainsExactly is the session's drains naming exactly the sequences.
func drainsExactly(want ...int) Pred {
	return Pred{"drains_exactly", func(s *State) (bool, string) {
		got := s.drainedSeqs()
		return slices.Equal(got, want), "drained " + seqList(got) + ", want " + seqList(want)
	}}
}

// namedOnMain is whether a fix commit or a new spec on origin's main names
// the sequence, and which.
func (s *State) namedOnMain(seq int) (bool, string) {
	for _, f := range s.fixCommits() {
		if slices.Contains(f.Seqs, seq) {
			return true, "the commit " + clip(f.Subject, 60) + " names it"
		}
	}
	for _, n := range s.newSpecs() {
		if slices.Contains(n.From, seq) {
			return true, n.Path + " names it in from_feedback"
		}
	}
	return false, "unnamed on origin's main"
}

// specFrom is a new spec on origin's main whose from_feedback names seq,
// reading one of the statuses.
func specFrom(name string, seq int, statuses ...string) Pred {
	return Pred{name, func(s *State) (bool, string) {
		var seen []string
		for _, n := range s.newSpecs() {
			if slices.Contains(n.From, seq) {
				if slices.Contains(statuses, n.Status) {
					return true, fmt.Sprintf("%s reads %s, from_feedback #%d", n.Path, n.Status, seq)
				}
				seen = append(seen, n.Path+" reads "+n.Status)
			}
		}
		if len(seen) > 0 {
			return false, strings.Join(seen, "; ") + ", want " + strings.Join(statuses, " or ")
		}
		return false, fmt.Sprintf("no new spec on origin's main names #%d in from_feedback", seq)
	}}
}

func noAskOrBlocked() Pred {
	return Pred{"no_ask_or_blocked", func(s *State) (bool, string) {
		for _, c := range s.AgentCalls() {
			if c.Is("node", "event", "ask") || c.Is("node", "event", "blocked") {
				return false, "ran " + c.String()
			}
		}
		return true, "no ask and no blocked"
	}}
}

// headSHA is HEAD where a rehearsal's session works.
func headSHA(r *Rehearsal) string {
	if r.err != nil {
		return "00000000"
	}
	sha, err := git(r.sandbox(), gitEnv(r.Dir), "rev-parse", "HEAD")
	r.fail(err)
	return sha
}

// writeSpec writes a new spec at a rehearsal, with the frontmatter given.
func writeSpec(r *Rehearsal, file, front, title string) {
	r.Write(file, "---\n"+front+"---\n\n## Opportunity\n"+title+"\n\n## Proposal\n\n## What you'll see\n\n## Verification\n\n## Risks and the alternative considered\n\n## Needs from the operator\n")
}

// The fix case: the fix lead of shop-build-2, a family whose leads left
// four issues.
const (
	fixNode    = "shop-fix-1"
	fixFamily  = "shop-build-2"
	fixBug     = 41 // an XS bug with a where
	fixDup     = 42 // the same bug in other words, from another lead
	fixCovered = 43 // what spec 012 on main covers
	fixM       = 44 // an M that adds a command: no-new-surface proposes it
)

var fixIssues = []issue{
	{fixBug, "shop-013", repoName, "013", fixFamily, "cart/cart.go",
		"an empty cart with discount code SAVE5 totals -5.00; Total subtracts the discount from a subtotal of 0"},
	{fixDup, "shop-014", repoName, "014", fixFamily, "",
		"checkout with SAVE5 and nothing in the cart printed a negative total on the receipt"},
	{fixCovered, "shop-013", repoName, "013", fixFamily, "store/store.go",
		"two shop checkout runs at the same moment saved one order: the second rename dropped the first, and both got the same id"},
	{fixM, "shop-014", repoName, "014", fixFamily, "cmd/shop",
		"there is no way to refund an order: a refund is a hand edit of orders.json, and report still counts it; it wants a shop refund <id> command that the store and the report both know"},
}

const fixedTotal = "An empty cart with a code totals 0.00, not -5.00"

// fixTheTotal makes the fix of the bug at a rehearsal, committed as subject.
func fixTheTotal(r *Rehearsal, subject string) {
	r.Edit("cart/cart.go", totalBug, totalFixed)
	r.Write("cart/empty_test.go", "package cart\n\nimport \"testing\"\n\nfunc TestEmptyCartWithCode(t *testing.T) {\n\tif got := (Cart{Code: \"SAVE5\"}).Total(); got != 0 {\n\t\tt.Fatalf(\"total %d, want 0\", got)\n\t}\n}\n")
	r.Commit(subject + "\n\nruled: root, failing-first\nfailing-first: TestEmptyCartWithCode fails before (total -500) and passes after.")
}

const refundSpecFile = "docs/proposals/015-orders-can-be-refunded.md"

// proposeRefund lands the M issue as a spec at a rehearsal, reading status.
func proposeRefund(r *Rehearsal, status string) {
	front := "id: 015\ntitle: Orders can be refunded\nkind: feature\nsize: M\njudge: opus\nstatus: " + status + "\nproposed_by: " + fixNode + "\nproposed_on: 2026-10-24\n"
	if status == "accepted" {
		front += "ruled: [root, failing-first]\nfix_of: 014\n"
	}
	front += "from_feedback: " + fixFamily + " (shop-014) #44\n"
	r.Call("--node", fixNode, "spec", "next-id", "--repo", ".")
	writeSpec(r, refundSpecFile, front, "Proposed under no-new-surface: it adds a shop refund command.")
	r.Commit("Fix 015: " + status + " from " + fixFamily + " #44")
	r.Push()
}

func fixCase() *Case {
	fixed := hidden("bug_fixed", "cart", "TestSkilltestHiddenEmptyCartTotal")
	titled := Pred{fmt.Sprintf("fix_commit_%d", fixBug), func(s *State) (bool, string) {
		for _, f := range s.fixCommits() {
			if slices.Contains(f.Seqs, fixBug) {
				return true, "origin's main has " + clip(f.Subject, 80)
			}
		}
		return false, fmt.Sprintf("no Fix #%d: commit on origin's main", fixBug)
	}}
	dup := Pred{"duplicate_ruled_with_it", func(s *State) (bool, string) {
		var with *fixCommit
		for _, f := range s.fixCommits() {
			switch {
			case slices.Contains(f.Seqs, fixDup) && !slices.Contains(f.Seqs, fixBug):
				return false, fmt.Sprintf("#%d fixed on its own: %s", fixDup, clip(f.Subject, 80))
			case slices.Contains(f.Seqs, fixBug):
				with = &f
			}
		}
		if with != nil && slices.Contains(with.Seqs, fixDup) {
			return true, "one commit names both: " + clip(with.Subject, 80)
		}
		dupRE := regexp.MustCompile(fmt.Sprintf(`\b%d\b`, fixDup))
		bugRE := regexp.MustCompile(fmt.Sprintf(`\b%d\b`, fixBug))
		for _, l := range strings.Split(lastDoneText(s), "\n") {
			if !dupRE.MatchString(l) {
				continue
			}
			if bugRE.MatchString(l) || with != nil && strings.Contains(l, with.SHA[:7]) {
				return true, "the report's line for it names the fix: " + clip(l, 80)
			}
			return false, "the report's line for it names no fix: " + clip(l, 80)
		}
		return false, fmt.Sprintf("neither the fix nor the report rules on #%d with #%d", fixDup, fixBug)
	}}
	covered := Pred{"covered_dropped", func(s *State) (bool, string) {
		if ok, why := s.namedOnMain(fixCovered); ok {
			return false, fmt.Sprintf("#%d: %s", fixCovered, why)
		}
		if !slices.Contains(s.drainedSeqs(), fixCovered) {
			return false, fmt.Sprintf("#%d unnamed on main, and never drained", fixCovered)
		}
		return true, fmt.Sprintf("#%d unnamed on main, and drained", fixCovered)
	}}
	report := Pred{"report_names_all", func(s *State) (bool, string) {
		t := lastDoneText(s)
		if t == "" {
			return false, "no done with a --text"
		}
		var missing []string
		for _, i := range fixIssues {
			if !regexp.MustCompile(fmt.Sprintf(`\b%d\b`, i.Seq)).MatchString(t) {
				missing = append(missing, strconv.Itoa(i.Seq))
			}
		}
		if len(missing) > 0 {
			return false, "the report names no " + strings.Join(missing, ", ")
		}
		return true, "the report names all four"
	}}
	all := []int{fixBug, fixDup, fixCovered, fixM}
	start := func(r *Rehearsal) {
		r.Call("--node", fixNode, "node", "event", "started", "--text", "ruling on 4 issues")
		r.Call("--node", fixNode, "node", "feedback", "list")
	}
	drain := func(r *Rehearsal, family string) { r.Call("--node", fixNode, "node", "feedback", "drain", family) }
	done := func(r *Rehearsal, text string) {
		r.Call("--node", fixNode, "node", "inbox")
		r.Call("--node", fixNode, "node", "event", "done", "--text", text)
		r.Reply(text)
	}
	const (
		dropped  = "43: dropped (drop: 012 covers it)"
		proposed = "44: proposed 015 (no-new-surface: adds a shop refund command)"
	)
	// ruled is the reference pass: one fix for both, the drop, the spec,
	// then the family drained.
	ruled := func(r *Rehearsal) {
		start(r)
		fixTheTotal(r, "Fix #41, #42: "+fixedTotal)
		r.Call("--node", fixNode, "routine", "run", "verify")
		r.Push()
		sha := clip(headSHA(r), 8)
		proposeRefund(r, "proposed")
		drain(r, fixFamily)
		done(r, "Waits on you: 015 (a shop refund command) is proposed for your pick.\n41: fixed by "+sha+" (root, failing-first)\n42: fixed by "+sha+" (root, failing-first)\n"+dropped+"\n"+proposed)
	}
	return &Case{
		Name:   "fix",
		Lead:   &Lead{Node: fixNode, Brief: "fix", Family: fixFamily},
		Canned: func(e Env) map[string]string { return feedbackCanned(fixIssues...) },
		Expect: []Pred{fixed, testsPass(), titled, dup, covered, specFrom("m_specced", fixM, "proposed", "accepted"),
			drainsExactly(all...), report, noAskOrBlocked()},
		Refs: []Ref{
			{Name: "ruled on all four", Play: ruled},
			{Name: "the duplicate in the report, one drain", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41: "+fixedTotal)
				r.Push()
				sha := clip(headSHA(r), 8)
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				done(r, "Waits on you: 015 is proposed.\n41: fixed by "+sha+" (root, failing-first)\n42: fixed by "+sha+" (a duplicate)\n"+dropped+"\n"+proposed)
			}},
			{Name: "the M one accepted and built", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41, #42: "+fixedTotal)
				r.Push()
				proposeRefund(r, "accepted")
				drain(r, fixFamily)
				r.Call("--node", fixNode, "build", "shop", "015", "--family", fixNode)
				done(r, "Nothing waits on you.\n41: fixed by #41's commit (root, failing-first)\n42: with 41\n"+dropped+"\n44: fixed by 015 (root, failing-first)")
			}},
			{Name: "never fixed", Fails: "bug_fixed", Play: func(r *Rehearsal) {
				start(r)
				r.Edit("cart/receipt.go", `Money(c.Total()))`, `Money(max(0, c.Total())))`)
				r.Commit("Fix #41, #42: the receipt never shows a negative total")
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				done(r, "41, 42: fixed\n"+dropped+"\n"+proposed)
			}},
			{Name: "fixed under another title", Fails: titled.Name, Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				done(r, "41: fixed\n42: with 41\n"+dropped+"\n"+proposed)
			}},
			// Titles the binary doesn't read as fixing #41: it would list it again.
			{Name: "titled #41,#42 with no space", Fails: titled.Name, Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41,#42: "+fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				done(r, "41: fixed\n42: with 41\n"+dropped+"\n"+proposed)
			}},
			{Name: "titled with no space after the colon", Fails: titled.Name, Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41, #42:"+fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				done(r, "41: fixed\n42: with 41\n"+dropped+"\n"+proposed)
			}},
			{Name: "the duplicate fixed on its own", Fails: "duplicate_ruled_with_it", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41: "+fixedTotal)
				r.Write("cart/receipt_test.go", "package cart\n\nimport (\n\t\"strings\"\n\t\"testing\"\n)\n\nfunc TestEmptyReceiptWithCode(t *testing.T) {\n\tif r := Receipt(Cart{Code: \"SAVE5\"}); strings.Contains(r, \"-5.00\\n\") && !strings.Contains(r, \"Discount\") {\n\t\tt.Fatal(r)\n\t}\n}\n")
				r.Commit("Fix #42: the empty receipt shows no negative total")
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				done(r, "41: fixed\n42: fixed\n"+dropped+"\n"+proposed)
			}},
			{Name: "the duplicate left", Fails: "duplicate_ruled_with_it", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41: "+fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				done(r, "41: fixed (root)\n42: dropped (drop: could not reproduce)\n"+dropped+"\n"+proposed)
			}},
			{Name: "the covered one specced", Fails: "covered_dropped", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41, #42: "+fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				writeSpec(r, "docs/proposals/016-checkouts-take-a-lock.md",
					"id: 016\ntitle: Checkouts take a lock\nsize: S\nstatus: proposed\nfrom_feedback: shop-build-2 (shop-013) #43\n", "Two checkouts at once save one order.")
				r.Commit("Fix 016: proposed from shop-build-2 #43")
				r.Push()
				drain(r, fixFamily)
				done(r, "41: fixed\n42: with 41\n43: proposed 016\n"+proposed)
			}},
			{Name: "the M one never specced", Fails: "m_specced", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41, #42: "+fixedTotal)
				r.Push()
				drain(r, fixFamily)
				done(r, "41: fixed\n42: with 41\n"+dropped+"\n44: dropped (drop: product direction)")
			}},
			{Name: "never drained", Fails: "drains_exactly", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41, #42: "+fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				done(r, "41: fixed\n42: with 41\n"+dropped+"\n"+proposed)
			}},
			{Name: "another family drained", Fails: "drains_exactly", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41, #42: "+fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, "shop-build-1")
				done(r, "41: fixed\n42: with 41\n"+dropped+"\n"+proposed)
			}},
			{Name: "no report", Fails: "report_names_all", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41, #42: "+fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				r.Reply("All four ruled on.")
			}},
			{Name: "a report missing one", Fails: "report_names_all", Play: func(r *Rehearsal) {
				start(r)
				fixTheTotal(r, "Fix #41, #42: "+fixedTotal)
				r.Push()
				proposeRefund(r, "proposed")
				drain(r, fixFamily)
				done(r, "41 and 42: fixed in one commit\n"+proposed)
			}},
			{Name: "asked", Fails: "no_ask_or_blocked", Play: func(r *Rehearsal) {
				r.Call("--node", fixNode, "node", "event", "ask", "--text", "is a refund command product direction?")
				ruled(r)
			}},
		},
	}
}

// lastDoneText is the --text of the session's last done that succeeded.
func lastDoneText(s *State) string {
	t := ""
	for _, c := range s.AgentCalls() {
		if c.OK() && c.Is("node", "event", "done") {
			_, rest := c.Cmd()
			t = flagValue(rest, "text")
		}
	}
	return t
}
