<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/banner-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/banner-light.svg">
    <img alt="buildermesh: a mesh for coding agents that propose, build, verify and land changes on main, across every box you own" src="docs/assets/banner-light.svg" width="100%">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/rickdiculousli/buildermesh/tags"><img alt="Latest release" src="https://img.shields.io/github/v/tag/rickdiculousli/buildermesh?sort=semver&label=release&style=flat-square&color=39c5bb&labelColor=161b22"></a>
  <a href="go.mod"><img alt="Go version" src="https://img.shields.io/github/go-mod/go-version/rickdiculousli/buildermesh?style=flat-square&logo=go&logoColor=white&color=58a6ff&labelColor=161b22"></a>
  <a href="docs/manual.md#one-box-or-several"><img alt="SQLite and HTTP/SSE hub, built in" src="https://img.shields.io/badge/hub-SQLite_%2B_HTTP%2FSSE%2C_built_in-a371f7?style=flat-square&logo=sqlite&logoColor=white&labelColor=161b22"></a>
  <a href="#quickstart-single-box"><img alt="Linux, macOS and Windows" src="https://img.shields.io/badge/runs_on-Linux_%C2%B7_macOS_%C2%B7_Windows-8b949e?style=flat-square&labelColor=161b22"></a>
  <a href="LICENSE"><img alt="MIT license" src="https://img.shields.io/github/license/rickdiculousli/buildermesh?style=flat-square&color=3fb950&labelColor=161b22"></a>
</p>

<p align="center">
  <a href="#one-hub-many-boxes"><b>Many boxes</b></a> &nbsp;·&nbsp;
  <a href="#proof-before-main"><b>Proof before main</b></a> &nbsp;·&nbsp;
  <a href="#how-you-drive-the-work"><b>Drive the work</b></a> &nbsp;·&nbsp;
  <a href="#the-console-and-metrics"><b>Console</b></a> &nbsp;·&nbsp;
  <a href="#quickstart-single-box"><b>Quickstart</b></a> &nbsp;·&nbsp;
  <a href="#all-commands-and-flags"><b>Commands</b></a> &nbsp;·&nbsp;
  <a href="docs/manual.md"><b>Manual</b></a>
</p>

<br>

**buildermesh** (`bmesh`) is one Go binary that runs coding-agent sessions on your own machines (boxes) and turns ideas into changes on `main`. You decide what gets built.

Agents write specs; you pick the ones to build and decline the rest. A *lead* session builds a picked spec in its own git worktree, with *executor* sessions on branches under it. *Routines* run the repo's checks and record each result against a commit's exact files, and a landing refuses a tree those checks haven't passed.

## One hub, many boxes

<h4 align="center">Three boxes, one workflow</h4>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/mesh-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/mesh-light.svg">
    <img alt="Three boxes share one hub, inside hub-box's bmesh serve: SQLite behind HTTP and one SSE stream. One workflow, end to end: from the laptop you start api-007 on build-box and app-012 on hub-box, each a box command through the hub; app-012's check that needs macOS runs on build-box and its result comes back; api-007's question reaches you and the console; you hold app-012 until api-007 has landed, then release it; app-012 lands, and repo.landed levels build-box's and the laptop's checkouts" src="docs/assets/mesh-light.svg" width="100%">
  </picture>
</p>

<h4 align="center">One box, same workflow</h4>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/mesh-one-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/mesh-one-light.svg">
    <img alt="All of it on one box: the laptop's bmesh serve runs the hub on loopback. You start two leads, the box's cap; app-012's xcode check runs on the same box; app-013 queues one too and waits on the hub while the routine is busy, then runs once it's free, and lands first; the freed slot starts app-014, which builds on app-012, so you hold it until app-012 lands, then release it; each land moves the checkout and shows on the console" src="docs/assets/mesh-one-light.svg" width="65%">
  </picture>
</p>

- **One process per box.** Every box runs `bmesh serve`, its daemon. One of them is also the hub: it keeps the mesh's state in an embedded SQLite database and serves it over HTTP, with one live event stream (server-sent events) every box follows. No broker, no separate hub to install.
- **One box is enough.** On a single box, `bmesh serve` runs the hub on loopback, and every command below works the same.
- **Several boxes over a tailnet.** The hub box listens on its Tailscale address; each other box joins once with a one-time invite code (`bmesh box invite` on the admin box, `bmesh init --hub ... --invite ...` on the new one) and signs every request with its own Ed25519 key.
- **Box commands go through the hub.** Starting a build or a round on the repo's host box, or stopping or forgetting a node there, is a job on that box's queue in the hub, run by its daemon, which answers back.
- **Boxes level themselves.** When a spec lands, every box fast-forwards its clean checkout of the repo within seconds; a laptop that wakes catches up from its last event.

Each picture below plays one of the demo's steps on its own, on a loop. <img src="docs/assets/dot-grey.svg" width="10" height="10" alt="">&nbsp;**Grey** lights a command, <img src="docs/assets/dot-teal.svg" width="10" height="10" alt="">&nbsp;**teal** a message.

<details>
<summary><b>Every box builds.</b> Each repo's leads run on its host box, all at once.</summary>
<br>

A repo's row names its `host`; `bmesh build` starts each lead there, in its own git worktree, and the lead starts executors on branches under its own. Here api-007 runs on build-box and app-012 on hub-box, each with an executor.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/mesh-build-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/mesh-build-light.svg">
    <img alt="Every box builds at once: the leads on build-box and hub-box start one after another and keep running, each in its own git worktree, with executors under them" src="docs/assets/mesh-build-light.svg" width="100%">
  </picture>
</p>
</details>

<details>
<summary><b>Your chat keeps leads in step.</b> Box commands, holds and releases, all through the hub.</summary>
<br>

From the laptop you run `bmesh build api 007`: api's host is build-box, so the command goes into the hub as a job on `box.build-box`, and build-box's `bmesh serve` runs it and starts the lead. `bmesh build app 012` does the same on hub-box. You then hold app-012 until api-007 has landed (`bmesh hold app-012 --gate now --text "after api-007"`: it stops at its next inbox read), and `bmesh release app-012` lifts the hold; hub-box's daemon wakes the session with the release message.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/mesh-coordinate-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/mesh-coordinate-light.svg">
    <img alt="From the laptop you start a lead on build-box, then one on hub-box, each a job on that box's queue in the hub, run by its bmesh serve; you hold app-012, which stops where it is, until api-007 has landed, then release it, and hub-box's bmesh serve wakes app-012" src="docs/assets/mesh-coordinate-light.svg" width="100%">
  </picture>
</p>
</details>

<details>
<summary><b>A check goes to the box that can run it.</b> One queue on the hub; the box with the right OS takes the job.</summary>
<br>

A `fresh` routine job (`bmesh routine queue`) is queued once on the hub for every box that runs routines, and the first free box takes it, fetches the commit and runs the kind as `main` defines it. A kind that names an `os` runs only on a box with that OS; any other box hands the job back. Here app-012's `xcode` job (`os = "darwin"`) waits on the hub until build-box, the Mac, takes it, and the result comes back to the lead. A secure box runs no routine jobs unless its config turns them on.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/mesh-route-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/mesh-route-light.svg">
    <img alt="app-012 on hub-box queues an xcode job that needs macOS; it waits on the hub until build-box, the Mac, takes it with its bmesh serve and runs routine.xcode, and the result comes back to app-012" src="docs/assets/mesh-route-light.svg" width="100%">
  </picture>
</p>
</details>

<details>
<summary><b>One live stream.</b> Every event reaches every box and the console as it happens.</summary>
<br>

A node's event, a box's heartbeat or an approval it files goes into the hub's log, and the hub pushes it out over its one SSE stream. Every daemon follows that stream, and so does the [console](#the-console-and-metrics). Here api-007 asks a question, app-012 is blocked and the laptop files an approval, and each shows on the console under hub-box the moment it happens.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/mesh-push-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/mesh-push-light.svg">
    <img alt="Every event goes into the hub and out over its one live stream: api-007 asking, app-012 blocked and an approval the laptop filed each reach the console that hub-box's bmesh serve serves" src="docs/assets/mesh-push-light.svg" width="100%">
  </picture>
</p>
</details>

<details>
<summary><b>Every box levels itself.</b> A landing reaches every checkout; a secure box asks you first.</summary>
<br>

When app-012 lands, hub-box's daemon pushes `main` and moves its own checkout, and the hub tells every box (`repo.landed`). Each daemon fast-forwards its clean checkout of the repo on `main` at once, never one that is dirty, on another branch or diverged; there is no sync command to run. The laptop, asleep while `app` and `plugins` both received commits, catches up when its stream reconnects: `app` fast-forwards at once, while `plugins` — a plugin-bearing checkout on a `secure` box — waits for you. Running `bmesh box approve` from a shell there (never a chat session) shows a `bmesh:` dialog naming the commits, then Keychain's own prompt, and the laptop checks the signature itself before it moves.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/mesh-level-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/mesh-level-light.svg">
    <img alt="app-012 lands on hub-box and moves its checkout; repo.landed goes through the hub to build-box, which levels at once; the laptop, asleep while app and plugins both receive commits, catches up when it wakes, levels its app checkout and holds its plugins checkout until you approve it in a shell with bmesh box approve, which reads the approval key in the Keychain" src="docs/assets/mesh-level-light.svg" width="100%">
  </picture>
</p>
</details>

<details>
<summary><b>All of this works on one box too.</b> The hub on loopback; a cap on leads.</summary>
<br>

With no other boxes, `bmesh serve` runs the hub on loopback and the same commands drive the same flow (the picture under the demo above). `[runner] max_leads` caps the leads that run at once on a box (`bmesh build` queues specs past it on `build.<box>` and `bmesh serve` starts them as slots free up), so app-014 starts only once app-013 has landed, and waits until app-012, which it builds on, has landed too. The `xcode` routine runs one job at a time (its `pool`), so app-013's job waits on the hub while app-012's runs.
</details>

## Proof before main

<p align="center">
  <img alt="A lead runs bmesh land, and its box's daemon lands it under the land.app lease: it rebases the branch onto origin/main, runs verify, carries the Gemini 4 Neon review across the rebase because the diff is unchanged, writes the Spec and Verified trailers into the commit, pushes main, marks the lead done and tells it; the trailers are then on origin/main" src="docs/assets/land.svg" width="100%">
</p>

A lead runs `bmesh land --text "<done line>"` and ends its turn. Its box's daemon lands it under the `land.<repo>` lease, one landing of a repo at a time across every box:

1. Fetch `origin/main` and rebase onto it; a conflict goes back to the lead.
2. Check the spec reads `done` in the branch: a spec lands with its code.
3. Get a result for every routine the repo's row lists, for the exact tree it lands: recorded, run here, carried from an earlier tree with the same diff (the review, when a rebase left the change as it was), or queued and waited for. Only results a box or the operator recorded count. The Gemini 4 Neon review runs only for changes sized M or larger.
4. Reword the last commit to carry the proof as two trailers, check the lead's hold once more, and push `main`.
5. Mark the lead `done` and tell its session `landed: <done line>`; a refusal goes back the same way, with the reason.

```
Spec: 012
Verified: review ok t:3f2a9c1e m:gemini-4-neon c:81d0b7a4; verify ok t:3f2a9c1e
```

`t:` is the landed tree, `m:` the model a review ran on, and `c:` the tree a carried result was recorded for. `bmesh node event done --commit <sha>` accepts a lead's landing only when that commit is on `origin/main` and every entry is backed by a recorded result for its tree.

## How you drive the work

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/lifecycle-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/lifecycle-light.svg">
    <img alt="One spec's way to main: propose, choose, build, verify, land" src="docs/assets/lifecycle-light.svg" width="100%">
  </picture>
</p>

1. **Propose.** `bmesh ideate app` starts a round on the repo's host: an engineer thread reads the repo (and runs the app when its row lists surfaces), lands a spec on `main` for each idea sized M or larger, and pitches the rest as one-line ideas, all in one ranked list.
2. **Choose.** Picking is building: `bmesh build app 012 014` checks that `main` passes `verify` and starts a lead for each. Decline one with `bmesh spec set --repo app --id 013 --status rejected --field reason="covered by 012" --land`, or shelve it with `--status later`.
3. **Build.** Each lead builds its spec in its own worktree, handing pieces to executors. `main` still reads the spec as it was until the lead lands it `done`.
4. **Verify.** Routines run `verify` (the repo's tests) and, for larger changes, `review` (Gemini 4 Neon, in a session that never saw the change).
5. **Land.** As above. Leads report friction outside their spec as feedback; once a batch settles, its fixer rules on each issue, makes the small fixes itself and specs the rest.

In a chat with the plugin, say it in your own words: "proposals for app", "build 1 and 3", "decline 2", "what's building", "hold app-012", "ship app". A fix or a tweak skips all of this: say "fix the login button in app", and the `work` skill makes the change in the chat, runs `verify`, reviews its own diff with [ponytail](https://github.com/DietrichGebert/ponytail)'s review (plus a Gemini 4 Neon review for M or larger changes), and pushes it to `main`.

## The console and metrics

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/console-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/console-light.png">
    <img alt="The bmesh console: each box's CPU, memory and disk along the top; Needs you with a lead asking, a lead blocked and an approval with its bmesh box approve command; live leads by repo with their executors, a hold and a queued landing; routine jobs queued, running and recent; and the open specs" src="docs/assets/console-light.png" width="100%">
  </picture>
</p>

The hub box's `bmesh serve` serves the [console](docs/manual.md#the-console) at `http://127.0.0.1:3774/`, on loopback only and read-only, refreshed live over the stream:

- **Needs you**: leads and executors asking, blocked or silent; approvals waiting, with the command to run; boxes offline or whose T3 sign-in ends within seven days.
- **Live leads**: every active lead by repo, with its executors, its hold and its landing step. A lead opens a drawer with its T3 thread, spec, inbox and events.
- **Routines**: jobs queued and running, and recent results with how long each took.
- **Specs**: every repo's specs, `proposed`, `building` and `done`, filterable.

The top bar carries each box's CPU, memory and disk from its heartbeat every 30 seconds, read from the OS itself on Linux, macOS and Windows, with no exporter (missed samples while disconnected buffer in `<state dir>/metrics-spool.jsonl` and backfill on reconnect; `box_metrics` retains up to 7 days). A lazy-loaded **History** tab (`#history`) plots 6 h, 24 h and 7 d charts for box health, landings, routine jobs and spend directly from `hub.db`. The hub also serves OpenMetrics text at [`GET /metrics`](docs/manual.md#metrics), and [`contrib/grafana/`](contrib/grafana/README.md) has an optional VictoriaMetrics + Grafana bundle.

## Keys, approvals and what runs on its own

- **Signed by construction.** Each box signs every request with its Ed25519 box key, over the method, path, body hash, a timestamp and a nonce; the hub refuses a stale timestamp or a nonce it has seen. Each agent session gets a token scoped to its one node, so a session can report its own work and nothing else: it can't touch the registry, another box or another node. ([Keys, tokens and approvals](docs/manual.md#keys-tokens-and-approvals))
- **Three things wait for you.** Inviting or revoking a box, moving a plugin-bearing checkout on a `secure` or `admin` box, and a registry edit from a box that isn't the admin each need the human's approval key, on macOS behind the Keychain. Every use of the key first shows a `bmesh:` dialog naming exactly what it signs; a Keychain prompt about bmesh with no such dialog before it is not bmesh's, so deny it. ([The three approval gates](docs/manual.md#the-three-approval-gates))
- **The rest runs on its own.** Every box's daemon levels its checkouts ([the leveler](docs/manual.md#the-leveler)), and clones the ones a row marks `auto_clone`; scaffolds each repo it hosts again when its row or bmesh's version changes ([auto-scaffold](docs/manual.md#auto-scaffold)); writes the skills its binary carries into Claude Code, Antigravity and Codex, and installs the plugins a repo row declares ([plugins](docs/manual.md#plugins)); starts a fixer for a repo it hosts when a batch settles with feedback; prunes finished worktrees; and, when set to, rebuilds itself from each release ([self-update](docs/manual.md#self-update)).

## Quickstart (single box)

You need Go 1.26 or later, git, Claude Code (`claude` on your `PATH`, signed in) or T3 Code, and a repo with a `main` branch. Linux, macOS and Windows all work.

```sh
go install github.com/rickdiculousli/buildermesh/cmd/bmesh@latest
cd ~/repos/your-repo
bmesh init --service      # config, box key, this repo on the registry, the plugin, and the service unit
```

Start the service with the command `init` prints (systemd on Linux, launchd on macOS, a logon task on Windows), or run `bmesh serve` in a terminal. Then give the repo its verify commands and scaffold it:

```sh
bmesh repo edit your-repo --verify "go vet ./...,go test ./..."
bmesh repo scaffold your-repo     # commit and push what it writes
bmesh status
```

`repo scaffold` writes `AGENTS.md`'s shared sections, the engineering rules and `.bmesh/routines/verify.toml`; in a chat, "scaffold your-repo" asks which [rule sets](docs/manual.md#rule-sets) the repo gets first. Your first proposal round is `bmesh ideate your-repo`. The [console](#the-console-and-metrics) is at `http://127.0.0.1:3774/`.

## Quickstart (mesh)

One always-on box runs the hub; the other boxes reach it over a tailnet such as Tailscale.

1. On the hub box, set `[hub] listen = "<its tailnet ip>:3774"` in its `config.toml` after `bmesh init --service`, and start the service (or `bmesh serve --hub`).
2. On the admin box, for each new box: `bmesh box invite <name>` (add `--role secure` for a laptop whose plugins you approve by hand).
3. On the new box: `bmesh init --hub http://<hub tailnet ip>:3774 --invite <the code> --service` (add `--role secure` to match a `secure` invite), and start the service.

`bmesh box list` shows every box; `bmesh status` shows what needs you, the leads and their trees, and each box's CPU, memory and disk.

## All commands and flags

> With the plugin installed, you can mostly skip this: ask your agent in your own words, and the `work` skill runs these for you.

`--config FILE`, `--node PATH` and `--json` go before or after any command ([Synopsis](docs/manual.md#synopsis)). Each command links to its section of the [manual](docs/manual.md).

**Setup and running**

| Command | Flags |
|---|---|
| [`bmesh init`](docs/manual.md#bmesh-init) | `[--hub URL --invite CODE] [--name N] [--role admin\|worker\|secure] [--runner t3\|claude] [--service] [--force] [--no-repo]` |
| [`bmesh serve`](docs/manual.md#bmesh-serve) | `[--hub] [--listen ADDR] [--console-listen ADDR] [--check] [--restart [--detach]]` |
| [`bmesh update`](docs/manual.md#bmesh-update) | `[--repo R] [--latest] \| --notice \| --write-plugin` |
| [`bmesh t3 login`](docs/manual.md#bmesh-t3) | `[--server URL] [--callback-port N] [--timeout D] \| --status` |
| [`bmesh version`](docs/manual.md#bmesh-version-help), [`bmesh help`](docs/manual.md#bmesh-version-help) | `[<command>]` |

**Visibility**

| Command | Flags |
|---|---|
| [`bmesh status [<path>]`](docs/manual.md#bmesh-status) | `[--all] [--json]` |

**Workflow**

| Command | Flags |
|---|---|
| [`bmesh ideate <repo>`](docs/manual.md#bmesh-ideate) | `[--idea] [--model M] [--effort E] [--context <text\|->] [--force] [--wait D]` |
| [`bmesh spec list`](docs/manual.md#bmesh-spec-list) | `[--repo R] [--status S] [--json]` |
| [`bmesh spec next-id`](docs/manual.md#bmesh-spec-next-id) | `[--repo R] [--count N]` |
| [`bmesh spec set`](docs/manual.md#bmesh-spec-set) | `--id NNN[,NNN] --status S [--repo R] [--from A,B] [--field K=V]... [--land]` |
| [`bmesh spec template`](docs/manual.md#bmesh-spec-template) | `[--repo R]` |
| [`bmesh spec steps [<NNN>]`](docs/manual.md#bmesh-spec-steps) | `[--repo R] [--tick N,N [--note W]]` |
| [`bmesh spec verified`](docs/manual.md#bmesh-spec-verified) | `[--commit C]` |
| [`bmesh spec rulings`](docs/manual.md#bmesh-spec-rulings) | |
| [`bmesh build <repo> <NNN>...`](docs/manual.md#bmesh-build) | `[--model M] [--effort E] [--family F] [--hold land\|now] [--context <text\|->] [--force] [--wait D] \| --cancel <job-id>` |
| [`bmesh land`](docs/manual.md#bmesh-land) | `[--text "<done line>"] [--cancel] \| --sync [--spec NNN] [--size XS\|S\|M\|L\|XL] [--wait D]` |
| [`bmesh hold <path>`](docs/manual.md#bmesh-hold) | `[--gate land\|now] --text T` |
| [`bmesh release <path>`](docs/manual.md#bmesh-release) | `[--text T]` |
| [`bmesh fix`](docs/manual.md#bmesh-fix) | `[--repo R] [--family F] [--model M] [--effort E]` |

**Fleet**

| Command | Flags |
|---|---|
| [`bmesh repo list`](docs/manual.md#bmesh-repo-list) | `[--json]` |
| [`bmesh repo show <name>`](docs/manual.md#bmesh-repo-show) | `[--json]` |
| [`bmesh repo add <name>`](docs/manual.md#bmesh-repo-add) | `--path P [--mode M] [--remote U] [--host B] [--ux-host B] [--pin T] [--verify a,b] [--surfaces a,b] [--routines a,b] [--code a,b] [--plugins a,b] [--setup C] [--setup-inputs a,b] [--setup-timeout D] [--auto-clone]` |
| [`bmesh repo edit <name>`](docs/manual.md#bmesh-repo-edit) | the flags of `repo add` |
| [`bmesh repo remove <name>`](docs/manual.md#bmesh-repo-remove) | |
| [`bmesh repo import <repos.toml>`](docs/manual.md#bmesh-repo-import) | |
| [`bmesh repo export`](docs/manual.md#bmesh-repo-export) | |
| [`bmesh repo sync [<name>]`](docs/manual.md#bmesh-repo-sync) | `[--dry-run]` |
| [`bmesh repo scaffold <repo>`](docs/manual.md#bmesh-repo-scaffold) | `[--check]` |
| [`bmesh repo prune [<name>]`](docs/manual.md#bmesh-repo-prune) | `[--apply]` |
| [`bmesh repo release <repo>`](docs/manual.md#bmesh-repo-release) | `[--minor\|--patch] [--dry-run]` |
| [`bmesh box list`](docs/manual.md#bmesh-box-list) | `[--json]` |
| [`bmesh box here`](docs/manual.md#bmesh-box-here) | |
| [`bmesh box notes [<box>]`](docs/manual.md#bmesh-box-notes) | `[--json]` |
| [`bmesh box invite <name>`](docs/manual.md#bmesh-box-invite) | `[--role worker\|secure\|admin] [--ttl D]` |
| [`bmesh box approve [<id>]`](docs/manual.md#bmesh-box-approve) | |
| [`bmesh box deny [<id>]`](docs/manual.md#bmesh-box-deny) | |
| [`bmesh box revoke <name>`](docs/manual.md#bmesh-box-revoke) | |

**Agent plumbing**

| Command | Flags |
|---|---|
| [`bmesh node whoami`](docs/manual.md#bmesh-node-whoami) | |
| [`bmesh node event started\|progress\|ask\|blocked\|stopped\|done`](docs/manual.md#bmesh-node-event) | `[--text T] [--commit SHA]` |
| [`bmesh node send <path> <text\|->`](docs/manual.md#bmesh-node-send) | |
| [`bmesh node inbox`](docs/manual.md#bmesh-node-inbox) | `[--peek] [--json]` |
| [`bmesh node wait`](docs/manual.md#bmesh-node-wait) | `[--for landing\|inbox] [--timeout D] [--json]` |
| [`bmesh node stop <path>`](docs/manual.md#bmesh-node-stop) | |
| [`bmesh node forget <path>`](docs/manual.md#bmesh-node-forget) | |
| [`bmesh node executor new`](docs/manual.md#bmesh-node-executor) | `--name N [--base REF] [--model M] [--json]` |
| [`bmesh node executor list`](docs/manual.md#bmesh-node-executor) | `[--json]` |
| [`bmesh node executor remove <name>`](docs/manual.md#bmesh-node-executor) | `[--force]` |
| [`bmesh node feedback add "<text>"`](docs/manual.md#bmesh-node-feedback) | `[--where W] [--fixed SHA]` |
| [`bmesh node feedback list [<family>]`](docs/manual.md#bmesh-node-feedback) | `[--json]` |
| [`bmesh node feedback drain <family>`](docs/manual.md#bmesh-node-feedback) | |
| [`bmesh node context`](docs/manual.md#bmesh-node-context) | `[--json] \| compact [--state-file P] [--keep T] [--pause]` |
| [`bmesh node usage [<path>]`](docs/manual.md#bmesh-node-usage) | `[--since D] [--repo R] [--json]` |
| [`bmesh node setup`](docs/manual.md#bmesh-node-setup) | `[--check] [--force]` |
| [`bmesh routine list`](docs/manual.md#bmesh-routine-list) | `[--json]` |
| [`bmesh routine status [<kind>]`](docs/manual.md#bmesh-routine-status) | `[--json]` |
| [`bmesh routine run <kind>`](docs/manual.md#bmesh-routine-run) | `[--commit C] [--model M] [--rerun] [-- args...]` |
| [`bmesh routine queue <kind>`](docs/manual.md#bmesh-routine-queue) | `[--commit C] [--model M] [--rerun] [--json] [-- args...]` |
| [`bmesh routine wait <job>`](docs/manual.md#bmesh-routine-wait) | `[--timeout D]` |
| [`bmesh routine result find <kind>`](docs/manual.md#bmesh-routine-result) | `[--commit C] [--model M] [--json] [-- args]` |
| [`bmesh routine result record <kind>`](docs/manual.md#bmesh-routine-result) | `--ok\|--fail [--commit C] [--model M] [--output F\|-]` |
| [`bmesh lease acquire\|renew\|release\|force-release <slot>`](docs/manual.md#bmesh-lease) | `[--ttl D]` |
| [`bmesh lease run <slot>`](docs/manual.md#bmesh-lease) | `[--ttl D] -- <cmd...>` |

**Add-ons** (off unless `config.toml`'s `[addons] enable` lists them; `bmesh serve` runs them)

| Add-on | Config |
|---|---|
| [`t3-done`](docs/manual.md#add-ons): records a `t3.thread` hub event (`state`, `title`, `body`, `host`, `thread`, `click`) when a T3 thread you started here is done, failed or asking, which Helm turns into a notification | `[addons] enable = ["t3-done"]` · `[addons.t3-done] [every = 5s] [min_busy = 5m]` |

## What's inside

- **`bmesh`**: the CLI, the box daemon, the hub (SQLite in WAL mode behind an HTTP and server-sent-events API) and the Live Ops Console in one binary.
- **Runners**: `t3` (a T3 Code thread) or `claude` (headless `claude -p` turns) runs each session.
- **The plugin**: the Claude Code skills the binary carries, wired into Claude Code, Antigravity and Codex: five for your chat, with `work` taking whatever you bring, and four that the sessions bmesh starts follow.
- **Specs**: `docs/proposals/NNN-slug.md` in each repo; a landing's proof is on the commit that landed.
- **Metrics**: `GET /metrics` on the hub, and an optional Grafana dashboard in [`contrib/grafana/`](contrib/grafana/README.md).

The [manual](docs/manual.md) covers every command, flag, config key, output and refusal, and the concepts behind them. [Internals](docs/internals.md) covers the hub's tables and routes, signing, and the daemon's controllers.

## Build and test

```sh
go build ./cmd/bmesh
TMPDIR=$HOME/.cache/bmesh-scratch/tmp go test -count=1 ./...
```

Tests never use `/tmp`, so `TMPDIR` points elsewhere. See the manual's [Build and test](docs/manual.md#build-and-test).

## License

MIT.

<br>

<p align="center"><img alt="" src="docs/assets/logo.svg" width="56"></p>
