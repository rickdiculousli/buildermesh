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
  <a href="docs/manual.md#one-box-or-several"><img alt="SQLite and HTTP hub, built in" src="https://img.shields.io/badge/hub-SQLite_%2B_HTTP%2C_built_in-a371f7?style=flat-square&logo=sqlite&logoColor=white&labelColor=161b22"></a>
  <a href="#quickstart-single-box"><img alt="Linux, macOS and Windows" src="https://img.shields.io/badge/runs_on-Linux_%C2%B7_macOS_%C2%B7_Windows-8b949e?style=flat-square&labelColor=161b22"></a>
  <a href="LICENSE"><img alt="MIT license" src="https://img.shields.io/github/license/rickdiculousli/buildermesh?style=flat-square&color=3fb950&labelColor=161b22"></a>
</p>

<p align="center">
  <a href="#one-hub-many-boxes"><b>Many boxes</b></a> &nbsp;·&nbsp;
  <a href="#proof-before-main"><b>Proof before main</b></a> &nbsp;·&nbsp;
  <a href="#how-you-drive-the-work"><b>Drive the work</b></a> &nbsp;·&nbsp;
  <a href="#quickstart-single-box"><b>Quickstart</b></a> &nbsp;·&nbsp;
  <a href="#all-commands-and-flags"><b>Commands</b></a> &nbsp;·&nbsp;
  <a href="docs/manual.md"><b>Manual</b></a>
</p>

<br>

**buildermesh** (`bmesh`) is one Go binary that runs coding-agent sessions on your own machines (boxes) and turns ideas into changes on `main`. You decide what gets built.

Agents write half-page specs; you pick the ones to build and decline the rest. A *lead* session builds a picked spec in its own git worktree, with *executor* sessions on branches under it. *Routines* run the repo's checks and record each result against a commit's exact files, and a landing refuses a tree those checks haven't passed.

## One hub, many boxes

- **One process per box.** Every box runs `bmesh serve`. One of them is the hub: it keeps the mesh's state in an embedded SQLite database and serves it over HTTP, with one live event stream every box follows. Nothing else to install: no broker, no separate hub.
- **One box is enough.** On a single box, `bmesh serve` runs the hub on loopback, and every command below works the same.
- **Several boxes over a tailnet.** The hub box listens on its Tailscale address; each other box joins once with a one-time invite code (`bmesh box invite` on the admin box, `bmesh init --hub ... --invite ...` on the new one).
- **Signed by construction.** Each box signs its requests with its own Ed25519 key. Each agent session gets a token scoped to its one node, so a session can report its own work and nothing else: it can't touch the registry, another box or another node. Three things wait for a human's approval key (on macOS, behind the Keychain): inviting or revoking a box, moving a plugin-bearing checkout on a `secure` box, and a registry edit from a box that isn't the admin. Every use of the key first shows a `bmesh:` dialog naming exactly what it signs.
- **Boxes level themselves.** When a spec lands, every box fast-forwards its clean checkout of the repo within seconds; a laptop that wakes catches up. A `secure` box holds a plugin change until you approve it there.
- **Box commands go through the hub.** Starting a build or a round on the repo's host box, stopping or forgetting a node there: a job on that box's queue, run by its daemon. No SSH.
- **Plugins and updates follow.** Every box's daemon writes the skills its binary carries into Claude Code, Antigravity and Codex, installs the plugins a repo row declares, and, when set to, rebuilds itself from each release.

## Proof before main

A lead runs `bmesh land`, and its box's daemon lands it, under one lease per repo across every box:

1. Fetch `origin/main` and rebase onto it (a conflict is handed back to the lead).
2. Check the spec reads `done` in the branch: a spec lands with its code.
3. Get a result for every routine the repo's row lists, for the exact tree it lands: recorded, run here, carried from an earlier tree with the same diff, or queued and waited for. The Opus review runs only for changes sized M or larger.
4. Reword the last commit to carry the proof as two trailers, check the lead's hold once more, and push `main`.

```
Spec: 012
Verified: verify ok t:3f2a9c1e; review ok t:3f2a9c1e m:claude-opus-5-5
```

`t:` is the landed tree. A lead's `bmesh node event done` refuses until that commit is on `origin/main` with a result a box recorded for every entry.

## How you drive the work

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/lifecycle-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/lifecycle-light.svg">
    <img alt="One spec's way to main: propose, pick, build, verify, land" src="docs/assets/lifecycle-light.svg" width="100%">
  </picture>
</p>

1. **Propose.** `bmesh ideate app` starts a round on the repo's host: an engineer thread reads the repo (and runs the app when its row lists surfaces), lands a spec on `main` for each idea sized M or larger, and pitches the rest as one-line ideas, all in one ranked list.
2. **Choose.** Picking is building: `bmesh build app 012 014` checks that `main` passes `verify` and starts a lead for each. Decline one with `bmesh spec set --repo app --id 013 --status rejected --field reason="covered by 012" --land`, or shelve it with `--status later`.
3. **Build.** Each lead builds its spec in its own worktree, handing pieces to executors. `main` still reads the spec as it was until the lead lands it `done`.
4. **Verify.** Routines run `verify` (the repo's tests) and, for larger changes, `review` (Opus, in a session that never saw the change).
5. **Land.** As above. Leads report friction outside their spec as feedback; once a batch settles, its fixer rules on each issue, makes the small fixes itself and specs the rest.

In a chat with the plugin, say it in your own words: "proposals for app", "build 1 and 3", "decline 2", "what's building", "hold app-012", "ship app". A fix or a tweak skips all of this: say "fix the login button in app", and the `work` skill makes the change in the chat, runs `verify`, reviews its own diff with [ponytail](https://github.com/DietrichGebert/ponytail)'s review (plus an Opus review when it crosses modules), and pushes it to `main`.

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

`repo scaffold` writes `AGENTS.md`'s shared sections, the engineering rules and `.bmesh/routines/verify.toml`; in a chat, "scaffold your-repo" asks which [rule sets](docs/manual.md#rule-sets) the repo gets first. Your first proposal round is `bmesh ideate your-repo`. The [console](docs/manual.md#the-console) is at `http://127.0.0.1:3774/`.

## Quickstart (mesh)

One always-on box runs the hub; the other boxes reach it over a tailnet such as Tailscale.

1. On the hub box, set `[hub] listen = "<its tailnet ip>:3774"` in its `config.toml` after `bmesh init --service`, and start the service (or `bmesh serve --hub`).
2. On the hub box, for each new box: `bmesh box invite <name>` (add `--role secure` for a laptop whose plugins you approve by hand).
3. On the new box: `bmesh init --hub http://<hub tailnet ip>:3774 --invite <the code> --service`, and start the service.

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
| [`bmesh build <repo> <NNN>...`](docs/manual.md#bmesh-build) | `[--model M] [--effort E] [--family F] [--hold land\|now] [--context <text\|->] [--force] [--wait D]` |
| [`bmesh land`](docs/manual.md#bmesh-land) | `[--text "<done line>"] [--cancel] \| --sync [--spec NNN] [--size XS\|S\|M\|L] [--wait D]` |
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
| [`bmesh node stop <path>`](docs/manual.md#bmesh-node-stop) | |
| [`bmesh node forget <path>`](docs/manual.md#bmesh-node-forget) | |
| [`bmesh node executor new`](docs/manual.md#bmesh-node-executor) | `--name N [--base REF] [--model M] [--json]` |
| [`bmesh node executor list`](docs/manual.md#bmesh-node-executor) | `[--json]` |
| [`bmesh node executor remove <name>`](docs/manual.md#bmesh-node-executor) | `[--force]` |
| [`bmesh node feedback add "<text>"`](docs/manual.md#bmesh-node-feedback) | `[--where W] [--fixed SHA]` |
| [`bmesh node feedback list [<family>]`](docs/manual.md#bmesh-node-feedback) | `[--json]` |
| [`bmesh node feedback drain <family>`](docs/manual.md#bmesh-node-feedback) | |
| [`bmesh node context`](docs/manual.md#bmesh-node-context) | `[--json]` |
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
| [`t3-done`](docs/manual.md#add-ons): pushes when a T3 thread you started here is done, failed or asking | `[addons] enable = ["t3-done"]` · `[addons.t3-done] ntfy = URL [every = 5s] [min_busy = 5m]` |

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
