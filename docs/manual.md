# bmesh manual

Every command, flag, config key, output line and refusal of `bmesh`, the buildermesh CLI and daemon. How it works inside (the tables, the hub's routes, signing, the daemon's controllers) is in [internals](internals.md). A line this manual quotes in code is a line `bmesh` prints: `<x>` is any text, `NNN` a spec id, `N` a number, `X.Y.Z` a version, `a|b` one of the words, `[...]` an optional part.

## Contents

- [Synopsis](#synopsis): global flags, environment, how a command finds its hub and its node
- [Setup and running](#setup-and-running): [`init`](#bmesh-init), [`serve`](#bmesh-serve), [`update`](#bmesh-update), [`t3`](#bmesh-t3), [`version`](#bmesh-version-help)
- [Visibility](#visibility): [`status`](#bmesh-status)
- [Workflow](#workflow): [`ideate`](#bmesh-ideate), [`spec`](#bmesh-spec), [`build`](#bmesh-build), [`land`](#bmesh-land), [`hold`](#bmesh-hold), [`release`](#bmesh-release), [`fix`](#bmesh-fix)
- [Fleet](#fleet): [`repo`](#bmesh-repo), [Rule sets](#rule-sets), [`box`](#bmesh-box)
- [Agent plumbing](#agent-plumbing): [`node`](#bmesh-node), [`routine`](#bmesh-routine), [`lease`](#bmesh-lease)
- [Concepts](#concepts): one box or several, keys and approvals, nodes and their states, holds and gates, families and the fixer, landing, routines, the registry and the leveler, plugins, self-update, runners, session context, usage, the console, metrics
- [Config](#config): `config.toml`, `repos.toml`, a repo's `.bmesh/config.toml`, files, add-ons
- [Upgrading from v1](#upgrading-from-v1)
- [Exit codes](#exit-codes)
- [Build and test](#build-and-test)

## Synopsis

```
bmesh [--config FILE] [--node PATH] [--json] <command> [args]
```

`--config`, `--node` and `--json` are accepted before or after the command; `--version` is `version`. Flags and positional arguments may be mixed; `--` ends the flags (what follows is positional even when it starts with `-`). `bmesh help` prints every command; `bmesh help <command>` prints that command's lines.

| Global flag | What it does |
|---|---|
| `--config FILE` | the config file (default `$BMESH_CONFIG`, else `config.toml` in the config dir) |
| `--node PATH` | act as this node: a session this box started, or, inside a session, one under its own node |
| `--json` | print JSON (one line) where the command has a JSON form |

**Before setup.** Every command but `init`, `help`, `version`, `t3`, `box here`, `update --notice`, `update --write-plugin`, `node context` and `serve --check` refuses on a box `bmesh init` hasn't set up: `this box isn't set up: run bmesh init` (exit 3).

**Which hub.** A command speaks to the hub named by `[hub] url`, else to the hub `bmesh serve` runs on this box at `[hub] listen` (an unspecified host, `0.0.0.0`, `::` or none, dialled as `127.0.0.1`).

**As whom.** A command speaks to the hub as one of three:

- **A node**, inside a session: when `BMESH_TOKEN` or `BMESH_NODE` is set, or `--node` names a node, or the current directory is inside the worktree of a session this box started. It carries that node's token (see [Keys, tokens and approvals](#keys-tokens-and-approvals)). A session is always its node, never the box: `--node` there may name only the session's own node or one under it (`refused: this is node <path>'s session; it may not act as node <path>`).
- **The box**, from a terminal: signed with the box key, or on a single box with the loopback secret `serve` writes. A command that only the box runs refuses inside a session: `refused: <what> runs as the box, and this is node <path>'s session (BMESH_NODE or BMESH_TOKEN is set); run it from a terminal on the box`. `ideate`, `fix`, `land --sync`, `repo sync` and every read of the approval key refuse this way.
- **The human**, signed with the box's approval key, for the writes the hub keeps for a person's say-so (see [The three approval gates](#the-three-approval-gates)). Every read of the key first shows a `bmesh:` dialog naming what it signs.

A node that resolves from none of these is `no node for this directory; pass --node or set BMESH_NODE` (exit 2); a `BMESH_TOKEN` that doesn't read as a node token, with no `BMESH_NODE`, is `refused: BMESH_TOKEN is invalid and BMESH_NODE is unset`; a node another box started is `node <path> is no session this box started; run it on its own box`.

**Environment.**

| Variable | What it does |
|---|---|
| `BMESH_CONFIG` | the config file |
| `BMESH_NODE` | the node a command acts as; `serve` sets it in every session it starts |
| `BMESH_TOKEN` | the session's node token (`bmt2.…`); `serve` sets it in every session it starts |
| `BMESH_CACHE_DIR` | an absolute path used instead of the user cache dir (briefs, prompts, update clones) |
| `BMESH_KEY_STORE` | `keychain` or `file`, when `[box] key_store` is unset |
| `BMESH_KEY_PASSPHRASE` | the file key store's passphrase, for a box with no terminal |
| `BMESH_CLAUDE_COMMAND` | the `claude` command, over `[runner] claude` |
| `BMESH_AGY_COMMAND` | the `agy` command, over `[runner] agy` (also honored by Antigravity plugin sync alongside `BMESH_ANTIGRAVITY_COMMAND`) |
| `XDG_STATE_HOME` | the state dir's parent (`$XDG_STATE_HOME/bmesh`) on any OS |
| `CLAUDE_CODE_SESSION_ID` | the Claude Code session [`node context`](#bmesh-node-context) measures |
| `CODEX_THREAD_ID` | the Codex session [`node context`](#bmesh-node-context) measures |
| `ANTIGRAVITY_CONVERSATION_ID` | the Antigravity session [`node context`](#bmesh-node-context) measures |

## Setup and running

### `bmesh init`

```
bmesh init [--hub URL --invite CODE] [--name N] [--role admin|worker|secure] [--runner t3|claude] [--service] [--force] [--no-repo]
```

Sets this box up: `config.toml`, its box key, and, unless `--no-repo`, the repo it runs in on the registry. Run it once per box, in a terminal, in the checkout of a repo you want on the mesh.

| Flag | What it does |
|---|---|
| `--hub URL` | join the hub at this URL (`http://<hub-tailnet-ip>:3774`); needs `--invite` |
| `--invite CODE` | the one-time invite code [`bmesh box invite`](#bmesh-box-invite) printed on the admin box |
| `--name N` | this box's name on the mesh (default the short host name, lowercased; joining, the invite's) |
| `--role R` | `admin`, `worker` or `secure` (default `admin` alone, `worker` joining; joining, the invite's role wins) |
| `--runner K` | `t3` or `claude` (default `t3` when a `t3` command is on `PATH`, else `claude`) |
| `--service` | write the unit that keeps `bmesh serve` running |
| `--force` | rewrite `config.toml`, and a service unit that differs |
| `--no-repo` | register no repo |

What it does, in order, one line each:

1. `config: wrote <path>`, a `config.toml` with `[box] name` and `role`, `[runner] kind` and, joining, `[hub] url`; `config: kept <path> (--force rewrites it)` when one is there.
2. `box key: made <path> (<fingerprint>)`, the box's Ed25519 key, `host.key` beside the config (`0600`), when it has none.
3. `approval key: made in the keychain|file store (<fingerprint>)`, on an admin or secure box with none: the human's key (see [Keys, tokens and approvals](#keys-tokens-and-approvals)); its public half goes to `approval.pub` beside the config.
4. Joining: `joined <hub> as <box> (<role>)`, then `config: role <role>, as the invite says` when the invite's role differs from `[box] role` and the line was rewritten. The hub's key goes to `hub.pub`.
5. `repo: registered <name> (<path>, host <box>)`, the checkout this runs in as a `ship` row hosted here (its `origin` URL as `remote`, its path under `~` written `~/...`); `repo: <name> is registered` when the row exists. On a single box the row goes straight into `hub.db` (no `serve` needed); on a member it goes through the hub, as a proposal for the admin when this box may not edit the registry (see [`bmesh repo add`](#bmesh-repo-add)). A checkout with no `main` branch, or none at all, prints `bmesh: this repo is not registered: <why>` on stderr and init goes on.
6. `plugin: <line>`, the plugin this binary carries written to the state dir and wired into each harness (see [Plugins](#plugins)).
7. With `--service`: `service: wrote|unchanged|kept <file>` and the commands that start it, indented (see below).
8. The last two lines: `box <name> (<role>), single box: bmesh serve runs the hub here on <url>; runner <kind>` (or `member of <url>`), then `next: bmesh serve (or the service), then bmesh status`.

**The service.** `--service` writes a unit that runs `bmesh serve`, restarts it always but on exit 78 (a refused config), and passes `PATH` (with the binary's dir), `BMESH_CONFIG` and any `XDG_*_HOME` set now:

| OS | File | Then run |
|---|---|---|
| Linux | `~/.config/systemd/user/bmesh.service` (`KillMode=process`, so a restart keeps the sessions serve started) | `systemctl --user daemon-reload && systemctl --user enable --now bmesh`, and `loginctl enable-linger $USER` so it survives logout; its log is `journalctl --user -u bmesh -f` |
| macOS | `~/Library/LaunchAgents/com.buildermesh.bmesh.plist` (`KeepAlive`, `ThrottleInterval` 300) | `launchctl bootstrap gui/$(id -u) <file>`; its log is `~/Library/Logs/bmesh.log` |
| Windows | none: it prints three `cmd` lines | `schtasks /Create /TN buildermesh /SC ONLOGON /RL LIMITED /F /TR "..."` (a logon task running `serve --restart --detach --config "<config>"`), `schtasks /Run /TN buildermesh`, and a `rem` line naming the log, `serve.log` in the state dir |

A unit that is already the same bytes is `unchanged`; one that differs is `kept`, with the new body beside it as `<file>.new`, unless `--force`. On Windows a binary or config path holding one of `" % & ^ | < >` is refused, as is a task command longer than the 261 characters `schtasks /TR` takes.

**Refusals.** The usage line when `--hub` and `--invite` don't come together; `--role "<r>": want admin, worker or secure`; `--runner "<r>": want t3 or claude`; `box name "<n>": pass --name`; `join <hub>: <why>` (exit 3) for a code that is wrong, used, expired or burned, or a box name the hub has (a `config.toml` this run wrote is removed again, so running `init` again needs no `--force`); `joined as <role>, but <config> says role "<r>" and could not be rewritten (<why>): set [box] role = "<role>" there`.

### `bmesh serve`

```
bmesh serve [--hub] [--listen ADDR] [--console-listen ADDR] [--check] [--restart [--detach]]
```

Runs this box: its daemon, and the hub when this box is the hub. One `bmesh serve` per box; the service `init --service` writes runs it.

| Flag | What it does |
|---|---|
| `--hub` | run the mesh's hub here for every box, on `[hub] listen` |
| `--listen ADDR` | the hub's address (default `[hub] listen`, `127.0.0.1:3774`) |
| `--console-listen ADDR` | the console's address, loopback only (default `[serve] console_listen`, `127.0.0.1:3774`) |
| `--check` | read the config and exit: `config ok: <path>` (exit 0), or `config check failed: <why>` (exit 78) |
| `--restart` | run `serve` as a child and start it again 5 seconds after each exit but 78 |
| `--detach` | with `--restart`, on Windows: start the supervisor with no console window and return (`bmesh serve: supervisor started with no window (pid N); log in <path>`) |

**What runs.** A box with no `[hub] url` is the hub: `serve` opens `<state dir>/hub.db`, registers this box on it, and serves the hub's HTTP API and SSE stream on `[hub] listen` and the [console](#the-console) on `[serve] console_listen` (one listener when both are the same address: the API at `/v1/` and `/metrics`, the console at `/`). It logs `serve: hub mode="single box"|"hub for the mesh" listen=<addr> console=http://<addr> box=<name>`. A box with `[hub] url` is a member: it logs `serve: member hub=<url> box=<name>` and dials that hub. Either way it runs the daemon's controllers (see [The daemon](#the-daemon)), the usage pass, the session line and the add-ons `[addons] enable` lists.

**Single box or the mesh's hub.** The hub is a single box's while it listens on loopback, `--hub` is not given and it holds no other box: `serve` writes a loopback secret (`local-token` in the state dir, `0600`) that the CLI on this box uses as the operator. With `--hub`, a non-loopback `[hub] listen`, or a hub that holds other boxes (an imported v1 mesh), it is the mesh's hub: the secret is deleted, and every request is signed by a box or carries a node token.

**First start.** On its first start `serve` imports a v1 box (see [Upgrading from v1](#upgrading-from-v1)).

**Refusals.** `refused: another bmesh serve runs in <state dir> (it holds serve.lock); stop it first` (exit 78, so its service doesn't restart into the same refusal); `config check failed: <why>` (exit 78) for a config it can't run with, a box name that isn't one (`box name "<n>": set [box] name`), a console off loopback (`the console listens on loopback only, not <addr>`) and a hub address off loopback and the tailnet without TLS (`[hub] listen: <why>`).

**Stopping and restarting.** SIGTERM or Ctrl-C stops it. When a new binary is swapped in (by the daemon's self-update, or `bmesh update`), the daemon drains and `serve` restarts onto it: `bmesh serve: restarting as <path>` (a re-exec on Unix; a clean exit the supervisor or service restarts on Windows). Under `--restart` on Windows, the supervisor and the child write `serve.log` in the state dir, rotated.

### `bmesh update`

```
bmesh update [--repo R] [--latest] | update --notice | update --write-plugin
```

Builds what `[update] track` follows over this binary, then writes its plugin. The daemon keeps a box up to date on its own when `[update] repo` is set (see [Self-update](#self-update)); `update` is the operator's way to do it now.

| Flag | What it does |
|---|---|
| `--repo R` | the registry row to build from (default `[update] repo`, else the row whose `go.mod` declares this binary's module, else the module's upstream) |
| `--latest` | go to `main`'s code head this once, whatever `[update] track` says |
| `--notice` | print the daemon's notice (`update.txt` in the state dir) and never touch the network; nothing when there is none |
| `--write-plugin` | write the plugin this binary carries and wire it into each harness (what `update` runs on the new binary after the swap) |

It prints `up to date`, `ahead of <label>, up to date`, or `<label> -> <label>` after the new binary passed `<new> serve --check` and was swapped in, then the new binary's `plugin: <line>` lines and `this box's daemon restarts onto <rev> at its next update check, or now: <command>` (`systemctl --user restart bmesh`, `launchctl kickstart -k gui/$(id -u)/com.buildermesh.bmesh`, or `taskkill /F /IM bmesh.exe & schtasks /Run /TN buildermesh`). A running `serve` notices the swap itself and restarts onto it.

**Refusals.** `no repo to update from: pass --repo or set [update] repo`; `<repo>'s main (<label>) does not contain this binary's <label>; left alone`; `keeping this binary` when the new one fails `serve --check`; `update: <why>` for a target the update can't build.

### `bmesh t3`

```
bmesh t3 login [--server URL] [--callback-port N] [--timeout D] | bmesh t3 login --status
```

Signs bmesh on this box in to T3, the session runner `[runner] kind = "t3"` uses, and writes the sign-in to `t3-token.json` beside the config.

| Flag | What it does |
|---|---|
| `--server URL` | the T3 server (default `[runner] t3_server`) |
| `--callback-port N` | the local port the browser is sent back to (default 52299) |
| `--timeout D` | how long to wait for the approval (default 1h) |
| `--status` | print the sign-in: `<box>: <access>, <days left>` and `server <url>, scopes <scopes>, expires <time>` |

It listens on `http://localhost:<port>` (`/` redirects to T3's authorize page; `/callback` receives the approval) and mints a temporary one-time sign-in code when the local `t3` CLI is found (checking `PATH`, `~/.t3/bin/t3`, and `~/.local/bin/t3`, and revoking the code when `bmesh t3 login` exits). On a local desktop, it opens `http://localhost:<port>` in the browser automatically when stdout is a TTY and prints the sign-in code (or points to T3 Code's `Settings -> Sharing & access` if none was minted) and the required access level (`Full access`, or `Auto` under `t3_runtime_mode = "auto"`, for Claude-only boxes; Antigravity needs `Full access`). Over SSH or on a headless box with a loopback T3, it proxies T3 through that same listener so one tunnel (`ssh -N -L <port>:localhost:<port> <box>`) carries both the approval page and the callback without colliding with a local T3 on port 3773. It also accepts a pasted callback URL on stdin, then prints `signed in: <box>: <access>, <days left> (token in <path>)`.

**Refusals.** `no T3 sign-in on <box>; run bmesh t3 login` and `T3 sign-in missing or expired; run bmesh t3 login` (`--status`); `no sign-in within <timeout>` (exit 5); `this sign-in allows <access>, below [runner] t3_runtime_mode <mode>: leads won't start; run bmesh t3 login and approve <level>`.

Every box's heartbeat carries its sign-in's expiry, so [`bmesh status`](#bmesh-status) on any box says `T3 sign-in ends in Nd: bmesh t3 login on <box>` under seven days, and `T3 sign-in expired: bmesh t3 login on <box>` after.

### `bmesh version`, `help`

`bmesh version` prints `bmesh <version>`: a release tag (`vX.Y.Z`), or a commit with its date and `-dirty` for a build from a dirty tree. `bmesh help` prints the usage; `bmesh help <command>` (or `bmesh <command> --help` / `-h` / `help` on a grouped command) prints that command's lines (`spec`, `repo`, `box`, `node`, `routine` and `lease` list each subcommand).

## Visibility

### `bmesh status`

```
bmesh status [path] [--all] [--json]
```

The mesh as the hub holds it. Sections, each only when it has lines:

- `needs you:`, one line each: a lead, engineer or fixer `asking`, `blocked`, `silent` or `held` (`<path> <state>: <text>`); a live lead whose landing was refused (`<path> landing refused: <why>`); every pending approval on any box (`approval <id> on <box>: <summary> (bmesh box approve <id> there)`); a box whose T3 sign-in ends within seven days or has expired.
- `leads:`, every node grouped by repo, each child indented under its parent: `<path> <state> on <box>[, held at land|now][, landing queued|refused|landed|cancelled][: <text>]`, or `none`. A `done` node settled more than a day ago is left out unless `--all`.
- `boxes:`, one line each: `<box> (<role>) online|offline, <version>, cpu N%, mem N%, disk N%` (`no sample` before its first heartbeat).
- `uncloned: <repo> on <box> (its host)`, a registry repo whose host's disk lacks its checkout.
- `drift:`, what is out of step: `plugin on <box> is <label>, this binary <label>: bmesh update --write-plugin`; `<box> runs <version>, this box <version>`; `scaffold of <repo> failed on <box>: <why>`; `<repo>'s rules block is hand-customized, kept as it is (bmesh repo scaffold <repo> --check)`.
- `steps: <repo> NNN <title>: N open (bmesh spec steps NNN --repo <repo>)`, a landed spec with operator steps not yet ticked (see [`bmesh spec steps`](#bmesh-spec-steps)); more than three specs collapse to `steps: N specs with open steps (<repos>; bmesh status --all)` unless `--all`.

With a path, one node: `<path>: <state> (<role>, <age> ago)[: <text>]`, then `repo <repo>, spec NNN, host <box>, branch <branch>, runner <kind> <thread>, model <model>`, its hold (`held at <gate>: <text>`) and landing (`landing <phase>[: <text>]`), `unread: N` with each unread message (`#N <kind> from <actor>: <body>`), `child <path>: <state>[: <text>]` per child, and `events:` with its last ten (`<time> <kind> by <actor>[: <text>]`). A node reads only its own tree's.

`--json` prints `{needs_you, nodes, queued, boxes, approvals, uncloned, drift, steps}` (each box carries `name`, `role`, `os`, `version`, `online`, `last_seen`, `t3_expires_at` and parsed `repos`; notes stay on `bmesh box notes`), or for a path `{node, unread, children, events}`. Queued `build.<box>` jobs appear under `leads:` with their job id and reason, and recent failed queued builds appear under `needs you:`.

## Workflow

### `bmesh ideate`

```
bmesh ideate <repo> [--idea] [--model M] [--effort E] [--context <text|->] [--force]
```

Runs a proposal round on a `ship` repo: one or two engineer threads that find, measure and rank what to improve, land the larger ideas as specs (`status: proposed`) and report a pitch. It runs as the box, never from a session.

| Flag | What it does |
|---|---|
| `--idea` | one idea, the operator's, given in `--context`: only the engineer starts, and writes its spec |
| `--model M` | the threads' model (default `[models] proposer`) |
| `--effort E` | `low`, `medium`, `high`, `xhigh` or `max` (default `[models] proposer_effort`) |
| `--context T` | the operator's words for the round's briefs (`-` reads stdin) |
| `--force` | start a round while another of the repo's is open, or while five proposed specs wait |
| `--wait D` | how long to wait for another box to start its thread (default 2m) |

**Threads.** The round is node `<repo>-round-<N>` (one past the repo's highest), on this box. Its threads are its children: `<repo>-round-<N>.eng` on the row's `host` runs every part; when the row has a `ux_host` other than its host and lists `surfaces`, `.ux` runs the UI/UX part on `ux_host` and `.eng` the rest. An idea round is `.eng` alone. Each thread gets its own worktree on branch `<repo>-round-<N>-<eng|ux>` from `main`, a block of spec ids claimed on the hub (six for a thread that runs every part, five for one part, three for an idea), and a brief rendered from the `engineer` template; it follows the `ideate-engineer` skill. A round whose only thread runs on another box is sent there whole as a box command (see [Box commands](#box-commands)), and prints that box's answer.

It prints `{"path":"<repo>-round-<N>","round":N,"eng":{"path","thread","branch","worktree","host"}[,"ux":...]}`; a thread started on another box is `"on <box>"`. An engineer's pitch is its `done` text: [`bmesh status <path>`](#bmesh-status) shows it.

**Refusals.** `refused: <repo> is <mode>; proposal rounds are for ship repos only`; `refused: <repo> has N proposed specs waiting (<ids>); build or decline them first, or pass --force` (five or more proposed specs no lead is building); `refused: <round> is still open (<state>); wait for it, or pass --force to start another`; `--idea needs the idea itself in --context`; `refused: <why>` when `main` can't be levelled with origin; `round <path>: the <thread> thread did not start: <why>` (the round is marked `blocked` when none started).

### `bmesh spec`

```
bmesh spec list|next-id|set|template|steps|verified|rulings ...
```

The repo's specs, its ledger (see [The ledger](#the-ledger)). `--repo R` names a registry repo; without it, the checkout the current directory is in.

#### `bmesh spec list`

```
bmesh spec list [--repo R] [--status S] [--json]
```

One row per spec, `NNN <status> <title>` with its kind, size and judge; `--status` keeps one status (`proposed`, `accepted`, `adjusting`, `later`, `rejected`, `done`). A ledger that doesn't parse is an error naming the file and line, so `spec list --repo .` is the ledger check.

#### `bmesh spec next-id`

```
bmesh spec next-id [--repo R] [--count N]
```

Claims the next free spec id on the hub (or a block of `--count` ids, 1 to 20) and prints it, `NNN` or `NNN-NNN`. The floor is one past the highest id on `origin/main` (fetched first); the hub's counter never hands the same id twice. With no hub it prints the floor and says on stderr `next-id: no hub, so <ids> is not claimed: another writer may take it`.

#### `bmesh spec set`

```
bmesh spec set --id NNN[,NNN] --status S [--repo R] [--from A,B] [--field K=V]... [--land]
```

Sets the status of one spec or several, and any `--field KEY=VALUE` (repeatable: `reason`, `size`, ...), and prints each spec's row.

| Flag | What it does |
|---|---|
| `--from A,B` | refuse unless each spec's status is one of these |
| `--land` | land the edit on `main` in one commit (`Spec NNN: <status>`, `Specs NNN, NNN: <status>`), from a bmesh worktree, levelling the checkout; `nothing to land` when nothing changed, else `landed <sha8> on main: <message>` |

Without `--land` it edits the files in the checkout. `no spec NNN in <dir>; bmesh spec list shows the ids` for an id that isn't there.

#### `bmesh spec template`

```
bmesh spec template [--repo R]
```

Prints the spec template: frontmatter with guide lines, then the sections `Opportunity`, `Proposal`, `What you'll see`, `Verification`, `Shown`, `Risks and the alternative considered` and `Needs from the operator`. A repo's own `.bmesh/briefs/spec.md` wins. In bmesh's own repo it adds an `## Upgrading` section.

#### `bmesh spec steps`

```
bmesh spec steps [NNN] [--repo R] [--tick N,N [--note W]]
```

A spec's `## Needs from the operator` steps (one `-` line each; `[<box>]` first for a step one box does, `check: <command>` last when a command can tell it's done) and which are ticked, as the hub records them. Without an id, every spec with steps open. `--tick` records steps done on one spec (`--note` says how). Prints `NNN <title>:` and a line per step, or `steps: none open`. [`bmesh status`](#bmesh-status) lists a landed spec's open steps.

#### `bmesh spec verified`

```
bmesh spec verified [--commit C]
```

Prints the verified line `land` would write for a commit's tree (default `HEAD`), from the results recorded for it: `verified: <entries>` (see [The verified line](#the-verified-line)), or `no results for HEAD's tree; run the routines first (bmesh routine run verify)` (exit 3).

#### `bmesh spec rulings`

Prints the fixer's rulings (see [The fixer](#the-fixer)).

### `bmesh build`

```
bmesh build <repo> <NNN> [<NNN>...] [--model M] [--effort E] [--family F] [--hold land|now] [--context <text|->] [--force]
bmesh build --cancel <job-id>
```

Starts a lead per spec on the repo's `host`. Picking a spec is building it: nothing is written to the ledger, and the spec reads as it was until its lead lands it `done`.

| Flag | What it does |
|---|---|
| `--model M` | the leads' model (default each spec's `judge`, else `[models] lead`); on a batch it overrides every judge |
| `--effort E` | `low`, `medium`, `high`, `xhigh` or `max` (default `[models] lead_effort`) |
| `--family F` | join this build family (default a fresh `<repo>-build-<N>`) |
| `--hold land\|now` | start each lead held at this gate (see [Holds](#holds-approvals-queued-and-gates)) until [`bmesh release`](#bmesh-release) |
| `--context T` | the operator's words for these leads' briefs (`-` reads stdin) |
| `--force` | start past another family still running, past its pending feedback, and past a red `main` |
| `--wait D` | how long to wait for another box to start them (default 2m) |
| `--cancel ID` | cancel a queued build job by id (`build cancelled <id>`) |

**Where.** A repo whose `host` is another box is sent there as a box command (see [Box commands](#box-commands)); `bmesh: build on <host>: job <id>` on stderr, then that box's answer. From a session, `build` always goes through the hub this way. A fixer may queue one only while it is live on its own box, for its own repo under `--family <its path>`, with no `--force` and no `--context` (`fixer <path> may only queue non-forced build (without operator context) for repo <repo> under family <path>`), and only of `accepted` specs; its build passes the pending feedback of the family it clears, which it drains at its end.

**What it checks**, before any lead starts: the repo is `ship`; `main` levels with origin; each id is a spec on `main`; another family of the repo is neither running nor waiting on its fixer (the build family gate, see [Build families](#build-families-and-the-fixer)); and `verify` passes at `main`'s code head, from its recorded result or run now in a fresh worktree (stderr: `verify main <sha8>: ok t:<tree8> (recorded|ran)`, `verify main <sha8>: running at t:<tree8>`, `verify: <repo> defines none`). `--force` notes each check it passes: `--force: past <what>`.

**Each spec.** A lead starts immediately when the spec is neither `done` nor `rejected`, has no live lead, names no lower spec still to build in its body (`NNN`, or a range `NNN to NNN`), fewer than three leads of the repo are working, and the box is below `[runner] max_leads`; the lead is node `<repo>-NNN` on its own branch and worktree, with a brief rendered from the `build` template (its spec, the repo's done rule, the operator's words, and a setup step when the repo names one). It follows the `lead` skill. When a spec waits on a lower spec, the three-lead repo cap, or `[runner] max_leads`, `bmesh build` persists it as a queued job on `build.<host>` (idempotently per spec) in the same family; the host's `bmesh serve` starts it automatically in FIFO order once the blocker clears, holds the family's fixer until every queued build in that family has finished, and surfaces any start failure under `bmesh status`'s `needs you:`.

**Output.** One spec started prints its JSON, `{"path","thread","branch","worktree","model","spec","family"[,"hold"][,"warnings"]}`; `warnings` names commands its spec shares with others. Queued or batched specs print a line each: `started NNN <title>: <path> on <model> (thread <id>, family <F>)`, `queued NNN <title>: job <id> (waits on ..., family <F>)` (or `already queued`), or `building|not started NNN <title>: <why>`. `--json` prints them as an array (carrying `job` for queued entries).

**Refusals.** `refused: <repo> is <mode>; builds are for ship repos only`; `no spec NNN on main in <path>`; `refused: spec NNN is done`; `refused: spec NNN was declined[: <reason>]`; `refused: spec NNN is building: <path> (<state>)`; `refused: spec NNN has no judge; pass --model`; `refused: spec NNN is <status>; a fixer builds only accepted specs`; `held: family <F> still runs <path> (<state>) (pass --force to build past it)`; `held: family <F> has N queued build(s) (pass --force to build past it)`; `held: family <F> has N feedback pending for its fixer (pass --force to build past it)`; `main is red at <sha8>: verify fail t:<tree8> (<how>); build its fix with --force`; `refused: node <path> is taken (<state>)`; `build on <host>: job <id> is queued; it runs when <host>'s daemon claims it (bmesh routine wait <id>)` (exit 5) when that box doesn't answer within `--wait`.

### `bmesh land`

```
bmesh land [--sync] [--cancel] [--spec NNN] [--size XS|S|M|L|XL] [--text "<done line>"] [--wait D]
```

A lead hands its landing to its box's daemon: `land queued <path>: this box's daemon lands it and tells you how it went`. The worktree must have no changes not committed. The daemon lands it (below) and puts a message in the lead's inbox and its session: `landed: <done line>`, or `landing refused: <why>` (omitting passing inline routine output from the log, and appending a rework nudge on every third judged review refusal — 3, 6, 9, …), the lead's state back to `working`. A lead held at `land` is moved to `held` instead. `--cancel` withdraws a queued landing (`land cancelled <path>`); one the daemon is landing stops before its push.

| Flag | What it does |
|---|---|
| `--text T` | the done line the operator reads: the landed node's text |
| `--cancel` | withdraw a queued landing |
| `--sync` | land this worktree's branch here and now, as the box (never from a session) |
| `--spec NNN` | with `--sync`: the spec it lands (default the node's) |
| `--size S` | with `--sync`: raise the size as built; the review is sized by the largest of the spec's `size` on `main`, on the branch, and `--size`, so it never lowers it; `XS` and `S` land on verify alone |
| `--wait D` | with `--sync`: how long to wait for the lease and the review (default 30m) |

**A landing**, by the daemon or `--sync`, under the `land.<repo>` lease (one landing of a repo at a time, across boxes), prints a line per step:

1. `fetch origin/main <sha8>`, then `rebase onto <sha8>` when the branch is behind. A conflict is put back: `refused: the rebase onto <sha8> conflicts; nothing is pushed: rebase onto origin/main yourself, resolve, commit and land again`.
2. The spec must read `done` in the branch: `refused: spec NNN reads <status> on <branch>; a spec lands with its code reading done: bmesh spec set --id NNN --status done, commit it, then land again`.
3. A result for every routine the row lists, for the landed tree, each kind loaded from `origin/main` (`main` with no origin), never the branch: a recorded one (`<kind> ok t:<tree8> (recorded)`), a model kind's carried from an earlier tree with the same diff (`<kind> ok (carried from t:<tree8>: the diff is unchanged)`), an `inline` kind run here (`<kind> ok t:<tree8> (ran here)`), or a fresh one queued and waited for (`<kind>: queued <job> on t:<tree8>`, the branch pushed first so another box can fetch it). `review` is skipped for size `XS` or `S`: `review: none (size S)`. When the size is `L` or larger and `origin/main` defines `.bmesh/routines/verify-full.toml`, `verify-full` is also required. The size is the largest of the spec's `size` on `main` (`M` when `main`'s ledger doesn't read), on the branch, and `--size`. A queued `review` job carries its text, `base: <merge-base sha>` and `spec: <spec path>`, and its effort, `medium` (for `M` or no size) or `high` (for `L` or larger), both set by bmesh. Only results a box or the operator recorded count. A queued routine is run by a box that fetches the repo from its origin, so a repo with no origin lands only on `inline` kinds and recorded results.
4. `verified: <entries>`, then `trailers <sha8>: Spec NNN, Verified`: HEAD reworded to carry `Spec: NNN` and `Verified: <entries>` (see [The verified line](#the-verified-line)).
5. The lead's hold, checked again right before the push.
6. `push origin main <sha8>`; the repo's main checkout on this box fast-forwards, and every box levels to it (`repo.landed`). A push `main` refused because it moved starts again from the fetch (`main moved; again from the fetch`), three times at most.
7. `landed <sha8>` (`--sync`); the lead's node goes `done` with the done line, its landing `landed`.

**Refusals.** `refused: <worktree> has changes not committed; commit them, then run bmesh land again`; `refused: land runs on a lead's branch, not "main"`; `refused: <worktree> is on <branch>, not the lead's branch <branch>`; `refused: nothing to land: HEAD is on origin/main`; `refused: no spec NNN in <worktree>; a spec lands with its code: commit it on this branch, then land again`; `refused: <repo> runs routine <kind>, but origin/main has no .bmesh/routines/<kind>.toml; nothing is pushed` (`main` with no origin); `--size "<s>", want XS, S, M, L or XL` (exit 2); `refused: <kind> has no result for t:<tree8>; run it (bmesh routine run <kind>), then land again`; `refused: <kind> fails at t:<tree8>; fix it, commit and land again`; `refused: <kind> fail|cancelled at t:<tree8>:` and the job's output (from the top up to 24 KiB for a model kind, the last 30 lines for a command kind); `refused: held: <text>; nothing is pushed: end your turn, and land again once released`; `land needs --spec NNN`; `lease land.<repo> is still held; nothing is pushed: run bmesh land again` (exit 5); `main kept moving; nothing is pushed: land again` (exit 5); `refused: lease lost: <why>; land stopped: run bmesh land again`.

### `bmesh hold`

```
bmesh hold <path> [--gate land|now] --text T
```

Puts a lead hold on a lead: at gate `land` (the default) its landing is refused and a queued one moves it to `held`; at gate `now` it is told to stop at its next inbox read. The lead gets a `hold` inbox message `held at <gate>: <text>. Run bmesh node event progress --text "held" and end your turn; bmesh release wakes you.` Prints `held <path> at <gate>`. `refused: <path> is a <role>; only a lead is held`.

### `bmesh release`

```
bmesh release <path> [--text T]
```

Lifts a lead's hold and wakes it with a `release` message, `released[: <text>]`. Prints `released <path>`, or `<path>: not held`. Releasing a repo is [`bmesh repo release`](#bmesh-repo-release).

### `bmesh fix`

```
bmesh fix [--repo R] [--family F] [--model M] [--effort E]
```

Starts the fixer on a repo's pending feedback: node `<repo>-fix-<N>`, role `fixer`, on the row's `host` (another box's through the hub), on `[models] lead` unless `--model`. Its brief is the embedded `fix` template, which carries the rulings; it follows the `fix` skill. The repo is `--repo`, else the one bmesh is built from, else this directory's. `--family` is the build family whose feedback it rules on (the daemon's start passes it); without it, the repo's one build family with feedback pending. The daemon starts one on its own (see [The fixer](#the-fixer)). Prints `fix: <path> started (thread <id>, <model>, on <box>)`.

**Refusals.** `refused: <repo> is <mode>; fixes are for ship repos only`; `refused: no build family of <repo> has feedback pending`; `refused: families <F>, <F> have feedback pending; pass --family`; `refused: <box> is a secure box; a fixer never runs on one`; `refused: <box> is an admin box on a multi-box mesh; a fixer never runs on one`; `refused: fixer <path> is <state>; one fixer writes the queue`.

## Fleet

### `bmesh repo`

```
bmesh repo list|show|add|edit|remove|import|export|sync|scaffold|prune|release ...
```

The hub's repo registry, the one list of repos every box reads (see [The registry](#the-registry)), and what acts on its checkouts.

#### `bmesh repo list`

`bmesh repo list [--json]`: one line per row, `<name>\t<mode>\thost <box>\t<remote>\troutines <kinds>`.

#### `bmesh repo show`

`bmesh repo show <name> [--json]`: the row as a `repos.toml` table, then `auto_clone = true|false`, `plugins = [...]` and `next spec id NNN`. `<name> is not in the registry (bmesh repo list)` for a name that isn't.

#### `bmesh repo add`

```
bmesh repo add <name> --path P [--mode M] [--remote U] [--host B] [--key value]...
```

Adds a row: `added <name>`, or only the `proposed:` line below when the admin box must approve it. `refused: <name> is in the registry; bmesh repo edit <name>`; `--setup-timeout needs --setup: <name> has no setup command` (exit 2).

| Flag | Row field |
|---|---|
| `--path P` | `path`, the checkout's path on every box (`~` is the home) |
| `--mode M` | `mode`: `ship` (default), `companion`, `publish`, `fork` or `dormant` |
| `--remote U` | `remote`, the origin URL |
| `--host B` | `host`, the box its builds, rounds and fixes run on |
| `--ux-host B` | `ux_host`, the box a round's UI/UX thread runs on |
| `--pin TAG` | `pin`, the release its checkouts stay at |
| `--verify a,b` | `verify`, the verify commands |
| `--surfaces a,b` | `surfaces`, the UI surfaces a round screenshots |
| `--routines a,b` | `routines`, the routine kinds a landing needs (default `verify,review`) |
| `--code a,b` | `code`, the pathspecs that count as code for a release and the update's code head |
| `--plugins a,b` | `plugins`, the plugins the repo carries for every harness (`*` for all) |
| `--setup CMD` | `setup`, the install command a fresh worktree runs |
| `--setup-inputs a,b` | `setup_inputs`, the pathspecs whose change makes setup stale |
| `--setup-timeout D` | `setup_timeout`, its cap (default 10m) |
| `--auto-clone` | `auto_clone`, clone it on every box that lacks it |

**Who may.** The operator on a single box and the admin box write the registry directly; a row edit that changes what a box runs (its `verify`, `setup`, `routines` or `plugins`) is signed with the admin box's approval key behind a dialog. Another box's edit becomes an approval for the admin: `proposed: approval <id> waits on the admin box (bmesh box approve <id> there)`. A node never edits the registry.

#### `bmesh repo edit`

`bmesh repo edit <name> [--path P] [--mode M] ...`: sets the flags given, as `add` takes them, and leaves the rest: `edited <name>` (or `proposed: ...`).

#### `bmesh repo remove`

`bmesh repo remove <name>`: `removed <name> from the registry (its checkouts stay)` (or `proposed: ...`).

#### `bmesh repo import`

`bmesh repo import <repos.toml>`: writes every row of a `repos.toml` (see [repos.toml](#repostoml)) to the registry, keeping a row's `plugins` and `auto_clone`: `imported <name>` each.

#### `bmesh repo export`

`bmesh repo export`: prints the registry as a `repos.toml`, for a backup or a bulk edit to import again.

#### `bmesh repo sync`

```
bmesh repo sync [<name>] [--dry-run]
```

Levels this box's checkout of a repo (or every repo but `dormant` ones) with origin and tells every box, whose leveler fast-forwards its own at once (see [The leveler](#the-leveler)): `<repo>: main <sha8>; every box levels to it`, `<repo>: not cloned here (<path>)`, or `<repo>: <why>` for a checkout it won't move. `--dry-run` prints `<repo>: would level main (at <sha>) with origin and tell every box`. It runs as the box.

#### `bmesh repo scaffold`

```
bmesh repo scaffold <repo> [--check]
```

Gives a `ship` repo what a build expects, from its row and this binary: the `bmesh:done`, `bmesh:proposals`, `bmesh:mesh` and `bmesh:rules` blocks in `AGENTS.md`, `docs/proposals/README.md` and `assets/`, `.bmesh/config.toml` with the row's `[setup]`, and a `.bmesh/routines/<kind>.toml` for each kind the row names that bmesh ships an example of. `<repo>` is a row's name, or a checkout or worktree of one (written in place). It prints `wrote <file>` each, or `<repo> is scaffolded`; `bmesh: the row lists no verify commands, so the verify kind was not written` on stderr. `--check` writes nothing, prints the unified diff and exits 1 when there is any. A rules block edited by hand is kept and its marker reads `customized`. `<repo> is <mode>; only ship repos are scaffolded` (exit 2).

The row's host scaffolds a repo on its own whenever the row or bmesh's version changes (see [Auto-scaffold](#auto-scaffold)); this command is for a first scaffold, the rules interview and a check.

#### `bmesh repo prune`

```
bmesh repo prune [<name>] [--apply]
```

Judges this box's bmesh worktrees and `bmesh/*` branches of a repo (or every repo): one row each, `<repo>\t<action>\t<what>\t<why>`, the action `keep` or `remove` in a dry run and `keep`, `removed` or `failed` with `--apply`. A worktree goes when its node is done (or gone from the hub), it is clean and merged; anything else is kept with its reason (`node <state>`, `uncommitted changes`, `unmerged`, `no bmesh node`, `not bmesh's (T3 cleans its own)`). A dry run unless `--apply`: `dry run: --apply removes the remove rows`. The daemon prunes done worktrees on its own after `[prune] after`.

#### `bmesh repo release`

```
bmesh repo release <repo> [--minor|--patch] [--dry-run]
```

Tags the repo's code head on `main` (the newest commit under its `code` paths, read from `origin/main` after a fetch) as the next `vX.Y.Z` and pushes the tag: an annotated tag whose message is `<repo> vX.Y.Z` and a line per spec landed since the last release, `NNN <title>`. The first release is `v0.1.0`; after it the minor version goes up when a spec landed since is a `feature`, else the patch version, unless `--minor` or `--patch` says which.

Prints `released <repo> vX.Y.Z at <sha8> (<specs>)` (`; no origin, so it is local only` without one), `already released <repo> vX.Y.Z at <sha8>`, or with `--dry-run` `would release <repo> vX.Y.Z at <sha8> (<specs>); --dry-run tags nothing` and the message. `--json` prints `{repo, tag, commit, specs, pushed[, dry_run]}`.

**Refusals.** `nothing to release since vX.Y.Z: nothing under code changed`; `held: family <F> still runs <path> (<state>)` and `held: family <F> has N feedback pending for its fixer`; `main is red at <sha8>: ...` when verify fails at the code head.

### Rule sets

The engineering rules `bmesh repo scaffold` can write into a repo's `AGENTS.md`, one set per name on the `rules` marker; pick any, combine them, or none. All but `ponytail` are in bmesh's own words, loosely after the principles of [pstack](https://github.com/cursor/plugins/tree/main/pstack) by Lauren Tan (MIT); `ponytail` is the rules of [ponytail](https://github.com/DietrichGebert/ponytail) by DietrichGebert (MIT), copied whole from the release `third_party/ponytail/PIN` names. Once written, the text is the repo's to edit: scaffold keeps an edited block (see [`bmesh repo scaffold`](#bmesh-repo-scaffold)), and where the rest of `AGENTS.md` says otherwise, the rest wins.

**`core`**, for every repo (the default):

- Make the smallest change that solves the problem. Delete what's dead before adding.
- Read the code before you change it, and say what you learned before deciding.
- When the `pick-principles` skill is installed, use it before designing, building, debugging, migrating or deleting, or briefing a builder.
- Fix the first place it went wrong, not where it showed. A guard is a fix only when the state it handles is legitimate.
- Prove it works on the real thing: run it the way a user would. Passing tests prove only what they reach.
- When two fixes have failed on the same assumption, stop and test the assumption.
- A rule you've had to state twice becomes a check or a script, not a third sentence.
- Do reversible work, then report it. Ask only what no experiment or reading can settle.
- Before trusting a number (a timing, a speedup, a count), find what limits it and rule out that it measured something else.

**`design`**, for code that holds state or runs concurrently:

- Name the data shape before writing logic.
- Keep the domain in one structure (a type, a table, a state machine), not in conditionals spread across files.
- Check input where it enters the system. Inside, trust your own types.
- One writer per file, branch, key or record. Remove the sharing before reaching for a lock.
- Make steps safe to run twice, so a retry after a crash ends in the same state.
- When a new API replaces an old one, move every caller and delete the old one in the same change.

**`tests`**, for a repo with tests:

- Test what callers can observe, not how the code does it. A test that breaks on a rename is testing internals.
- Test through the real entry point (the command, the package's public functions) where you can.
- A piece isn't done while no test exercises its code.
- A flaky test is a bug. Find the cause rather than retrying it away.
- Test as narrow as the phase: while changing code, the one test that covers it, by name (else its file); when a piece is done, its package or module; the repo's verify once the code is final (incremental for XS/S/M, full suite via `verify-full` for L/XL).
- Go deep as late as you can: fakes and unit tests in the loop; the real entry point when a piece is done; browsers, devices and repeated runs once, before landing.

**`tdd`**, an add-on to `tests`, apart from it because the cycle, not the text, is what costs tokens:

- Write the failing test first, and watch it fail for the reason you expect.
- Write the least code that makes it pass, then tidy with the test passing.
- Give each behaviour the change names its own failing test.

**`prose`**, for a repo whose product is text (docs, skills, briefs):

- Say what a thing does, with the mechanism or a number, not how it feels.
- Short sentences, one idea each, in the active voice.
- Plain words: "use", not "leverage". "Is", not "serves as".
- A comment says why, when the code can't show it. Delete comments that narrate what the code does.
- Cut filler, hedges and closing summaries that repeat the text above them.

**`ponytail`**, for a repo whose agents should write the least code a change needs; longer than the rest, and it shares `core`'s smallest change and root-cause fix:

You are a lazy senior developer. The best code is the code never written. You solve the whole problem with the least new code. End your reply with one or two lines: what you skipped or did not check, and any risk the user must know.

**Before you write**

Read the task and the code it touches. List every place your change must reach: callers, tests, fixtures, config, exports. Check what your change could break for users: data it would destroy or expose, callers that stop working. That is scope. Extra features are not.

**The smallest complete change**

Take the first option that fully works:

1. Does it need to exist? Skip features, options and flexibility nobody asked for, and name them in one line. A vague request ("build me X") gets the smallest version that does the core job.
2. Already in this codebase (a helper, component, service, pattern)? Use it the way the surrounding code does.
3. Standard library or a platform feature? Use it, unless the project has its own. A house component beats a native widget.
4. An installed dependency? Use it. Never add a dependency for a few lines.
5. Can it be one line a reader gets at a glance? One line.
6. Otherwise: the minimum code that works.

- Be lazy about the solution, never about the change itself: finish every part the task needs, including the callers, tests and fixtures your change breaks.
- No abstraction, wrapper, type conversion, option, config, boilerplate or "for later" code nobody asked for. Keep values in the form the platform already gives you. Deletion beats addition. Keep the structure the codebase already has: its layers, interfaces and conventions.
- The shortest working diff wins, once you know everything it must touch. A one-liner that needs decoding is not short.
- Comment only the why the code cannot show, in one line.
- Bug fix: before you edit, grep every caller of the function you touch, then fix the root cause once in the shared code.
- Code you move or merge keeps its error handling and validation.
- Between options of equal size, take the one that is correct on edge cases.
- Lazy code without its check is unfinished: new non-trivial logic (a branch, a loop, a parser, money or security, or a whole new script or app) leaves one small test or an assert-based self-check. Trivial changes need none.
- A shortcut with a known limit gets a code comment in this form: `shortcut: <the limit>, <when to upgrade>`.

Never cut: validation at trust boundaries, error handling that prevents data loss, security, accessibility, the calibration real hardware needs, anything the user asked for.

From [ponytail](https://github.com/DietrichGebert/ponytail) v5.4.0 by DietrichGebert (MIT).

### `bmesh box`

```
bmesh box list|here|notes|invite|approve|deny|revoke ...
```

The boxes on the mesh, and the approvals waiting on this one.

#### `bmesh box list`

`bmesh box list [--json]`: one line per box, `<box>\t<role>\tonline|offline\t<os> <version>\tcpu N%, mem N%, disk N%`, and its T3 warning when it has one. A box is online while its heartbeat (every 30 seconds) is recent.

#### `bmesh box here`

`bmesh box here`: the session line, one line from a file the daemon rewrites every minute (`this-box.txt` in the state dir), never the hub; nothing on a box that isn't set up. The session hook prints it at the start of every session:

`this box is <box>[ (admin)]; secure: yes|no; on the mesh: <the other boxes>`

each other box `<box> (awake|asleep <age>[, secure|admin])`, or `no other box` alone, `; waiting for your approval: "<summary>", ... (bmesh box approve)` when approvals wait on this box (each summary quoted, stripped of control characters and cut to 80 characters), and ``; notes: `bmesh box notes` `` when any box has notes. A file older than three minutes gets `; as of <age> ago, not updated since` (a daemon stopped, or cut off from the hub).

#### `bmesh box notes`

`bmesh box notes [<box>] [--json]`: every box's notes, `## <box>` and its text, as the hub holds them from their heartbeats; this box's from its own `notes.md` beside the config. A box keeps there what a session on it should know (its services, what it can't reach); the heartbeat carries the first 16 KB. `notes: none for <box>` for a box with none; with no hub, this box's own (`bmesh: no hub (<why>): this box's notes only` on stderr).

#### `bmesh box invite`

```
bmesh box invite <name> [--role worker|secure|admin] [--ttl D]
```

On the admin box (another box refuses before any key prompt: `refused: <box> is a <role> box; only the admin box may invite boxes`): a one-time invite for a new box, good for `--ttl` (default 1h), signed with the approval key behind a dialog (gate 1, see [The three approval gates](#the-three-approval-gates)). Prints

```
invite for <box> (<role>), good until HH:MM:
  <id>-<secret>
on <box>: bmesh init --hub <url> --invite <the code>
```

The code is held in the hub's memory only; three join attempts with a wrong secret burn it.

#### `bmesh box approve`

`bmesh box approve [<id>]`: approves this box's pending approvals, or the one named (by id or by its repo): `approved <id>: <summary>`, or `approvals: none pending`. A `level` approval (a secure box's checkout move) is signed with this box's approval key over exactly the box, approval, repo and commit, behind a dialog listing the commits it moves through; the secure box checks that signature itself before it moves. Only a repo's newest move waits: a new level approval expires that box's pending ones for the same repo. A `repo_edit` (another box's proposed registry edit, on the admin box) is applied, behind a dialog naming the row's `verify`, `setup`, `routines`, `plugins` and `auto_clone`. It runs in a terminal on the box the approval belongs to; a session can't (the approval key refuses). `refused: <box> has no approval key to sign level <id> with (bmesh init made none)`.

#### `bmesh box deny`

`bmesh box deny [<id>]`: denies one pending approval (`denied <id>`), signed with the approval key behind a dialog when this box has one; with several pending, name one (`N approvals pending; name one (bmesh box deny <id>)`).

#### `bmesh box revoke`

`bmesh box revoke <name>`: on the admin box (`refused: <box> is a <role> box; only the admin box may revoke boxes`), removes a box from the mesh, signed with the approval key behind a dialog (gate 1): its key and every node token it minted stop working, and its streams end at their next ping. Prints `revoked <name>`.

## Agent plumbing

### `bmesh node`

```
bmesh node whoami|event|send|inbox|stop|forget|executor|feedback|context|usage|setup ...
```

What a session reports and reads, as its node (see [Synopsis](#synopsis) for how a command finds its node).

#### `bmesh node whoami`

Prints the node this command acts as.

#### `bmesh node event`

```
bmesh node event started|progress|ask|blocked|stopped|done [--text T] [--commit SHA]
```

Reports what happened, moving the node's state (see [Nodes and their states](#nodes-and-their-states)): `started` to `working` (from `working` it is a progress line), `progress` keeps the state with a new line of text, `ask` to `asking`, `blocked` to `blocked`, `stopped` to `stopped`, `done` to `done`. Prints the event and the node, `started <path>`, `progress <path>`, `ask <path>`, `blocked <path>`, `stopped <path>` or `done <path>`, and `done <path> <sha8>` for a done with a commit.

A lead's `done` names its landing, `--commit` a commit on `main` (a landing by the daemon or `land --sync` marks the lead done itself): that commit must carry the lead's spec in its `Spec` trailer and a `Verified` trailer every entry of which passes, is for that commit's tree (or carried from an earlier tree by the same diff) and is backed by a result a box or the operator recorded, and that names every routine of the repo's registry row (`review` left out only when the spec's `size` is `XS` or `S` at that commit and at every commit back to the landing before it; `verify-full` also required for `L` or larger when `.bmesh/routines/verify-full.toml` existed on the parent commit).

**Refusals.** `event "<e>": want started, progress, ask, blocked, stopped or done`; `a lead's done names its landing: --commit SHA (land does it for you)`; `refused: <sha8> is not on origin/main; land it first (bmesh land)`; `not done: <sha8> has no Spec trailer; pass --commit the commit bmesh land printed as landed`; `not done: <sha8>'s Verified trailer is missing required routine <kind>; pass --commit the commit bmesh land printed as landed` and the other `not done: <why>; pass --commit the commit bmesh land printed as landed` lines; `refused: <path> is <state>: <why>` for a move the state machine doesn't allow (nothing leaves `done`).

#### `bmesh node send`

`bmesh node send <path> <text|->`: puts a message in a node's inbox (`-` reads stdin): `sent <path> #N`. The daemon of the node's box wakes an idle session with it. From a session the message is from the session's node; from a terminal, from the box or the operator.

#### `bmesh node inbox`

`bmesh node inbox [--peek] [--json]`: the node's unread messages, each `#N <kind> from <actor> at <time>:` and its body, then marked read (`--peek` leaves them unread); `inbox: empty` when there are none. A lead held at `now` also gets `held now: <text>; end your turn: bmesh release wakes you`. Kinds: `message`, `report`, `reply`, `hold`, `release`.

#### `bmesh node wait`

`bmesh node wait [--for landing|inbox] [--timeout D] [--json]`: blocks on the hub's event stream (`GET /v1/stream?tail=1`, with a 30 s fallback poll) until a breaker trips for this node, while holding an advisory lock (`<state dir>/waiters/<path>.lock`) so the box's daemon knows a live waiter owns the wake (suppressing duplicate runner sends and holding `silent` and `settle` until the waiter exits). Run in a harness's background (paired with `t3_background_wait` on T3 Code) so a landing lead stays active instead of showing Done while idling.

- `--for`: `landing` (auto-inferred when `ready_phase` is `queued` or `state` is `landing`) or `inbox` (default otherwise).
- `--timeout D`: safety auto-release timeout (default `25m`); on expiry, prints `timeout after <D> (state: <state>, ready: <phase>)` and exits 5.
- **Breakers:** actionable unread inbox messages (printed in `node inbox` format and marked read before the lock is released; while `landing` is `queued`, `release` and non-`now` `hold` messages are ignored so holds/releases never wake a lead into an active landing); in `landing` mode, `ready_phase` becoming `landed`, `refused`, `cancelled` (once `state` leaves `landing`), or `""` (`no landing queued (state: <state>)`); `state` becoming `stopped` (`stopped: do nothing and end your turn immediately`); or the node being deleted (`gone: <path> deleted; do nothing and end your turn immediately`).
- **Refusals:** `refused: another waiter is already active for <path>` (exit 3); `refused: cannot lock <path>.lock: <err>` (exit 3).

#### `bmesh node stop`

`bmesh node stop <path>`: the node's box interrupts its session, marks it `stopped` and drops what its runner keeps about the thread. Sent to the node's box as a box command (see [Box commands](#box-commands)); that box's answer is printed.

#### `bmesh node forget`

`bmesh node forget <path>`: removes a node that isn't live (`done`, `blocked` or `stopped`): its box removes its worktree and branch when they are clean and merged, and forgets it there and on the hub, printing what it removed and kept; a node with no box is forgotten on the hub (`forgot <path>`). `refused: <path> is <state>; stop it first (bmesh node stop <path>)`; `refused: <path>'s box kept it (above); settle its worktree there, then forget it again`.

#### `bmesh node executor`

```
bmesh node executor new --name N [--base REF] [--model M] [--json] | executor list | executor remove <name> [--force]
```

A lead's executors: nodes under it, each building one piece on its own branch.

- `new` makes the executor's worktree and branch (`<lead branch token>-<name>`) from the lead's `HEAD` (or `--base`), registers node `<lead>.<name>`, and prints its brief: the header the executor's prompt starts with (`You are executor <path> in buildermesh. ...`), a piece template to fill in, and, below `----- for the lead, not the prompt -----`, how to start it (T3's `delegate_task` on a `t3` box, the Agent tool on a `claude` box) and when to resume it. `--json` prints `{path, branch, worktree}` instead. `--name` is `[a-z0-9-]`; `refused: <lead> has no worktree on this box`.
- `list` prints each executor, `<path>\t<state>\t<branch>\t<head>`.
- `remove <name>` removes its worktree and branch once its branch is merged into the lead's (`removed <path>`); `--force` removes it unmerged. `no executor <path> on this box` for a name that isn't one.

An executor reports with `bmesh --node <path> node event done --commit <sha> --text "<report>"`; its lead reads the report with [`bmesh status <path>`](#bmesh-status) or `executor list`.

#### `bmesh node feedback`

```
bmesh node feedback add "<text>" [--where W] [--fixed SHA] | feedback list [<family>] | feedback drain <family>
```

Friction a node hit outside its own work, queued for its build family's fixer (see [The fixer](#the-fixer)).

- `add` records one issue against the node's family and repo: `feedback #N for <family>`. `--where` names the file or command it is about; `--fixed` the commit that already fixed it.
- `list` prints a family's pending issues (default the node's own family), `#N <from> (<repo>[, <where>]): <text>`, or `feedback: none pending for <family>`.
- `drain <family>` marks every pending issue of the family drained: `drained N from <family>`. A box daemon, the operator, or the family's own lead or fixer may drain.

#### `bmesh node context`

```
bmesh node context [--json]
bmesh node context compact [--state-file P] [--keep T] [--pause]
```

How much context this session holds and what to do about it, from the session's own transcript (Claude Code's `CLAUDE_CODE_SESSION_ID`, Codex's `CODEX_THREAD_ID`, or Antigravity's `ANTIGRAVITY_CONVERSATION_ID`): `context <N>k (<harness> session <id>)` (or `<N>k/<W>k` when the harness reports the model's context window), with advice past `[context] nudge_from` (`: <advice>`), `context: no session bmesh can measure (...)`, or `context: none for <path>, a node under another: its lead's session acts on the context`. Every other bmesh command a session runs ends with that line on stderr once the session passes `nudge_from`, and the daemon checks idle working sessions between turns (see [Session context](#session-context)).

`compact` queues the harness-appropriate compaction (and resume) into this session's T3 thread (one combined `/compact` turn for Antigravity, two messages for Claude Code and Codex; `--pause` queues `/compact` alone without resuming): `Queued the compaction and the resume message into T3 thread <id>; they run after this turn.`, `Queued the compaction into T3 thread <id>; it runs after this turn.`, or outside T3 prints the messages for the operator (`No thread to send into; ask the operator to send, in order:`). Refused for a child node.

#### `bmesh node usage`

`bmesh node usage [<path>] [--since D] [--repo R] [--json]`: tokens by agent over `--since` (default 24h): `<agent>\t<role>\t<box>\tread <N>\tout <N>\t<models>`, or `usage: none in the last <D>`.

#### `bmesh node setup`

```
bmesh node setup [--check] [--force]
```

Runs the repo's setup command (its `.bmesh/config.toml` `[setup]`) in the worktree the current directory is in, when the installs aren't current for its `inputs`: `setup: ran (<command>) in <time>`, `setup: current (<command>)`, or `setup: none (.bmesh/config.toml names no [setup])`. `--check` runs nothing and exits 1 when the installs are `stale` or `missing` (`setup: stale (<command>); run bmesh node setup`); `--force` runs it anyway. A failed run prints its output and `<why>; its output is above: fix what it says (the command is [setup] in .bmesh/config.toml), then run bmesh node setup again`. A routine run and a landing run it first.

### `bmesh routine`

```
bmesh routine list|status|run|queue|wait|result ...
```

The repo's routine kinds (see [Routines](#routines)), from the checkout the current directory is in.

#### `bmesh routine list`

`bmesh routine list [--json]`: each kind in `.bmesh/routines/`, `<kind>\t<mode>\tN queued\t<models>`.

#### `bmesh routine status`

`bmesh routine status [<kind>] [--json]`: routine jobs queued or running on the hub, `<job>\troutine.<kind>\t<repo>\t<status>\t<sha8>\t<box>`, or `routines: none queued or running`.

#### `bmesh routine run`

```
bmesh routine run <kind> [--commit C] [--model M] [--rerun] [-- args...]
```

Runs a kind here, in this worktree, at a commit whose tree is the worktree's (default `HEAD`), after the repo's setup, and records the result: its output, then `<kind> ok|fail t:<tree8>`; exit 1 on a fail. A deterministic kind with a recorded result for the tree (and args) prints it with `(recorded by <who>)` and runs nothing, unless `--rerun`. `--model` picks a model kind's model (default its first). With no hub it runs and records nothing. `refused: the worktree has changes not committed; a result is for a commit's tree`; `no routine kind "<k>" here (.bmesh/routines/<k>.toml)`.

#### `bmesh routine queue`

```
bmesh routine queue <kind> [--commit C] [--model M] [--rerun] [-- args...]
```

Queues a `fresh` kind on the hub for any box that runs routines: `queued <job> <kind> t:<tree8>` (`--json` prints the job). The branch is pushed first, so a box elsewhere can fetch the commit. A deterministic kind with a recorded result prints it instead, unless `--rerun`. `kind <k> is inline: bmesh routine run <k>`.

#### `bmesh routine wait`

`bmesh routine wait <job> [--timeout D]`: waits for a job (default 30m) and prints its output; exit 1 when it failed, 5 when it is still queued or running at the timeout (`job <id> is still queued|running`).

#### `bmesh routine result`

```
bmesh routine result find <kind> [--commit C] [--model M] [-- args]
bmesh routine result record <kind> --ok|--fail [--commit C] [--model M] [--output F|-]
```

`find` prints the recorded result for a commit's tree, `<kind> ok|fail t:<tree8> m:<model> by <who> at <time>`, or `no <kind> result for t:<tree8>` (exit 3). `record` records one, as this box or node: `recorded <kind> ok|fail t:<tree8>`. A landing counts only results a box or the operator recorded.

### `bmesh lease`

```
bmesh lease acquire|renew|release|force-release|run <slot> [--ttl D] ...
```

Hub-clock mutex leases, for hardware, a shared resource, or one landing of a repo at a time (`land.<repo>`, which `land` takes). `--ttl` defaults to 10m, at most 30m; expiry is the hub's clock, never the caller's.

- `acquire <slot>`: `<slot> held by <holder> until <time>`, or `<slot> is held: <why>` (exit 3).
- `renew <slot>`: `<slot> held until <time>`.
- `release <slot>`: `<slot> released`.
- `force-release <slot>`: frees a slot another holds (the operator's or a box's): `<slot> freed`.
- `run <slot> [--ttl D] -- <cmd...>`: waits for the slot, runs the command under it, renewing every third of the TTL, and exits with the command's code; a lost lease stops it (`refused: lease lost: <why>; the command was stopped`).

## Concepts

### One box or several

Every box runs one `bmesh serve`. One box is the **hub**: it holds the mesh's state in one SQLite database (`hub.db` in its state dir, in WAL mode) and serves it over HTTP, with one server-sent-events stream that every box follows. There is nothing else to run: no broker, no separate hub process.

- **A single box** runs the hub on loopback (`127.0.0.1:3774`). `bmesh init`, then `bmesh serve` (or the service), is the whole setup.
- **Several boxes**: the hub box listens where the others reach it, on its tailnet address (`[hub] listen = "100.x.y.z:3774"`, or `bmesh serve --hub` with `--listen`); plain HTTP is allowed only on loopback and the Tailscale ranges (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`), and any other address needs `[hub] tls_cert` and `tls_key`. On the hub box, `bmesh box invite <name>` prints a one-time code; on the new box, `bmesh init --hub http://<hub>:3774 --invite <code>` joins it, and `bmesh serve` there runs that box as a member.

A member that loses the hub (a laptop asleep, a network drop) carries on with what it has and catches up from its last event when the stream reconnects.

### Keys, tokens and approvals

- **The box key.** Every box has an Ed25519 key, `host.key` beside its config (`0600`). Every request a box's CLI or daemon makes is signed with it over the method, path, body hash, a timestamp and a nonce; the hub checks the signature against the key it registered at the box's join, refuses a timestamp more than two minutes off its clock, and refuses a nonce it has seen. On a single box the CLI may instead carry the loopback secret `serve` writes.
- **Node tokens.** A session never holds the box key's authority. When the daemon starts a lead, engineer, fixer or executor, it mints a token for that one node (`bmt2.<payload>.<signature>`, signed by the box key, good for at most 24 hours) and passes it to the session as `BMESH_TOKEN`, with `BMESH_NODE`. The hub scopes it: a node writes only its own state, events and landing request, creates executors only under its own path on its own box, sends inbox messages only as itself, reads only its own tree's inbox and events, and never touches the registry, boxes, approvals or another box's nodes. A token near its end is minted again from the box key.
- **The approval key.** An `admin` or `secure` box also has an approval key, the human's: in the macOS Keychain on a Mac (each read behind a `bmesh:` dialog naming what it signs, then Keychain's own prompt), else in a file sealed with a passphrase (`[box] key_store`, see [config.toml](#configtoml)). Its public half is `approval.pub` beside the config and registered on the hub. The daemon never reads it; only a command at a terminal does.
- **Admin is secure.** An `admin` box is held as a `secure` one is: its plugin-bearing checkouts move only on a signed `level` approval (gate 2), its session line says `secure: yes`, and on a mesh of more than one box it starts no fixer.

#### The three approval gates

The hub asks for the human's say-so, a request signed with the approval key, at three places only:

1. **Inviting or revoking a box** ([`bmesh box invite`](#bmesh-box-invite), [`bmesh box revoke`](#bmesh-box-revoke)), on the admin box.
2. **Moving a plugin-bearing checkout on a secure box.** A secure box moves a checkout its sessions load plugins from (a Claude Code marketplace, a Codex install, an Antigravity config pointing into it), or one whose row declares `plugins`, only once the human approved that exact commit: its leveler files a `level` approval (`<repo> waits for your approval`), the session line and `bmesh status` say so, and [`bmesh box approve`](#bmesh-box-approve) on that box signs it. The box checks the signature itself before it moves. A move made only of commits this box pushed itself needs none. When it can't tell whether sessions load from a checkout, it holds.
3. **Editing the registry from a box that isn't the admin**, and the admin's own edits of what a box runs (a row's `verify`, `setup`, `routines` or `plugins`): another box's edit is filed as a `repo_edit` approval the admin box approves, its dialog naming the row's `verify`, `setup`, `routines`, `plugins` and `auto_clone`; the admin's is signed with its approval key behind the same dialog.

Everything else (dispatch, landing, routines, levelling a worker box) runs without a prompt.

### Nodes and their states

Every session the mesh starts is a **node**, named by a dotted path: a lead `<repo>-NNN`, its executors `<repo>-NNN.<name>`, a round `<repo>-round-<N>` and its threads `.eng` and `.ux`, a fixer `<repo>-fix-<N>`. Roles: `lead`, `executor`, `round`, `engineer`, `fixer`, `routine`.

A node is in one of nine states, and moves only as the hub's state machine allows:

| State | Means | May move to |
|---|---|---|
| `idle` | registered, its session not yet reporting | working, asking, blocked, stopped, done |
| `working` | its session is at work | idle, asking, silent, landing, held, blocked, stopped, done |
| `asking` | waiting on an answer (`node event ask`) | working, silent, blocked, stopped, done |
| `silent` | working, but no turn has run for `[liveness] grace` | working, asking, blocked, stopped, done |
| `landing` | its box's daemon is landing it | working, held, blocked, stopped, done |
| `held` | a lead hold stopped its landing | working, landing, stopped, done |
| `blocked` | can't go on as briefed (`node event blocked`) | working, asking, landing, stopped, done |
| `stopped` | interrupted by `node stop`, or reported `stopped` | working, done |
| `done` | finished; final | none |

A node is **live** unless it is `done`, `blocked` or `stopped`. A new build of a spec, or a node started at a path, replaces a node that isn't live.

**Waking.** The daemon of a node's box polls its session every `[liveness] poll_every`: a session with no turn running and unread mail gets one line, `` You have N unread message(s) in your bmesh inbox; read them with `bmesh node inbox` and act on them. ``, once per new message; a `working` one with no turn for `grace` is marked `silent`. A message the daemon sends a lead (a landing's outcome) goes to its session at once unless a local `bmesh node wait` holds the node's waiter lock, in which case the inbox event wakes the waiter directly and the daemon falls back to waking the session (including on `done`) if the waiter dies before marking the message read.

### Holds, approvals, queued and gates

Four words, four things:

- **A hold** is a lead hold, the operator's word for one lead: [`bmesh hold`](#bmesh-hold) at gate `land` (its landing is refused) or `now` (it stops at its next inbox read), lifted by [`bmesh release`](#bmesh-release); `build --hold` starts leads held.
- **An approval** is a secure box's or the admin's wait for the human (see [The three approval gates](#the-three-approval-gates)), settled by `bmesh box approve` or `deny`.
- **Queued** is a job waiting for a box: a routine job (`routine queue`), a box command (`build` on another box), or a lead's landing request (`land`).
- **A gate** is the build family gate (below): another family of the repo still running, or waiting on its fixer.

### Build families and the fixer

Every lead belongs to a **build family**, the batch it was built in (`<repo>-build-<N>`, or `build --family`). While one family of a repo has a live lead, or feedback pending for its fixer, `build` and `repo release` hold another family: `held: family <F> still runs <path> (<state>)`.

**Feedback** is friction a node hit outside its own work (`node feedback add`), queued against its family.

#### The fixer

The fixer rules on a family's feedback. When a family's leads are all `done`, `blocked` or `stopped`, the family has feedback pending and no live fixer, the daemon of the repo's `host` starts one (`bmesh fix --family <F>`), never on a secure box. The fixer follows the `fix` skill: one ruling per issue, citing the rulings below by slug; an XS or S fix it makes and lands itself; an M fix it lands as an `accepted` spec and builds with `build --family <its own path>` (its daemon tells it `<lead> landed: <done line>` when that lead lands); what the rulings send to the operator it lands as a `proposed` spec; then it drains the family and its own (its fix leads' feedback) and reports. [`bmesh spec rulings`](#bmesh-spec-rulings) prints the rulings:

1. `root`: fix the first wrong decision, not the place it showed. Then fix every other place with the same fault. A guard is a fix only when the state it handles is legitimate.
2. `failing-first`: name what fails before the fix and passes after: a test through the real command or package, or a run with its output. A rate or timing the fix rests on carries its run count. An issue that can't be made to fail is dropped, saying what was tried.
3. `smallest`: make the smallest change that removes the cause, deleting before adding. A sentence added to a skill or brief that every session loads names the sentence it replaces, or why none can go.
4. `structure`: a lesson met twice becomes a check. When a skill sentence already warns about the issue, the fix is a refusal, warning or test in the binary, and the sentence goes.
5. `premise`: no third fix on one premise. When two fixes of the same thing haven't held, write down the belief both assumed, test it, and propose it to the operator with the evidence.
6. `no-new-surface`: a fix adds no command, flag, config or registry key, frontmatter field, table, route or event. Anything new the operator would have to learn is product direction, and is proposed.
7. `reversible`: build what can be undone inside the repo without asking, then report it. Proposed, never built: taste, product direction, anything sized L, and anything outside the repo's `main` (a step on another box, deleted records, the registry or a box's config).
8. `drop`: dropping is an outcome. That covers what a spec on `main` already covers (any status), what a `--fixed` commit settled, and the reporting lead's own spec's work.

Code-design principles (types, boundaries, domain modelling, reader load) are left to the repo's `AGENTS.md` and its review.

### The ledger

A repo's specs live in `docs/proposals/NNN-slug.md` (`[spec] glob`): a flat `key: value` frontmatter between `---` fences (lines starting with `#` are ignored) over a markdown body; `README.md` is not a spec. Statuses: `proposed`, `accepted`, `adjusting`, `later`, `rejected` (with a one-line `reason`), `done`. What is in flight lives on the mesh, never in git: a spec being built still reads as it did on `main` until its lead lands it `done`; its lead's node is what says it is building. [`bmesh spec`](#bmesh-spec) reads and writes the ledger.

### Landing

A lead lands its own spec: the spec reads `done` in the tree that lands, every routine its row lists has a passing result recorded for that tree, and the landed commit carries the proof (see [`bmesh land`](#bmesh-land)). The review is sized by the change as built: none for `XS` or `S`, else the repo's `review` kind (Gemini 4 Neon in a fresh session, at medium effort for `M` and high for `L` or larger, an effort bmesh sets on the job). The size is the largest of the spec's on `main`, on the branch, and `land --size`, so a branch never shrinks its review away.

#### The verified line

The landed commit's message ends with two trailers:

```
Spec: 012
Verified: review ok t:0123abcd m:gemini-4-neon; verify ok t:0123abcd
```

Each entry is `<kind> ok|fail t:<tree8>[ m:<model>][ c:<tree8>]`: the kind, its verdict, the first eight characters of the landed tree, the model of a model kind, and `c:` the tree a model kind's result was carried from when the diff is the same. [`bmesh node event done`](#bmesh-node-event) checks it; [`bmesh spec verified`](#bmesh-spec-verified) prints it for a commit.

### Routines

A **routine kind** is a check a repo records results for, one file each in `.bmesh/routines/<kind>.toml`:

| Key | What it is |
|---|---|
| `mode` | `inline` (run in the caller's worktree, by `routine run` or a landing) or `fresh` (the default: queued, run by a box in a fresh detached worktree at the commit) |
| `command` | the shell command; or `model` / `models`, the model(s) a model kind runs (`gemini-*` through headless `agy --input-format stream-json --output-format stream-json`, other models through `claude -p`), with `prompt` and `allow` (the tools it may use) |
| `deterministic` | a recorded result for the tree answers a repeat run |
| `os` | the OS a box needs to run it (`darwin`, `linux`, `windows`) |
| `timeout` | its cap (default 20m) |
| `slots` | the leases (`.bmesh/config.toml [slots]`) a run takes |
| `pool` | how many runs of the kind a box runs at once (default 1) |

A result is recorded under `<kind>:<tree hash>:<args hash>`, so it belongs to a commit's tree, never its branch or message. A kind's command runs with `BMESH_JOB`, `BMESH_KIND`, `BMESH_COMMIT`, `BMESH_TREE`, `BMESH_FROM` (the box running it) and `BMESH_REPLY` (who queued it) set, and none of the daemon's other `BMESH_*` variables. A job's text and effort, which a model kind hands its model, are a box's or the operator's to set: a node's job carrying either fails. A model kind's reply ends `VERDICT: ok` or `VERDICT: fail`. A box runs `fresh` jobs when `[routines] enabled` (on by default, off on a secure box): it fetches the repo only when a job arrives, runs the kind as committed on `origin/main` (never the job's commit's copy), and hands a job it can't run (no checkout, another OS) back to the queue. Results are kept `[routines] keep_results`.

#### Setup

A repo's `.bmesh/config.toml` `[setup]` names the command that installs what it gitignores (its dependencies) in a fresh worktree, the pathspecs whose change makes it stale (`inputs`) and its cap (`timeout`, default 10m). [`bmesh node setup`](#bmesh-node-setup), a routine run and a landing run it when it isn't current. Scaffold writes it from the row's `setup` fields.

### The registry

The hub holds the one list of repos every box reads; [`bmesh repo`](#bmesh-repo) edits it, and every box sees an edit within seconds over the stream. A row's fields are the flags of [`bmesh repo add`](#bmesh-repo-add). Modes: `ship` (built, landed and released by the mesh), `companion` (a repo of records kept level, never built), `publish` (kept level, pushed when ahead), `fork` (a fork whose work goes upstream), `dormant` (left alone).

#### The leveler

Every box's daemon keeps its registry checkouts level with origin: at once when the hub says a repo landed (`repo.landed`, from a landing, a scaffold or `repo sync`), when its stream reconnects (a laptop waking), and every 15 minutes. It fast-forwards a clean checkout on `main` (a `pin` holds it at that tag), never one that is dirty, on another branch or diverged, and pushes a `publish` repo that is ahead. It clones an absent checkout with a `remote` when the row has `auto_clone`, or the box has `[box] auto_clone = true` and the repo is `ship`. A secure box holds a plugin-bearing checkout for an approval (gate 2). Each heartbeat carries every repo's state as the disk holds it (cloned, HEAD, branch, dirty), so `bmesh status` never names an uncloned repo as present.

#### Auto-scaffold

The daemon of a `ship` repo's `host` scaffolds the repo whenever its row or bmesh's version changes: in a detached worktree off `origin/main`, it writes what [`bmesh repo scaffold`](#bmesh-repo-scaffold) would, runs the repo's setup and then `verify` when the routines or setup changed, and pushes `bmesh: scaffold <repo>` to `main` under the `land.<repo>` lease. A hand-customized rules block is kept, and `bmesh status` says so; a failure is a `drift:` line.

#### Pruning

The daemon removes a session's worktree and branch once its node is `done` for `[prune] after` (default 7d), when they are clean and merged, and forgets the node. Anything else is kept. [`bmesh repo prune`](#bmesh-repo-prune) and [`bmesh node forget`](#bmesh-node-forget) do it now.

### Plugins

bmesh's own skills and session hook are a plugin this binary carries. On every start, and after `bmesh update`, the daemon writes it to `plugin` in the state dir (swapped in whole: a symlink renamed into place on Unix, a directory swap on Windows) and wires it into every harness it finds: Claude Code (`claude plugin marketplace update` and `plugin update`), Antigravity (`agy`) and Codex (`codex`). A box's skills are therefore always its binary's.

**Declared plugins.** A row's `plugins` (`*` for every plugin in the repo, or names) makes every box with the repo's checkout install and enable those plugins in every harness, and refresh them whenever the checkout's HEAD moves, whether or not a plugin's version string changed (each harness's last sync is recorded per `<repo>@<commit>` in `plugin-sync.json`). On a secure box this runs only after the approval of the checkout's move (gate 2).

### Self-update

Every box checks for a newer bmesh every `[update] check_every` (default 6h), whether or not it runs routines. With `[update] repo` set, the daemon builds the target from that row's `main` (`[update] track`: the newest release tag, or the code head with `latest`), checks it with `<new> serve --check`, drains its work, swaps the binary and restarts onto it; a failed install is tried again later, the wait doubling. Without it, the daemon writes a notice the session hook prints, `bmesh: vX.Y.Z is out (you run <label>[: <specs>]); run bmesh update` or `bmesh: N commits behind main (landed since: <specs>); run bmesh update`, and `[update] upstream = true` installs from the module's upstream too. `bmesh update` does it by hand, and a running `serve` restarts onto a binary it swapped in.

### Runners

The runner starts and drives a node's session:

- **`t3`**: a thread in this box's T3 (`[runner] t3_server`, signed in with [`bmesh t3 login`](#bmesh-t3)), at `t3_runtime_mode` `full-access` (required for unattended Antigravity threads) or `auto` (Claude only). Models prefixed `gemini-` launch on T3's `antigravity` provider with `thought_level`; other models launch on `claudeAgent` with `effort`. A done node's thread is settled off T3's active list once.
- **`claude`**: a headless `claude` session per turn (`[runner] claude`, or `BMESH_CLAUDE_COMMAND`), resumed by its session id, `BMESH_NODE`, `BMESH_TOKEN` and `BMESH_CONFIG` in its environment. Set `[models]` to Claude models on a `claude`-runner box (defaults are Gemini).

`[runner] max_leads` caps the live leads on a box (0 for none).

### Session context

A session's context grows with every call. `bmesh` reads the session's transcript for Claude Code (`CLAUDE_CODE_SESSION_ID` under `CLAUDE_CONFIG_DIR`, else `~/.claude`), Codex (`CODEX_THREAD_ID` under `CODEX_HOME`, else `~/.codex/sessions/*/*/*/rollout-*-<id>.jsonl`) and Antigravity (`ANTIGRAVITY_CONVERSATION_ID` under `ANTIGRAVITY_APP_DATA_DIR`, else `GEMINI_HOME` or `~/.gemini/antigravity-cli`, `~/.gemini/antigravity`, and `~/.t3/userdata/providers/antigravity/*/antigravity-acp`). Thresholds in `[context]` default to a 1M-token window (`nudge_from` 250k, `compact_from` 350k, `compact_soon` 450k, one nudge per threshold with `nudge_every` 0) and scale proportionally when a harness reports another `model_context_window` (Codex). Past `nudge_from`, the bmesh commands a session runs end with one stderr line, `bmesh: this session's context is <N>k. <advice>` (or `<N>k/<W>k`), and `bmesh serve` checks idle working top-level sessions between turns every 15 minutes using the same state record so neither repeats the other. At `nudge_from`, the advice is to compact only if earlier context is detached from the work ahead; at `compact_from`, to compact at the next milestone (leads may also hand the next run of settled work to an executor); at `compact_soon`, to compact at the next safe point—via `bmesh node context compact --state-file <path>`, which handles each harness's `/compact` protocol. A top-level node's `bmesh node event started` records its session id and harness on its local node record and marks a lead's session. A drop in tokens below the last heard level prints one compaction line on CLI commands and resets the nudges. An executor's session (a node under another) and invoked subagents are their lead's or main thread's to act on.

### Usage

Each minute `serve` adds this box's sessions' token use to the hub, per node, model and turn: input, output and cache-read tokens (and cost when recorded). It reads transcripts from `CLAUDE_CONFIG_DIR` (else `~/.claude`) under `projects/`, Antigravity under `~/.t3/userdata/providers/antigravity/*/antigravity-acp/brain/...`, `~/.gemini/antigravity-cli/brain/...` and `~/.gemini/antigravity/brain/...`, and `CODEX_HOME` (else `~/.codex`) under `sessions/YYYY/MM/DD/rollout-*.jsonl`. [`bmesh node usage`](#bmesh-node-usage) reads it; `GET /metrics` carries the totals.

### The daemon

`bmesh serve`'s daemon follows the hub's stream into one live view of the registry, the boxes, the nodes and its approvals, and runs six controllers on it:

1. **Presence**: a heartbeat every 30 seconds with its version, OS, T3 sign-in expiry, every repo's disk state, CPU, memory and disk, and its notes.
2. **The leveler** (above).
3. **Plugins and self-update** (above), on every box.
4. **Auto-scaffold** (above), on each `ship` repo's host.
5. **Sessions**: polls and wakes this box's sessions, lands queued landings, runs the box commands sent to it, starts fixers, and prunes.
6. **Routines**: runs queued `fresh` jobs, when `[routines] enabled`.

#### Box commands

A command meant for another box, `build`, `ideate` or `fix` on a repo hosted there, and `node stop` or `node forget` of a node there, goes through the hub as a job on that box's queue (`box.<name>`); its daemon runs it as bmesh's own command, in-process, and the answer comes back as the job's output. A box that is asleep runs it when it wakes. No SSH is involved. A dangerous local action (landing, waking, stopping, pruning) trusts only what this box recorded when it started the session (`local-nodes/` in the state dir), never a path or thread id the hub sends.

### The console

The hub box serves a read-only page on `[serve] console_listen` (loopback only; default `http://127.0.0.1:3774`), refreshed live over the stream, with two tabs:

**Live** (default):

1. **Needs you**: asking, blocked, silent and held nodes, refused landings, pending approvals (click the row or button to copy the command), and boxes whose T3 sign-in ends within seven days.
2. **Live leads and trees**: active leads by repo with their executors and landing step; a lead opens a drawer with its T3 thread link (from `[console] thread_url`, or `[console.hosts] <box>` for another box's), its spec and its inbox.
3. **Routines**: jobs queued and running, and recent results.
4. **Specs**: every repo's specs, `proposed`, `building` (a live lead) and `done`, filterable.

**History** (`#history`, lazily loaded from `GET /api/history?range=1h|6h|24h|7d` only when opened): summary KPIs, 0–100% box health line charts (CPU, memory and disk per box, breaking cleanly across sleep or offline gaps), landings and routine-job bar charts, and token usage (stacked by model, or estimated spend when cost is recorded) over time and by model.

Every request's `Host` header must be a loopback name or one of `[hub] allowed_hosts` (`403` otherwise).

### Metrics

The hub retains `box_metrics` for seven days. When a box cannot reach the hub, its daemon buffers missed 30-second samples in `<state dir>/metrics-spool.jsonl` (capped at seven days) and backfills them in chunks over its heartbeat once connectivity returns. The hub serves `GET /metrics` (OpenMetrics text, no auth, behind the same `Host` check): `bmesh_box_cpu_percent`, `bmesh_box_memory_used_bytes`, `bmesh_box_memory_total_bytes`, `bmesh_box_disk_used_bytes`, `bmesh_box_disk_total_bytes`, `bmesh_box_online` and `bmesh_t3_token_seconds_remaining` by `box`; `bmesh_nodes_active` by `role`; `bmesh_landings_total`; `bmesh_routine_jobs_total` by `kind` and `status`; `bmesh_tokens_total` by `model` and `type`; `bmesh_cost_usd_total` by `model`. The CPU, memory and disk numbers come from the OS itself on Linux (`/proc`), macOS and Windows, no extra exporter. `contrib/grafana/` has an optional dashboard and a compose file running VictoriaMetrics and Grafana against it; bmesh never needs them.

## Config

### config.toml

`config.toml` lives in the config dir: `~/.config/bmesh` when that exists, else the OS's user config dir plus `bmesh` (`~/.config/bmesh` on Linux, `~/Library/Application Support/bmesh` on macOS, `%AppData%\bmesh` on Windows); `$BMESH_CONFIG` or `--config` names another. A key this bmesh doesn't read is ignored with `bmesh: [<section>] <key> is ignored by this bmesh; delete it from <path>`; a value it can't run with is refused (`config check failed: <why>`). Durations take Go's form (`90s`, `20m`, `6h`) or whole days (`30d`).

| Key | Default | What it is |
|---|---|---|
| `[box] name` | the short host name, lowercased | this box's name on the mesh |
| `[box] role` | `admin` | `admin`, `worker` or `secure` |
| `[box] auto_clone` | `false` | clone every absent `ship` repo with a remote |
| `[box] key_store` | `keychain` on macOS, else `file` | where the approval key lives |
| `[hub] listen` | `127.0.0.1:3774` | where `serve` runs the hub on this box |
| `[hub] url` | none | the hub a member dials (`init --hub` sets it) |
| `[hub] tls_cert`, `tls_key` | none | serve the hub over TLS (both or neither) |
| `[hub] allowed_hosts` | `[]` | `Host` headers the hub and console accept besides loopback names |
| `[serve] console_listen` | `127.0.0.1:3774` | the console's address, loopback only |
| `[runner] kind` | `t3` | `t3` or `claude` |
| `[runner] t3_server` | `http://127.0.0.1:3773` | this box's T3 |
| `[runner] t3_runtime_mode` | `full-access` | `full-access` (Antigravity and Claude) or `auto` (Claude only) |
| `[runner] worktrees` | `~/.bmesh/worktrees` | where sessions' worktrees go (`<root>/<repo>/<branch>`) |
| `[runner] checkouts` | `~/.bmesh/checkouts` | routine jobs' and the updater's checkouts |
| `[runner] claude` | `claude` | the `claude` command, split on spaces |
| `[runner] agy` | `agy` | the `agy` command, split on spaces |
| `[runner] max_leads` | `0` | live leads at once on this box; 0 for no cap |
| `[liveness] grace` | `20m` | a working node with no turn this long is `silent` |
| `[liveness] poll_every` | `15s` | the session poll |
| `[spec] glob` | `docs/proposals/{id}-*.md` | where a repo's specs are |
| `[models] lead`, `lead_effort` | `gemini-4-neon`, `high` | a lead's model when the spec names no judge, and its effort |
| `[models] proposer`, `proposer_effort` | `gemini-4-neon`, `xhigh` | a round's model and effort |
| `[console] thread_url` | none | a T3 thread link template, `{thread}` replaced by the thread id |
| `[console.hosts] <box>` | none | the template for another box's leads |
| `[routines] enabled` | on, off on a secure box | run queued routine jobs here |
| `[routines] keep_results` | `30d` | how long results are kept |
| `[prune] after` | `7d` | how long a done node's worktree is kept |
| `[update] repo` | none | the registry row this box builds itself from |
| `[update] check_every` | `6h` | how often it looks for a newer bmesh |
| `[update] upstream` | `false` | with no `repo`, install from the module's upstream too |
| `[update] track` | `release` | `release` (the newest tag) or `latest` (the code head) |
| `[context] nudge_from`, `nudge_every`, `compact_from`, `compact_soon` | `250000`, `0`, `350000`, `450000` | the context line's thresholds on a 1M window, scaled when a harness reports another (0 turns one off) |
| `[addons] enable` | `[]` | the add-ons `serve` runs |

### repos.toml

The registry's file form, for [`bmesh repo import`](#bmesh-repo-import) and [`export`](#bmesh-repo-export): one `[repos.<name>]` table per row, keys `path` (required), `mode`, `remote`, `host`, `ux_host`, `verify`, `surfaces`, `pin`, `routines`, `code`, `setup`, `setup_inputs`, `setup_timeout`. An unknown key is refused. `plugins` and `auto_clone` live on the hub only (`repo edit`).

```toml
[repos.shop]
path = "~/repos/shop"
mode = "ship"
remote = "git@github.com:you/shop.git"
host = "k16"
verify = ["go test ./...", "go vet ./..."]
routines = ["verify", "review"]
```

### A repo's .bmesh/config.toml

`[setup]` (`command`, `inputs`, `timeout`), `[slots]` (lease slots by name and count) and `[routines] dir` (default `.bmesh/routines`). Scaffold writes `[setup]` from the row.

### Files

The **config dir** holds `config.toml`, `.setup-complete` (`init` ran), `host.key`, `approval.pub`, `hub.pub`, `t3-token.json`, `notes.md` (this box's notes) and, with the file key store, the sealed approval key.

The **state dir** (`$XDG_STATE_HOME/bmesh`, else `~/Library/Application Support/bmesh/state` on macOS and `~/.local/state/bmesh` elsewhere, made `0700`) holds `hub.db` (the hub's, `0600`, with its WAL), `serve.lock`, `local-token` (a single box's loopback secret), `tokens/` (each session's node token), `local-nodes/` (the sessions this box started), `local-pushes.json` and its lock, `plugin/` (the plugin this binary carries), `plugin-sync.json`, `this-box.txt` (the session line), `update.txt` (the update notice), `level-approvals.json`, `boxd-scaffold.json`, `stream-seq.json`, `v2-migrated`, `serve.log` (Windows) and `addons/`.

### Add-ons

Add-ons are optional parts compiled into `bmesh`; `serve` runs one only when `[addons] enable` lists it. An unknown name, or one listed twice, is a config error. One add-on exists, `t3-done`: when a T3 thread a person started on this box is done, failed or asking, it records a `t3.thread` hub event through the box's own hub connection, reading T3's database read-only. Helm follows the hub's stream and turns each such event into a phone and desktop notification. The event's text is the notification's title, `<emoji> <status> • <thread title>` (`✅ Done • fix the build`), and its payload a JSON object:

| Field | Value |
|---|---|
| `state` | `done`, `failed` or `asking` |
| `title` | the event's text |
| `body` | the start of the thread's last reply, markdown taken out, then `· <project> on <box>` |
| `host` | the box |
| `thread` | the T3 thread id |
| `click` | the thread's link from `[console] thread_url`; absent without one |

Its idempotency key is `t3-done/<host>/<thread>/<state>/<time in Unix ns>`, so an append retried after a failure is a duplicate the hub keeps once. A thread's mark moves past an event only once the hub took it.

```toml
[addons]
enable = ["t3-done"]
[addons.t3-done]
every = "5s"     # how often it looks at T3's database
min_busy = "5m"  # a done is recorded only after this long busy; "0s" records every done
```

## Upgrading from v1

The first `bmesh serve` of this version on a box that ran v1 imports it once, then writes `v2-migrated` in the state dir so a restart runs nothing:

- Its `repos.toml` rows and `roster.json` boxes go into the hub's `hub.db` (on the hub box; a member's are the hub's to import).
- Its `config.toml` is rewritten in this version's layout, the old one kept as `config.toml.v1.bak`; a v1 hub address becomes `[hub] url` (port 3774), and a v1 wildcard listen becomes loopback, loudly.
- The v1 JetStream store is removed once the import is in.
- `host.key`, `t3-token.json` and the Keychain's keys stay where they are.

Upgrade the hub box first: land or stop its leads, install this version, run `bmesh serve --hub` (or the service) and retire the old `bmesh-hub` unit; then each member. Specs and landing proofs live in git and are untouched.

## Exit codes

| Code | Means |
|---|---|
| 0 | done |
| 1 | an error, or a check that failed (a routine's fail, `repo scaffold --check` with a diff, `node setup --check` stale) |
| 2 | a usage error |
| 3 | refused: a check said no, and the line says what would let it |
| 5 | timed out waiting (a job, a lease, a sign-in) |
| 78 | `serve` refused this box's config, or another `serve` holds `serve.lock`; its service doesn't restart on it |

`lease run` exits with its command's code.

## Build and test

`go build ./cmd/bmesh` builds the binary (`GOOS=windows go build ./cmd/bmesh` for Windows). Incremental verify is `sh scripts/verify.sh`; full uncached verify (`verify-full`) is `TMPDIR=$HOME/.cache/bmesh-scratch/tmp go test -count=1 ./...`, `go vet ./...`, `GOOS=windows go vet ./...` and `test -z "$(gofmt -l .)"`; tests never use `/tmp`. `scripts/skilltest` measures what the skills make an agent do (its README says how).
