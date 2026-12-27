// Package brief renders the briefs the mesh hands its threads: the engineer
// brief of a proposal round's threads, the build brief of a lead
// and the spec template. The templates embed in the
// binary; a repo overrides one with .bmesh/briefs/<name>.md. `{{name}}`
// placeholders are filled from the registry row, the spec and the thread,
// in one pass (braces inside a value stay as written); a placeholder with
// no value is an error, never left in a brief.
package brief

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/config"
)

//go:embed templates/*.md
var templates embed.FS

//go:embed rulings.md
var rulingsFile string

// Rulings is the fixer's eight rulings, the numbered list the fix brief
// carries and `bmesh spec rulings` prints, less the file's last newline.
// It is no template, so no repo overrides it.
var Rulings = strings.TrimSuffix(rulingsFile, "\n")

// OverrideDir is where a repo keeps its own templates, under its root.
const OverrideDir = ".bmesh/briefs"

var placeholder = regexp.MustCompile(`\{\{(\w+)\}\}`)

// Names lists the embedded templates.
func Names() []string {
	ents, _ := templates.ReadDir("templates")
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".md"))
	}
	sort.Strings(out)
	return out
}

// Template returns the template text: the repo's override
// (<repoPath>/.bmesh/briefs/<name>.md) when it exists, else the embedded
// one; source says which ("embedded", or the override's path). An unknown
// name with no override is an error.
func Template(repoPath, name string) (text, source string, err error) {
	if repoPath != "" {
		p := filepath.Join(repoPath, filepath.FromSlash(OverrideDir), name+".md")
		if b, err := os.ReadFile(p); err == nil {
			return string(b), p, nil
		} else if !os.IsNotExist(err) {
			return "", "", err
		}
	}
	b, err := templates.ReadFile("templates/" + name + ".md")
	if err != nil {
		return "", "", fmt.Errorf("no template %q; have %s", name, strings.Join(Names(), ", "))
	}
	return string(b), "embedded", nil
}

// ExecutorLead is how the executor brief's lead note has the lead start and
// resume its executor, on: a background Agent and SendMessage, or, for a lead
// on T3 Code, whose harness forbids a background Agent, T3's delegate tools.
// When model is empty or a Gemini model, T3 options use thought_level; other
// models use effort.
func ExecutorLead(t3 bool, on, model string) (start, resume string) {
	if t3 {
		opt := "at medium thought level (`target.options: {thought_level: \"medium\"}`)"
		if model != "" && !strings.HasPrefix(model, "gemini-") {
			opt = "at medium effort (`target.options: {effort: \"medium\"}`)"
		}
		return "with T3 Code's `delegate_task` tool, `mode: \"async\"` (T3 Code forbids a background Agent), " + on +
				" (`target.model`), " + opt,
			"with `t3_thread_send` to its `childThreadId` (SendMessage can't reach it; an `ask` or `blocked` ends its task, so T3 reports that task completed too, maybe after you've answered: the inbox, not the notice, says what it reported)"
	}
	return "with the Agent tool, in the background, " + on + ", at medium effort (`effort: \"medium\"`)", "with SendMessage"
}

// T3WaitNote is the bullet appended to a lead's brief when the box runs on
// T3 Code, telling it to pair its background `bmesh node wait` with
// `t3_background_wait` so the thread stays Working instead of Done.
func T3WaitNote(node string) string {
	return "- Waiting on landing in T3 Code: after `bmesh --node " + node + " land`, start `bmesh --node " + node + " node wait` as a background shell command, pass that command's task ID to `t3_background_wait` (`waiting: true`) so the thread stays Working instead of Done, and end your turn."
}

// Render fills the named template (the repo's override, else the embedded
// one) from values. A placeholder without a value is an error naming it.
func Render(repoPath, name string, values map[string]string) (string, error) {
	text, source, err := Template(repoPath, name)
	if err != nil {
		return "", err
	}
	out, err := Fill(text, values)
	if err != nil {
		return "", fmt.Errorf("template %s (%s) %w", name, source, err)
	}
	return out, nil
}

// Fill fills a template's text from values in one pass. A placeholder
// without a value is an error naming it.
func Fill(text string, values map[string]string) (string, error) {
	var missing []string
	out := placeholder.ReplaceAllStringFunc(text, func(m string) string {
		key := m[2 : len(m)-2]
		v, ok := values[key]
		if !ok {
			missing = append(missing, key)
			return m
		}
		return v
	})
	if len(missing) > 0 {
		sort.Strings(missing)
		return "", fmt.Errorf("uses {{%s}}, which has no value here", strings.Join(missing, "}}, {{"))
	}
	return out, nil
}

// VerifyText is a row's verify commands as prose: each in backticks, comma
// separated; a row with none says so.
func VerifyText(verify []string) string {
	if len(verify) == 0 {
		return "none are listed in repos.toml; run what the repo's AGENTS.md or README names as its tests"
	}
	q := make([]string, len(verify))
	for i, v := range verify {
		q[i] = "`" + v + "`"
	}
	return strings.Join(q, ", ")
}

// SurfacesText is a row's surfaces as prose, or what to do when it lists none.
func SurfacesText(surfaces []string) string {
	if len(surfaces) == 0 {
		return "none are listed in repos.toml; find the screens its users see, and name each one you shot"
	}
	return strings.Join(surfaces, "; ")
}

// sizedText sizes a change's review by its spec's size: XS and S land on
// verify alone; M and up get one Gemini 4 Neon review, harder the larger the change.
const sizedText = "its spec's `size` as built: a change whose scope grew is sized by what it grew to, and work with no spec is sized as a spec would be " +
	"(by risk, not file count: XS trivial local tweak, S contained change or small targeted edits across files, M new behavior or nontrivial refactor across modules, L architectural shift, storage/wire migration, or breaking external/cross-repo contract); at medium effort for M, high for L or larger"

// PlainWords is how a thread's report names things, so the operator can
// read it without looking anything up; the done rule and every closing end
// with it.
const PlainWords = "Say what each thing is: the first time a message names a spec, issue, PR, commit, job or numbered item, it says in plain words what that is, with the number after it in brackets if at all, so the operator never has to look anything up. The last line is final: it reads on its own, names nothing not explained above it, and says in plain words what waits on the operator and what they'd do about it."

// Closing is the standard closing for a thread on this repo, a blockquote:
// finish the work by the definition of done rather than leaving it on a
// branch.
func Closing(verify []string) string {
	return "> When it works, finish it: run the repo's verify commands (" + VerifyText(verify) +
		") until they pass; when the change is sized M or larger (" + sizedText + "), have Gemini 4 Neon in a session that didn't write it review it once and fix what it finds, while an XS or S change lands on verify alone; " +
		"rebase onto `main` and re-run verify; merge fast-forward to `main`, landing the branch your worktree is on (`git branch --show-current`), never the name in your brief; and push where the repo has a remote. " +
		"It isn't done while it sits on a branch. End with one line: what's on `main` (the commit), its push state from a fresh fetch (pushed, with the commit `origin/main` is at and that it contains yours; not pushed and why; or local only, for a repo with no remote), what wasn't checked, and what, if anything, waits on the operator. " + PlainWords
}

// DoneRule is the repo's definition of done, from its row: what must hold
// before a change is done.
func DoneRule(r config.Repo) string {
	s := "A change is done when all of these hold: the repo's verify commands pass (" + VerifyText(r.Verify) +
		"); a change sized M or larger (" + sizedText + ") was reviewed once against its spec by Gemini 4 Neon in a session that didn't write it and the findings were fixed, while an XS or S change is done on verify alone; " +
		"the branch is rebased onto `main` with verify re-run; it is merged fast-forward to `main`"
	if r.Remote != "" {
		s += " and pushed to `" + r.Remote + "`"
	}
	return s + "."
}

// OperatorContext is the section a round's briefs carry for what the
// operator asked of the round, their words as given; no words, no section.
func OperatorContext(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return "## The operator's focus\n\nThe operator started this round with these words. Weigh them first; they do not rule out what else you find:\n\n" +
		text + "\n\n"
}

// OperatorWords is the section a build's briefs carry for the operator's
// words to the leads they picked the specs for; no words, no section.
func OperatorWords(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return "## The operator's words\n\nThe operator picked this spec with these words for its lead. Read them with the spec; where the two disagree, ask before you build past the spec:\n\n" +
		text + "\n\n"
}

// CheckSpec is the line that sends a spec's writer to the check before it
// lands; an idea's brief carries it, a round's never does.
const CheckSpec = "Before landing, check the spec as the `ideate-engineer` skill's Check the spec section says."

// OperatorIdea is the section an idea round's engineer gets instead of
// OperatorContext: the round is the operator's one idea, so the engineer
// writes that idea's spec, not a ranked list of its own.
func OperatorIdea(text string) string {
	return "## The operator's idea\n\nThis round is one idea, the operator's own, in their words below; there is no UI/UX thread. " +
		"It replaces the three to five specs of your own: read the repo and its ledger, measure, widen and attack this idea, " +
		"then write its spec for the whole shippable outcome (split into multiple specs only for independently shippable capabilities, never sequential implementation phases of one build); " +
		"sized XS or S, it is one pitch line instead, as What you pitch says. " +
		"Propose nothing else. Your ranked list is those specs. " + CheckSpec + "\n\n" + strings.TrimSpace(text) + "\n\n"
}

// A RoundPart is the parts of the ideate method a round's thread runs:
// the engineering part (read, measure) and the UI/UX part (run the app,
// screenshot each surface).
type RoundPart string

const (
	// RoundAll is a round's one thread: engineering, and UI/UX when the
	// row lists surfaces, ranked in one list.
	RoundAll RoundPart = "all"
	// RoundEng is engineering only, while a UI/UX thread runs on ux_host.
	RoundEng RoundPart = "eng"
	// RoundUX is UI/UX only, on ux_host, beside a RoundEng thread.
	RoundUX RoundPart = "ux"
	// RoundIdea is the operator's one idea, written up by the engineer.
	RoundIdea RoundPart = "idea"
)

// RoundValues are the engineer brief's lines that differ by the part a
// thread runs: its title and role, what to bring back, who runs beside it,
// how the ids are split and the surfaces it screenshots. A thread with no
// UI/UX part is never told of one, and the brief of a row without
// surfaces never mentions them.
func RoundValues(part RoundPart, r config.Repo) map[string]string {
	v := map[string]string{"title": "Engineer", "role": "engineer", "ux_ids": "", "surfaces_line": ""}
	switch part {
	case RoundIdea:
		v["round_ask"] = "Write up the operator's one idea, in the section below, as one spec (splitting only into independently shippable capabilities, never sequential phases) the operator can pick or decline in a sentence."
		v["round_partner"] = "There is no UI/UX engineer on this round: it is the operator's one idea, and yours alone."
	case RoundEng:
		v["round_ask"] = "Find what would most improve this repo's code and bring back three to five ranked ideas, each a spec or a pitch line (see What you pitch), that the operator can pick or decline in a sentence."
		v["round_partner"] = "The UI/UX engineer runs beside you on `" + r.UXHost + "`, where the app's surfaces are, and lands on the same `main`: how the app looks and feels is its part, not yours."
		v["ux_ids"] = " The UI/UX engineer has a block of its own, so a gap is expected."
	case RoundUX:
		v["title"], v["role"] = "UI/UX engineer", "UI/UX engineer"
		v["round_ask"] = "You run only the UI/UX part of the method: look at the running app the way its users do and bring back three to five ranked ideas on how it looks and feels, each a spec or a pitch line (see What you pitch), that the operator can pick or decline in a sentence."
		v["round_partner"] = "The engineer runs beside you on another box and lands on the same `main`: the engineering part is its, not yours."
		v["ux_ids"] = " The engineer has a block of its own, so a gap is expected."
		v["surfaces_line"] = "\n- Surfaces to screenshot, each at its stated viewport: " + SurfacesText(r.Surfaces) + "."
	default:
		v["round_ask"] = "Find what would most improve this repo and bring back three to six ranked ideas in one list, each a spec or a pitch line (see What you pitch), that the operator can pick or decline in a sentence."
		v["round_partner"] = "You are this round's only thread: everything you find is ranked in your one list."
		if len(r.Surfaces) > 0 {
			v["round_ask"] = "Find what would most improve this repo, in its code and in how its app looks and feels, and bring back three to six ranked ideas in one list, each a spec or a pitch line (see What you pitch), that the operator can pick or decline in a sentence."
			v["surfaces_line"] = "\n- Surfaces to screenshot, each at its stated viewport: " + SurfacesText(r.Surfaces) + "."
		}
	}
	return v
}

// RowValues are the placeholders every brief gets from a registry row.
func RowValues(r config.Repo, repoPath string) map[string]string {
	return map[string]string{
		"repo":             r.Name,
		"repo_path":        repoPath,
		"verify":           VerifyText(r.Verify),
		"surfaces":         SurfacesText(r.Surfaces),
		"standard_closing": Closing(r.Verify),
		"done_rule":        DoneRule(r),
	}
}

// BuildValues are the build brief's placeholders: the row's, the spec's
// (its text, its path, its id), the lead's node and the date it is
// dispatched, with no operator words and no upgrading bullet, which the
// caller sets when it has them.
func BuildValues(r config.Repo, repoPath, specText, specPath, specID, node, date string) map[string]string {
	values := RowValues(r, repoPath)
	for k, v := range map[string]string{"spec": strings.TrimRight(specText, "\n"), "spec_path": filepath.ToSlash(specPath),
		"spec_id": specID, "node": node, "date": date, "upgrading": "", "operator_words": ""} {
		values[k] = v
	}
	return values
}

// SetupStep is the section a brief opens with when the repo names a setup
// command (its .bmesh/config.toml [setup]): the thread's first command is
// bmesh node setup in its worktree, from inside it when worktree is given (a
// thread whose shell doesn't start there). "" for no command.
func SetupStep(command, worktree string) string {
	if command == "" {
		return ""
	}
	run := "`bmesh node setup`"
	if worktree != "" {
		run = "`cd " + worktree + " && bmesh node setup`"
	}
	return "## First: bmesh node setup\n\nBefore anything else, run " + run + ". This repo names a setup command (`" + command +
		"`) that installs what its verify needs and a fresh worktree lacks; `bmesh node setup` runs it when the installs aren't current. " +
		"If it fails, read its output and fix what it names before going on. Run it again after you change dependencies; a verify runs it too.\n\n"
}

// WithSetup is text with section (SetupStep's) before its first `## `
// heading, or at its end when it has none; text itself for no section or
// one it already holds, so a repo's own template gets it too.
func WithSetup(text, section string) string {
	if section == "" || strings.Contains(text, section) {
		return text
	}
	if strings.HasPrefix(text, "## ") {
		return section + text
	}
	if i := strings.Index(text, "\n## "); i >= 0 {
		return text[:i+1] + section + text[i+1:]
	}
	return strings.TrimRight(text, "\n") + "\n\n" + strings.TrimRight(section, "\n") + "\n"
}

// UpgradingRule is what an `## Upgrading` section holds, shared by the
// spec template's section and the build brief's bullet in bmesh's own repo:
// the steps an install from the previous release needs, for any fleet.
const UpgradingRule = "The steps an install from the previous release needs to run this change, written for any fleet (never one fleet's paths or box names), or `nothing`. " +
	"A new config key is written as an ask: one line saying what changed, the question, the choices and the default. " +
	"A section that is empty or whose first word is `nothing` has no steps; any other text is input to the release's upgrade notes."

// UpgradingSection is the spec template's `## Upgrading` section, which
// `bmesh spec template` adds in bmesh's own repo.
const UpgradingSection = "## Upgrading\n" + UpgradingRule + "\n"

// UpgradingBullet is the build brief's `{{upgrading}}` in bmesh's own
// repo: a bullet that follows the Build line.
const UpgradingBullet = "\n- This is bmesh's own repo: fill the spec's `## Upgrading` section as built (add it before `## Needs from the operator` when the spec has none). " + UpgradingRule

// WithUpgrading is a spec template with UpgradingSection before its
// `## Needs from the operator`, or at its end when it has none; a text
// that already has an `## Upgrading` section is returned as is.
func WithUpgrading(text string) string {
	if HasSection(text, "Upgrading") {
		return text
	}
	const needs = "## Needs from the operator"
	for i := 0; ; {
		j := strings.Index(text[i:], needs)
		if j < 0 {
			break
		}
		at := i + j
		if at == 0 || text[at-1] == '\n' {
			return text[:at] + UpgradingSection + "\n" + text[at:]
		}
		i = at + len(needs)
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + "\n" + UpgradingSection
}

// HasSection reports whether text has a `## <name>` heading line.
func HasSection(text, name string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == "## "+name {
			return true
		}
	}
	return false
}

// CachePath is where the brief of the node at path is kept for reading:
// <cache dir>/bmesh/briefs/<path, "." as "-">.md.
func CachePath(path string) (string, error) {
	c, err := config.CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(c, "bmesh", "briefs", strings.ReplaceAll(path, ".", "-")+".md"), nil
}

// RemoveCached deletes the brief of the node at path; false when there was
// none.
func RemoveCached(path string) (bool, error) {
	p, err := CachePath(path)
	if err != nil {
		return false, err
	}
	switch err := os.Remove(p); {
	case os.IsNotExist(err):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// Review is a review job's text: `base: <sha>`, `spec: <path>` and the
// check of the change against that spec, from the embedded template (no
// repo overrides it, so the check reaches every repo whatever its review
// kind's prompt says).
func Review(base, specPath string) (string, error) {
	return Render("", "review", map[string]string{"base": base, "spec_path": filepath.ToSlash(specPath)})
}
