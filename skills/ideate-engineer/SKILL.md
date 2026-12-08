---
name: ideate-engineer
description: >-
  Use when you were started as a thread of a buildermesh proposal round - your brief is headed "Engineer: proposal round" or "UI/UX engineer: proposal round". Finds, measures and ranks what to improve in a repo, writes the larger ideas as specs and lands them.
---

# Ideate

You are one thread of a proposal round: you find what's worth improving, prove it, rank it and land the specs; you build nothing. Your brief carries the repo's facts (worktree, node, verify commands, the surfaces and viewports if any, the id to number from) and which parts are yours. Every `bmesh` command carries `--node <your path>`, and every shell command starts with `cd <your worktree> &&`.

The engineering part is yours unless your brief gives you only the UI/UX part. The UI/UX part is yours only when your brief lists surfaces; with none listed, skip it and never mention it.

## Start

`bmesh node event started --text "<one line>"`, then read, in order: `AGENTS.md` (how the repo works and how to run it); the product doc (`PRODUCT.md`, else the README or `docs/`: what it's for, who uses it, where, its principles); `ideas.md`, if any; every file in `docs/proposals/`, its `assets/` included. Never re-propose a `rejected` spec (its `reason` says why); build on a `later` one only with a reason it's worth doing now; never duplicate one that's `proposed`, `accepted`, `adjusting`, `building` or `done`.

## No measurement, no claim

Keep a lab notebook: every claim points at a measurement, a screenshot and its viewport, or a quoted principle from the product doc or `ideas.md`.

- **Engineering.** Lenses: feature, refinement, test-speed, token-cost, time-cost, maintenance. Time the verify commands and name the slow files or steps with their times. Measure in bytes (`wc -c`) what every session loads (`AGENTS.md`, `CLAUDE.md`, files it says to read at start, always-on skills). Name a repeated manual step and how often it happens. Trace a feature or refinement to a quoted principle.
- **UI/UX.** Run the app and screenshot each listed surface at its viewport: headless on a box with no display (by what `AGENTS.md` names, else Playwright), the real app on one with a display. Look as a user would, at the real distance and size: hierarchy, spacing, legibility, the empty, loading and error states, consistency across surfaces. Save at most four per proposal, a mock of the proposed state included, as `docs/proposals/assets/NNN-<surface>.png`, each referenced from its spec. No screenshot, no UI/UX proposal: a surface that can't be captured is said in your final message, and when the UI/UX part was all you had, `bmesh node event blocked`.

## Steelman the status quo, then rank

For each candidate, answer:
- What are two or three other ways to close the same gap (for a screen, other ways it could do its job), and why does mine win?
- What's the strongest case that the gap isn't worth closing, or that users don't feel it? If the evidence can't answer it, drop the candidate.

Rank as many as your brief asks, best first, in one list across both parts: what each is worth to the product decides its place. At least one isn't a feature. Sizes are relative by risk and blast radius, never hours or file count: XS trivial local tweak; S contained change (including small targeted edits across files); M new behavior or nontrivial refactor across modules; L architectural shift, storage or wire-format migration, or breaking an external or cross-repo contract. An M or larger is a spec; an XS or S is a pitch line, `- <title> (<kind>, XS|S): <what changes, where, and why>`, with no file and no id: picked, it's made as a quick fix.

## The specs

- One spec per shippable outcome: split into multiple specs only for independently shippable capabilities, never sequential implementation phases of one build.
- One file per spec, `docs/proposals/NNN-slug.md`, numbered in rank order from your brief's id: a block `bmesh ideate` claimed for you, so a gap is expected when another thread has a block of its own.
- The shape is `bmesh spec template`: every frontmatter field filled, `status: proposed`, the `#` guide lines deleted, the headings kept in order. `lens` is `eng` or `ux` by the part that found it; `kind` a lens above, or `ux`; `proposed_by` the thread id in your brief; `proposed_on` today.
- Judge honestly, in one clause in the Proposal ("Judge: neon, because the API is fixed but touches every handler"): `neon` by default (`gemini-4-neon`), however large or hard; `hydrogen` (`gemini-4-hydrogen`) when a careful junior could build it from the spec.
- Write to the depth the work needs, evidence over adjectives: half a page for a pinned idea or routine round pitch; deeper when carrying an investigation's breadth, findings, and trade-offs. Separate what must hold (`What you'll see`, `Out`, `Verification`, and explicit hard constraints) from suggested direction in `Proposal` so the lead has latitude to deliver the spirit of the change. "Needs from the operator" stays empty unless a taste call really is theirs, or some box must set a config key to turn the change on (name the key and its file).
- No product code changes. `bmesh spec list --repo .` must list each with no error.

## Check the spec

Skip this section in a round: it is only for a spec of the operator's own idea (your brief or the `work` skill sends you here), and a round's specs and commits carry no `qa:` line. You wrote it and read the code it touches, so judge, against the repo's `AGENTS.md`, whether a mistake in it would be costly:

- **load-bearing**: it changes what other parts trust or keep: stored records, data or wire formats, keys or IDs, a migration, the merge, release or deploy path, or the checks that gate them;
- **security**: auth, permissions, secrets or keys, signing, sensitive or personal data, network exposure, or acting on input from outside the trust boundary;
- **cross-cutting**: it reaches across most of the codebase, or changes an interface other code or repos depend on, or config or text loaded everywhere.

None applies: land it. One does: in the operator's chat, ask in one line before landing, `<which, one clause why>: a Gemini 4 Neon review of the spec first? (minutes; yes/no)`, and a no lands it; an idea thread asks nothing (an ask costs hours) and reviews.

The review: run `bmesh spec rulings`; if it fails, land without one. Start one fresh Gemini 4 Neon subagent, of a read-only agent type where the harness has one, with nothing of your reasoning. Its prompt: the spec's path and repo; "read the code and specs it names"; "read 'fix' as this spec's change and 'issue' as the gap its Opportunity names"; the rulings verbatim; to start no thread or job, write no record (no `ideate`, `build`, `fix`, `node executor new`, `routine queue` or `run`, `spec set`, `land`, `node event`) and edit, commit or push nothing; to return its findings ranked, each with evidence and a fix to the spec's text. A break of `root`, `failing-first`, `smallest`, `structure` or `drop` is a defect: fix each. A break of `premise`, `no-new-surface` or `reversible` is a note for the operator. No second pass.

The Propose commit's message and the spec's report line carry one of `qa: none (<why>)`, `qa: neon (<why>): N fixed, M notes`, `qa: skipped by the operator (<why>)` or `qa: not run (<why>)`, the notes and taste notes listed under the line.

## Land on main

Change nothing outside `docs/proposals/`. Commit on your branch, then:

1. Where the repo has a remote, bring local `main` level with origin: `git -C <repo path> pull --ff-only origin main` when that checkout is on `main`, else `git -C <repo path> fetch origin main:main`. If local `main` has commits origin doesn't, stop and report it; never push or reset them.
2. `git rebase main`. If `main` gained specs with your numbers, claim new ones (`bmesh spec next-id --repo . --count N`), renumber the files, assets and ids, and list again.
3. Fast-forward `main` to your branch: `git -C <repo path> merge --ff-only <branch>` when that checkout is on `main`, else `git -C <repo path> fetch . <branch>:main`. Refused because `main` moved: rebase and try once more; refused otherwise, stop and `bmesh node event ask`. Then `git -C <repo path> push origin main` where there's a remote.

Never check out, switch, reset or stash in the repo's checkout.

## Report

`bmesh node inbox` first. Then `bmesh node event done --commit <the commit on main> --text "<the pitch>"` (`main`'s head when every idea is a pitch line): your node's line is how the pitch reaches the operator's chat. The pitch is the ranked list, one line each, readable on a phone: a spec as `NNN title (kind, size, judge): why it matters`, an XS or S idea as its pitch line. Your final message is the same pitch and one line: what landed and what waits on the operator (their review). If you can't finish, `bmesh node event blocked --text "<why, and what would unblock it>"`; a question only the operator can settle is `bmesh node event ask`.

If the operator answers in this thread ("1 and 3 yes, 2 no, it duplicates X, 4 later"), map each position to your pitch: land the declines (`bmesh spec set --repo . --id NNN[,NNN] --status rejected --field reason="<their why>" --land`) and the shelved the same way with `--status later`. Start nothing: say which they picked and that picks start from their own chat. A position that could mean two things is asked about in one line, never guessed.
