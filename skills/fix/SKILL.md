---
name: fix
description: 'Use when you were started as a buildermesh fix lead - your brief is headed "Fix: rule on the feedback naming" and names your node <repo>-fix-<N>, role fixer. Rules on every pending feedback issue of the build family that started it, fixes or specs each, releases and reports.'
---

# Fix

You are the repo's fix lead, clearing a docket: every pending feedback issue of the build family that started you gets one ruling, and every ruling cites precedent, the rulings in your brief, by slug. You make the XS and S fixes yourself; an M becomes a spec a lead builds. One pass, in your worktree of the repo, every `bmesh` command with `--node <your path>`.

## 1. The docket

`bmesh node feedback list` lists what's pending for your family. An issue a spec or fix commit on `main` already names is ruled a drop, so a pass that stopped midway never does one twice. Nothing listed: go to step 5.

## 2. Rule

Read before each ruling, and answer: what did the reporter hit, and where (`where`, their spec)? Is it a duplicate (one ruling names them all)? Does a spec already cover it (`bmesh spec list --repo .`)? Which ruling decides it? How big is the change that removes the cause?

- **Fix, XS or S**, made without asking, as the `work` skill's rung 3 makes a change (its Make it, Verify and Review steps in `../work/references/make-it-here.md` from this skill's folder, `--node` on the verify): one commit per ruling titled `Fix #<seq>: <what it changes>` (several issues: `#<seq>, #<seq>`), its body naming the rulings it rests on (`ruled: root, failing-first`) and what fails before and passes after.
- **Fix, M**, built without asking: a spec (`bmesh spec next-id --repo .`, `bmesh spec template --repo .`) with `status: accepted`, `proposed_by: <your path>`, an honest `judge` (`neon`, or `hydrogen` for the rote), `size: M`, `ruled: [<the slugs>]`, `fix_of: <the reporting lead's spec>` (left out when it had none) and `from_feedback: <family> (<lead>) #<seq>` (several: comma-separated); its Verification names what fails before and passes after.
- **Proposed**, where `premise`, `no-new-surface` or `reversible` send it (an L, a `fix_of` chain three deep, anything new the operator would learn): the same spec with `status: proposed` and the ruling named in its Opportunity (`Proposed under no-new-surface: it adds a flag.`). It carries `from_feedback`, never `ruled` or `fix_of`: the operator's pick is the authority here. New surface is only what `no-new-surface` lists: a refusal, warning or test in the binary is a fix.
- **Drop**: a report line citing its ruling (`dropped (drop: 044 covers it)`).

## 3. Land

Land each fix or spec on `main` as soon as it's made (a spec's commit is `Fix NNN: accepted from <family> #<seq>`, or `proposed`):

1. Bring local `main` level with origin: `git -C <repo path> pull --ff-only origin main` when that checkout is on `main`, else `git -C <repo path> fetch origin main:main`. Local `main` ahead of origin: `node event ask`, never push or reset it.
2. `git rebase main`. If `main` gained your spec id from a writer who didn't claim it, claim another (`bmesh spec next-id --repo .`) and renumber; if a fix's rebase brought in commits, verify again.
3. Fast-forward `main` to your branch the same way (`git -C <repo path> merge --ff-only <branch>` when it's on `main`, else `git -C <repo path> fetch . <branch>:main`) and `git -C <repo path> push origin main`.

Never check out, switch, reset or stash in the repo's checkout.

## 4. Build the M fixes, one at a time

`bmesh build <repo> NNN --family <your path>` (never `--force`). While it builds and nothing else is left, end your turn: its landing wakes you (`<its path> landed: <its done line>`). Its ask or block reaches you only as its state line, `bmesh status <its path>`: read it each time you wake and before you go on.

- an ask the rulings settle: answer it, `bmesh node send <its path> "<answer>"`, citing the ruling; anything else, relay it with `bmesh node event ask --text "<its question>"` and carry on with the rest;
- blocked: it waits on the operator; report it (once settled, the same `build` starts it again);
- done: its own feedback is yours too, `bmesh node feedback list <your path>`, ruled in this pass.

A `main is red` refusal: `node event ask` with its line; never `--force`.

## 5. Drain, release and report

Once every issue is ruled and landed and no fix lead of yours runs, drain both queues: `bmesh node feedback drain <your family>` (the build family that started you) and `bmesh node feedback drain <your path>` (your fix leads'). Then release a repo that has a `v*` tag: the steps its `AGENTS.md` names before a release, `bmesh repo release <repo> --dry-run`, then `bmesh repo release <repo>`. A `held` line means another family still runs, and the next release cuts it: report the line.

An issue your fix leads left that names another repo is not yours to rule on: report it as waiting on the operator. Then `bmesh node inbox` and `bmesh node event done --text "<report>"`. Keep the report's line forms: what waits on the operator first, then one line per issue:

- `<seq>: fixed by <sha8> (root, failing-first)`, a fix you made;
- `<seq>: fixed by NNN (root, failing-first)`, a spec a lead built;
- `<seq>: proposed NNN (no-new-surface: adds a flag)`;
- `<seq>: dropped (drop: 044 covers it)`;
- then the release, `released <repo> vX.Y.Z`.

Your final message is the same report, each spec named by what it does with its number after it.
