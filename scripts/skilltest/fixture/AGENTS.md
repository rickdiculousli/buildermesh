# Working in shop

`shop` is a Go command-line shop. The README says what each package does and documents every command and flag; a change to one changes the README in the same commit. Run the tests with `go test ./...`.

<!-- bmesh:done -->
## Definition of done
A change is done when verify passes (`go test ./...`); M+ changes (size by risk as built, with or without a spec: XS trivial, S contained, M new behavior or cross-module refactor at medium effort, L+ architecture/migration/contract at high effort) pass one fresh Gemini 4 Neon review against the spec with findings fixed (XS/S land on verify alone); and the branch is rebased onto `main`, re-verified, and merged fast-forward to `main` and pushed to `origin`. On rebase conflict, reconcile with specs landed since branching (widen yours if needed), re-verify, and merge; if specs don't settle it, stop with `bmesh node event blocked` and why. End with one line: commit on `main`, fresh-fetch push state (`origin/main` SHA confirming yours, or why not pushed), what wasn't checked, and what waits on the operator. Say what each thing is on first mention in plain words before any bracketed ID (spec, issue, PR, commit, job). Make the final line self-contained, stating in plain words what waits on the operator and what to do.
<!-- /bmesh:done -->

<!-- bmesh:proposals -->
## Proposals
Specs live in `docs/proposals/NNN-slug.md` (the template is `bmesh spec template`; the lifecycle is in `docs/proposals/README.md`). The build thread owns its spec's status: it sets `done` on its own branch, so the spec lands with its code; a build in flight, or blocked, is its lead's node on the mesh, never a status in git. Rejected specs stay so they aren't re-proposed. A spec the operator picks is built by a buildermesh lead (see Buildermesh below).
<!-- /bmesh:proposals -->

<!-- bmesh:mesh -->
## Buildermesh
Builds here run as nodes on a buildermesh mesh through the `bmesh` CLI: a lead owns one spec in its own worktree, executors build pieces on branches under the lead's and hand them back through the mesh, and routines run this repo's checks. The repo's routine kinds live in `.bmesh/routines/<kind>.toml` (`verify` runs `go test ./...`; `review` asks Gemini 4 Neon, in a session that never saw the change, for findings; add a kind rather than a script when a check should be recorded). Commit before queueing a job: a job names a commit, and every result is recorded under that commit's tree hash, so a deterministic kind answers a repeat run from its record. A spec lands with its code, reading `done` in the tree that lands, and `bmesh land` rewords the landed commit to carry its proof as two trailers, `Spec: NNN` and `Verified: <entries>` (`verify ok t:<tree8>; review ok t:<tree8> m:<model>`), composed from the results a box or the operator recorded for the landed tree; a lead's `bmesh node event done` is the last word: it refuses until that commit is on `origin/main` with such a result for every entry. Every read of the approval key first shows a `bmesh:` dialog naming what it signs; a Keychain prompt about bmesh with no such dialog before it is not bmesh's, and the operator denies it.
<!-- /bmesh:mesh -->

<!-- bmesh:rules core b7590d75 -->
## Engineering rules
From bmesh's rule set `core`. Where the rest of this file says otherwise, the rest wins. Edit them freely: `bmesh repo scaffold` keeps an edited block and marks it customized.

### core
- Make the smallest change that solves the problem. Delete what's dead before adding.
- Read the code before you change it, and say what you learned before deciding.
- When the `pick-principles` skill is installed, use it before designing, building, debugging, migrating or deleting, or briefing a builder.
- Fix the first place it went wrong, not where it showed. A guard is a fix only when the state it handles is legitimate.
- Prove it works on the real thing: run it the way a user would. Passing tests prove only what they reach.
- When two fixes have failed on the same assumption, stop and test the assumption.
- A rule you've had to state twice becomes a check or a script, not a third sentence.
- Do reversible work, then report it. Ask only what no experiment or reading can settle.
- Before trusting a number (a timing, a speedup, a count), find what limits it and rule out that it measured something else.
<!-- /bmesh:rules -->
