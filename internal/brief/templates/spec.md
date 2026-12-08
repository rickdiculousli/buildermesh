---
id: {{id}}
title: {{title}}
kind: {{kind}}
size: {{size}}
judge: {{judge}}
status: proposed
lens: {{lens}}
proposed_by: {{thread}}
proposed_on: {{date}}
# Guide lines; delete them in a real spec. Lines starting with # are ignored.
# id: three digits: claim it with `bmesh spec next-id`, then land it. File: docs/proposals/NNN-slug.md
# kind: feature | refinement | ux | test-speed | token-cost | time-cost | maintenance
# size: XS (trivial local tweak) | S (contained change, even small targeted edits across files) | M (new behavior or nontrivial refactor across modules) | L (architectural shift, storage/wire migration, or breaking external/cross-repo contract). Never hours or file count.
# judge: who should build it. neon: the default (gemini-4-neon), for anything with real judgment or complexity. hydrogen: lighter (gemini-4-hydrogen), when a careful junior could do it from the spec.
# status: proposed | accepted | adjusting | later | rejected | done. It reads done in the tree that lands, set by the lead on its branch.
# lens: eng | ux
# Set later, never by the proposer:
# reason: <one line>          rejected only
# scope_grew: [<ids>]         set by the build thread when landed specs widened it
# Write to the depth the work needs: half a page for a pinned idea or routine round pitch; longer when carrying a deep investigation's breadth, evidence, and trade-offs. Separate what must hold (What you'll see, Out, Verification, and explicit hard constraints) from suggested direction so the lead has latitude to deliver the spirit of the change. A sentence that only shows a repo rule was followed (a doc that needs no edit, a check that can't fail) is left out: the review checks the rules.
---

## Opportunity
What's weak or missing, with the evidence seen: a timing, a screenshot, a repeated manual step, a principle in the product doc it falls short of, or the findings of a deeper investigation.

## Proposal
The goal and suggested direction. Treat implementation details as non-prescriptive suggestions unless a constraint is explicitly called out as load-bearing. In: ... Out: only what a reader of the title would assume is in.

Judge: <neon or hydrogen>, because <one clause>.

## What you'll see
The visible result when it's done — the contract the lead must satisfy.

## Verification
Which verify commands prove it; anything new that's needed. A change to the verify commands themselves is a change to the repo's registry row: name it under "Needs from the operator" (`bmesh repo edit <repo> --verify <commands>`); once the row changes, the row's host box commits the files to `main`. Never edit them by hand. A UI spec names its browser check: the viewports, and the repo's seed and check scripts where it has them (its README's testing section says).

## Shown
Empty when proposed. The lead fills it in the commit that sets the spec done: one `- <promise>: <evidence>` line per promise of What you'll see and per Verification item past the repo's verify, the evidence a command it ran and a line it printed (`` `cmd` -> `line` ``) or a file in the tree; one `- Easy to miss: <rule>: <evidence>` line; and `- Not shown: <promise>: <why>` for what it couldn't show.

## Risks and the alternative considered
Only a risk that would change what gets built or what the operator decides; one the same sentence answers is left out. The alternative, and why it lost.

## Needs from the operator
Empty unless a taste call really is theirs, or a config key some box must set to turn the change on: name the key and the file it lives in. Write it as a list, one step per `-` line: a box in brackets first when the step is one box's (`- [<box>] set ...`), and `check: <command>` last when a command's exit 0 can tell it is done. Each step stays on `bmesh status` until it is ticked off.
