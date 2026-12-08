# Starting leads

- `bmesh build <repo> <NNN>...`, from here: a repo hosted on another box is started there through the hub. A box that doesn't answer leaves the build queued for it (exit 5, its job id named): say so; it starts when that box wakes. Specs past the three-lead repo cap, `[runner] max_leads`, or an unsettled lower spec print `queued <NNN> ...: job <id>` and are persisted on `build.<host>` so the host's daemon starts them automatically as slots or dependencies clear (`bmesh status` lists them; `bmesh build --cancel <job-id>` withdraws one).
- Their words beyond the pick go in `--context -` through a quoted heredoc.
- A model named for one spec is that spec's own `build --model <m> --family <F>`, since `--model` on a batch overrides every judge.
- **One spec per shippable outcome:** never slice one coherent build's sequential implementation phases into chained specs (if phase B only finishes or cleans up phase A, keep them together in one rung-3 session with subagents, or one lead that delegates internally). Reserve multiple specs for independently shippable capabilities.
- Independent specs that happen to edit the same files go one after another in one family.
- Each `warnings` entry is reported as printed.
- A spec you write for a lead lands first (`bmesh spec next-id`, `bmesh spec template`, `status: proposed`, `Propose NNN: <title>`), written as what can be checked, checked as [`ideate-engineer`'s Check the spec](../../ideate-engineer/SKILL.md#check-the-spec) says, and you name its file before the lead starts, while it's cheap to change.

Then report each lead's path and box and end your turn: a lead's ask, block or refused landing shows on `bmesh status`'s `needs you:` lines, where you relay it in their words and send their answer with `bmesh node send <path>`. A family's feedback goes to its fixer, which the repo's host starts once the family settles. Their words for a lead while it runs: [in-flight.md](in-flight.md). A batch ends, once its leads are done and its fixer has reported, with a release of each repo it landed in that is released by tag: [release.md](release.md).
