# bmesh internals

How bmesh works inside: the hub's SQLite tables and HTTP/SSE routes, how boxes and sessions authenticate, the box daemon's controllers, the console, the v1 import and the metrics. The [manual](manual.md) covers everything you run, configure and see; each section here links the manual section it belongs to.

## Packages

| Package | What it is |
|---|---|
| `cmd/bmesh` | the CLI: every command, the lander, `serve` and its supervisor |
| `internal/store` | the hub's SQLite store: schema, migrations, the node state machine, every table's reads and writes |
| `internal/hub` | the hub's HTTP API, SSE stream, retention sweep and `GET /metrics` |
| `internal/hubclient` | the Go client every box and command uses |
| `internal/auth` | box request signing, node tokens, invites, approval signatures, the access policy, the bind and `Host` checks |
| `internal/boxd` | the box daemon: the live cache and its six controllers |
| `internal/level` | levelling one checkout with origin, and whether sessions load plugins from it |
| `internal/plugin` | the embedded plugin's write and swap, and the Claude Code, Antigravity and Codex harnesses |
| `internal/selfupdate` | update targets, builds, the swap, the notice, file locks |
| `internal/scaffold` | what a ship repo gets: the `AGENTS.md` blocks, rule sets, proposals dir, routine kinds |
| `internal/runner` | the `t3` and `claude` session runners |
| `internal/instance` | running one routine job: a command or a model |
| `internal/kind` | routine kind files and a repo's `.bmesh/config.toml` |
| `internal/spec` | the ledger, trailers and the verified line |
| `internal/brief` | the brief templates and the fixer's rulings |
| `internal/webv2` | the Live Ops Console |
| `internal/migrate` | the one-shot v1 import |
| `internal/sysmetrics` | the heartbeat's CPU, memory and disk numbers |
| `internal/hosts` | box keys, the approval key store, the session line, notes |
| `internal/usage` | the per-turn token usage pass (Claude Code, Antigravity, Codex) |
| `internal/session` | measuring a session's context and formatting compactions (Claude Code, Codex and Antigravity) |
| `internal/prune` | judging and removing worktrees |
| `internal/gitwork`, `checkout`, `gitfetch`, `setup`, `shell`, `config` | git plumbing, patch ids, fetches, worktree setup, shell commands, `config.toml` |
| `addons/t3done` | the optional `t3-done` add-on |

A rebase onto `main` that conflicts is refused with its next step; bmesh has no conflict resolver.

## The hub

[Manual: One box or several](manual.md#one-box-or-several)

`bmesh serve` on the hub box (and `init` on a single box, registering its repo) opens `<state dir>/hub.db`, making the dir `0700` and the file `0600`, with `journal_mode=WAL`, `busy_timeout=5000`, one writer connection and a pool of readers, runs the migrations, and serves the API. One `serve` per state dir: `serve.lock` is held with `flock` on Unix and `LockFileEx` on Windows.

### Tables

[Manual: Nodes and their states](manual.md#nodes-and-their-states)

Thirteen tables, all hub state; times are unix seconds of the hub's clock.

| Table | Key | What a row is |
|---|---|---|
| `boxes` | `name` | a box: `pubkey`, `approval_pubkey`, `role`, `os`, `version`, `online`, `last_seen`, `t3_expires_at`, `notes`, `repos_json` (each repo's disk state from its heartbeat) |
| `repos` | `name` | a registry row: `path`, `mode`, `remote`, `host`, `ux_host`, `pin`, `auto_clone`, `verify_json`, `surfaces_json`, `routines_json`, `code_json`, `plugins_json`, `setup_cmd`, `setup_inputs_json`, `setup_timeout`, `next_spec_id` (the claim counter), `updated_at` |
| `nodes` | `path` | a node: `role`, `parent`, `family`, `repo`, `spec_id`, `host`, `branch`, `runner_kind`, `runner_thread`, `model`, `state`, `state_text`, `state_at`, `hold_gate` (`land`/`now`), `hold_text`, `ready_phase` (`queued`/`refused`/`landed`/`cancelled`), `ready_text`, `settled_at` |
| `events` | `seq` | the log: `at`, `from_actor`, `to_actor`, `kind`, `text`, `payload_json`, a unique `idempotency_key` |
| `inbox` | `id` | a message: `to_path`, `from_actor`, `kind` (`message`, `report`, `reply`, `release`), `body`, `meta_json`, `read_at` (null while unread), a unique `idempotency_key` |
| `jobs` | `id` | a job: `queue` (`routine.<kind>`, `box.<name>` or `build.<name>`), `repo`, `commit_sha`, `tree_hash`, `payload_json`, `requester`, `status` (`queued`, `running`, `ok`, `fail`, `cancelled`), `claimed_by`, `heartbeat_at`, `output`, `result_key`, `declined_json` (workers that handed it back) |
| `results` | `key` | a routine result, keyed `<kind>:<tree hash>:<args hash>`: `repo`, `patch_id`, `model`, `ok`, `output`, `recorded_by`, `recorded_at` |
| `leases` | `slot` | a mutex lease: `holder`, `expires_at` |
| `approvals` | `id` | a wait for the human: `box`, `kind` (`level`, `repo_edit`), `target`, `summary`, `payload_json`, `status` (`pending`, `approved`, `denied`, `expired`), `sig` (the approval key's signature of a level) |
| `feedback` | `seq` | an issue: `family`, `repo`, `from_node`, `spec_id`, `commit_sha`, `location`, `fixed_sha`, `text`, `drained_at` |
| `steps` | `repo, spec_id, step_num` | an operator step ticked: `note`, `done_at`, `done_by` |
| `usage` | `id` | one model's tokens from one session within a 5-minute window (stamped at the newest call in that window): `box`, `repo`, `node_path`, `role`, `model`, input, output and cache-read tokens, `cost_usd` |
| `box_metrics` | `box, at` | one heartbeat's CPU, memory and disk |

**Migrations.** `schema_migrations` records each version applied. Each migration runs in its own transaction and is skipped when recorded, so a start that stopped part-way runs the rest; a database newer than the binary is refused. Version 1 is the schema above; 2 adds `boxes.approval_pubkey` and an index of events by kind; 3 `jobs.declined_json`; 4 `approvals.sig`.

**The state machine** is one table in `internal/store` (manual: [Nodes and their states](manual.md#nodes-and-their-states)): every state may stay where it is (a progress line) but `done`, which is final. A transition writes the node row and its event in one transaction, keyed by the request's idempotency key, so a retried emit appends once.

**Retention.** Once an hour the hub deletes `box_metrics` rows older than 7 days and `events`, `inbox`, `jobs` and `usage` rows older than 90, never a queued or running job or an unread message; results older than `[routines] keep_results`. A box unseen for 90 seconds is marked offline. Heartbeat requests also accept a capped `Backfill` batch (at most 250 samples per request, clamped to the 7-day retention window and +60 s clock skew) so a box that buffered samples in `<state dir>/metrics-spool.jsonl` while disconnected repairs `box_metrics` idempotently on reconnect.

### Routes

Every route but `POST /v1/boxes/join` and `GET /metrics` authenticates the caller (below). Bodies are JSON, at most 8 MB.

| Area | Routes |
|---|---|
| Boxes | `POST /v1/boxes/invite`, `POST /v1/boxes/join`, `GET /v1/boxes`, `DELETE /v1/boxes/{name}`, `POST /v1/boxes/{name}/heartbeat` |
| Registry | `GET /v1/repos`, `GET /v1/repos/{name}`, `PUT /v1/repos/{name}`, `DELETE /v1/repos/{name}`, `POST /v1/repos/{name}/claim-spec-id` |
| Nodes | `GET /v1/nodes`, `POST /v1/nodes`, `GET /v1/nodes/{path}`, `PATCH /v1/nodes/{path}`, `DELETE /v1/nodes/{path}`, `POST /v1/nodes/{path}/event`, `POST /v1/nodes/{path}/hold`, `DELETE /v1/nodes/{path}/hold`, `POST /v1/nodes/{path}/ready` |
| Inbox | `GET /v1/inbox/{path}`, `POST /v1/inbox/{path}`, `POST /v1/inbox/{id}/read` |
| Jobs | `POST /v1/jobs`, `GET /v1/jobs`, `GET /v1/jobs/{id}`, `POST /v1/jobs/claim`, `POST /v1/jobs/{id}/heartbeat`, `POST /v1/jobs/{id}/complete`, `POST /v1/jobs/{id}/unclaim`, `POST /v1/jobs/{id}/cancel` |
| Results | `GET /v1/results` (by key, or by kind, repo, patch id and model), `POST /v1/results` |
| Leases | `GET /v1/leases/{slot}`, `POST /v1/leases/{slot}/acquire`, `/renew`, `/release`, `DELETE /v1/leases/{slot}` (force-release) |
| Approvals | `GET /v1/approvals`, `POST /v1/approvals`, `POST /v1/approvals/{id}/resolve` |
| Feedback, steps, usage | `GET /v1/feedback`, `POST /v1/feedback`, `POST /v1/feedback/drain`, `GET /v1/steps`, `POST /v1/steps`, `GET /v1/usage`, `POST /v1/usage` |
| Events | `POST /v1/events` (a box's or the operator's event no node is behind, such as `repo.landed` or t3-done's `t3.thread`; dotted lowercase kinds; a repeated idempotency key appends nothing), `GET /v1/events?node=&kind=&limit=` (newest first read, oldest of them first, at most 200; a node reads its own tree's), `GET /v1/stream` (a node's stream leaves out `t3.thread`, whose thread titles and reply excerpts are for boxes) |
| Metrics | `GET /metrics` |

**Claims.** `POST /v1/jobs/claim` hands the oldest queued job of a queue the caller may run, never one the caller declined; `unclaim` hands a running job back as one this worker can't run (recorded in `declined_json`, so it is never offered to it again). A running job's heartbeat keeps it; one whose heartbeat stops may be claimed again by another worker. `claim-spec-id` advances `next_spec_id` past `max(counter, floor)` by the block asked for, in one write, so two writers never get one id.

**Leases** expire by the hub's clock (`expires_at`), immune to a caller's clock skew; `acquire` takes a free or expired slot, `renew` only the holder's.

### The stream

`GET /v1/stream?after_seq=N` (or `?tail=1`, subscribing at the current end of the log without replaying history) sends every event after `N` in order, then each new one as it is appended, as SSE frames (`id: <seq>`, `event: <kind>`, `data: <event JSON>`), with `: ping` comments between. A `Last-Event-ID` header later than `after_seq` wins. Replay and live share one read path: a write wakes every stream, and each stream reads what is new after its own last seq from the store, so a wake carries no data and none is lost or repeated. A caller past the end of the log (the hub's database was recreated) first gets a `stream.reset` frame (`id: 0`, payload `{"after_seq":N,"last_seq":N}`) and then the log from its start; the daemon then rereads everything. Each ping rechecks the caller, so a revoked box or an expired token loses its stream.

## Authentication

[Manual: Keys, tokens and approvals](manual.md#keys-tokens-and-approvals)

The hub authenticates each request as one principal, tried in order:

1. **A box**: headers `X-Bmesh-Box`, `X-Bmesh-Timestamp`, `X-Bmesh-Nonce` and `X-Bmesh-Signature`, an Ed25519 signature over a tagged encoding of the method, the path with its query, the body's SHA-256, the timestamp and the nonce. Refused: an unknown box, a timestamp more than two minutes from the hub's clock, a bad signature, a nonce already seen from that box (the replay cache remembers a nonce only once its signature checked, until its timestamp falls out of the window, and refuses new requests rather than forget a live nonce when full). A request signed with the box's **approval** key is the same box with the human's say-so.
2. **A node**: `Authorization: Bearer bmt2.<payload>.<signature>`. The payload is `{"box","node","role","iat","exp","jti"}`, base64url, signed by the box key over the tag `bmesh/node-token/v2` and the payload; a box can mint tokens only for itself. Refused: a bad signature, an expired token, one issued in the future, a lifetime past 24 hours, a node row whose host or role differs from the token's, a revoked box.
3. **The local operator**: `X-Bmesh-Local-Token`, the single box's loopback secret, accepted only from loopback and only while the hub holds no other box.

**Policy** (`internal/auth/policy.go`), one function per kind of write:

- **Nodes.** The operator writes any node; a box daemon only nodes on its own host. A node sets only its own `state` and `state_text` (through events) and its own landing request; a lead may also create an executor at `<its path>.<name>` on its own box and delete it. The columns that are a session's local ground truth (`host`, `branch`, `runner_thread`, ...) are the daemon's and the operator's only.
- **Events.** A node emits only about itself and only `started`, `progress`, `ask`, `blocked`, `stopped` and `done`; a box only about its own nodes; `from_actor` is always the caller's.
- **Inbox.** A message is sent only as the caller.
- **Registry.** The operator and the admin box write it; another box gets `needs approval`, and may file the edit as a `repo_edit` approval; a node never may. An edit that changes what a box runs (`verify`, `setup`, `routines`, `plugins`) on an admin box with an approval key needs that key.
- **Boxes.** Invite, revoke and edit: the operator and the admin box, with the approval key where it has one.
- **Approvals.** Resolved only by the box they belong to (or the operator acting on it); a `level` approval only with a signature the secure box will check.
- **Jobs.** A node queues routine jobs; only a fixer queues a box job, and only while it is live on its own box: a `build` for its own repo under its own path as the family, with no `force` and no operator `context`. The build itself takes only `accepted` specs under a fixer's family.

### Invites

`POST /v1/boxes/invite` (admin, approval key) makes an invite held only in the hub's memory: an 8-hex-character id, a 128-bit secret (base32), the box name, the role and an expiry. The code is `<id>-<secret>`. The joining box sends its name, box key and approval key with a MAC under `HKDF-SHA256(secret, salt=id)`; the secret itself never crosses the wire. The hub registers the box and returns its own key and the role. Three requests failing the MAC burn the invite. An admin or secure invite refuses a join that carries no approval key.

### Approvals

**Admin is secure.** `auth.IsSecure` holds for a `secure` and an `admin` box alike: the leveler holds either one's plugin-bearing checkouts for a signed `level` approval, the plugin sync waits for the HEAD it approved, and the session line reads `secure: yes`. A fixer never runs on a secure box, nor on an admin box of a multi-box mesh.

A `level` approval names the box, its id, the repo and the commit. `bmesh box approve` signs exactly `(box, id, repo, sha)` under the tag of level approvals with the box's approval key; the secure box's leveler verifies that signature against its own `approval.pub` before it moves, so neither the hub nor another box can forge the human's say-so. Creating a level approval expires the box's pending level approvals of the same repo in the same transaction, so a series of pushes leaves one approval, for the newest commit.

### Network

Without TLS the hub binds only a loopback or Tailscale address (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`); a wildcard, LAN or public address needs `tls_cert` and `tls_key`. Every response of the hub and the console passes `HostAllowlistMiddleware`: a `Host` that isn't a loopback name or one of `[hub] allowed_hosts` gets `403`, so a DNS-rebound page can't reach it.

## The box daemon

[Manual: The daemon](manual.md#the-daemon)

`internal/boxd` keeps one `StateCache`: the registry, boxes, nodes and this box's approvals, read whole at start and kept current by one stream from the hub (its last seq in `stream-seq.json`, so a restart catches up). Each controller is a loop woken by its own trigger (a full sweep, or named repos or nodes) when the stream brings what it cares about, and on its own timer. While the daemon drains for a restart, in-flight work finishes and no new work starts (multi-item passes stop between items) while presence keeps heartbeating; SIGTERM still stops the daemon cleanly rather than re-execing it.

| Controller | Timer | What a pass does |
|---|---|---|
| Presence | 30 s | the heartbeat: version, OS, T3 expiry, each repo's disk state (`os.Stat`, HEAD, branch, dirty), CPU, memory, disk, notes (first 16 KB of `notes.md`) |
| Leveler | 15 min, `repo.landed`, reconnect | clone (when `auto_clone`), fast-forward, push `publish`, or on a secure box hold for a level approval |
| Plugins and self-update | at start; `[update] check_every` | write and wire the embedded plugin; sync declared plugins; check, build, gate, swap, restart |
| Scaffolder | 15 min, row or version change | scaffold each `ship` repo this box hosts in a detached worktree, verify, push under `land.<repo>` |
| Sessions | `[liveness] poll_every` | poll each local session: settle a done one, wake one with unread mail, nudge an idle working one past a context threshold, mark a quiet one `silent`; land queued landings; run box commands; start fixers; prune |
| Routines | 1 min, a job queued | claim and run `routine.<kind>` jobs for the registry's kinds, kinds in parallel |

### Local ground truth

Every session this box starts is recorded in `<state dir>/local-nodes/<path>.json`: its role, parent, family, repo, repo path, worktree, branch, runner kind and thread, session id and harness, token file, judged review refusal count and start time. Landing, waking, stopping and pruning load paths and thread ids only from there, checked against the registry's checkouts and `[runner] worktrees` (git is called with `--` before paths, and a landing checks the branch is the lead's), never from the hub.

**Local pushes.** `local-pushes.json`, written under `local-pushes.lock` by the daemon's lander, the scaffolder and `land --sync`, lists each push this box made to a repo's `main` (from base to commit). A secure box's leveler moves a plugin-bearing checkout without an approval only when every step from its HEAD (or the HEAD last approved, in `level-approvals.json`) to the target is one of these.

### Landing

A lead's `land` sets its `ready_phase` to `queued`. The sessions controller, for each local lead queued: takes `ready.<path>` (one landing per lead), moves a held lead to `held`; else moves it to `landing`, takes `land.<repo>`, and runs `land --sync`'s lander in the lead's recorded worktree with a check before the push that the hold is clear and the request still queued (`node.ready` `cancelled` cancels the in-flight landing context too). Each lease is renewed every third of its life; a lost lease cancels the landing. A push that succeeded is always recorded, each hub write retried through a blip: the local push, `landed: <text>` to the lead's inbox (before `SetReady` and `done`, with a deterministic idempotency key so a live `bmesh node wait` always finds the message before leaving and `settle` waits for the closing turn), `ready_phase` `landed`, `repo.landed`, the node `done`, and word to the fixer on this box whose family it built under (an M fix). A refusal writes `landing refused: <why>` to the lead first, then sets `refused` and the node back to `working`; a judged review refusal (`ReviewFailure`) increments the local node's `review_refusals` count and appends a rework nudge on every third refusal (3, 6, 9, …). Messages to a lead go to its inbox and to its session (keyed by the message, so a retry delivers once) unless a local `bmesh node wait` holds `<state dir>/waiters/<path>.lock`: an explicit per-node waiter state machine (`waiterNone` → `waiterLive` → `waiterExited`) skips runner sends and `silent` while live, holds `settle` and fallback wakes across `WaiterExitGrace` after the lock releases, and falls back to waking the session (even on `done`) if the waiter died before marking the message read. Waiter lock files are removed only when the session is forgotten.

### Box RPC

[Manual: Box commands](manual.md#box-commands)

A box command is a job on queue `box.<name>` whose payload is `{op, repo, node, family, args}`: `build`, `ideate` and `fix` run as bmesh's own command in-process (`runCtx`), their arguments rebuilt as flags (every value validated; no shell); `stop` interrupts the local session, marks it `stopped` and drops the runner's state; `prune` prunes one node (`node forget`). The job's output is the command's.

### Queued builds

Specs passed to `bmesh build` that wait on the three-lead repo cap, `[runner] max_leads` or an unsettled lower spec are persisted on queue `build.<box>` as `QueuedBuild` payloads. The host box's RPC controller drains `build.<box>` (including stale reclaimed `running` jobs) in FIFO order after `box.<box>` commands (woken by `node.updated`, `repo.landed`, leveler moves and `job.queued`), claiming each ready job by id (`ClaimJobID`), running `build` through the box RPC executor and refreshing cached nodes before completing the job so `startFixers` never races ahead of a newly started lead.

### Fixers

The sessions controller keeps the families of its repos' leads. A family whose leads are all settled, with no queued or running `build.<box>` jobs remaining in that family, no live fixer, feedback pending and its repo hosted here, gets `fix --family <F>` once; new feedback lets it get another. Never on a secure box, nor on an admin box of a multi-box mesh. `fix` with no `--family` takes the repo's one family with feedback pending. The fixer node's `family` is the family it clears; its M fixes build under its own path, and the build family gate passes the family it clears (whose feedback it drains last). When a lead under a fixer's family lands, the lander also tells that fixer, if it is a session on this box, `<lead> landed: <done line>`.

### Routine jobs

A `routine.<kind>` job's payload is `RoutinePayload{Args, Model, Effort, Text}`: the kind's args, the model of a model kind (default its first), and the effort and text the model gets (a landing's review sets `Effort` by size and `Text` to `base: <sha>` and `spec: <path>`). A job whose requester is not a box or the operator (`store.TrustedRecorder`) and sets `Text` or `Effort` fails, as does an effort other than `low`, `medium`, `high` or `xhigh`. The worker runs the kind as `refs/remotes/origin/main` has it. A model kind's passing run with no args also records the change's patch-id (from its merge-base with `refs/remotes/origin/main`), and only such a result (key ending `:`, recorded by a box or the operator) carries to a rebased tree with the same diff.

### Self-update

[Manual: Self-update](manual.md#self-update)

With `[update] repo`, the updater follows a bmesh-owned clone of that row's checkout (`<cache>/bmesh/update`), finds the target (`release`: the newest `vX.Y.Z` tag on `main`; `latest`: the newest commit under `code`), builds it into a sibling temporary file, runs `<new> serve --check`, takes the update lock, drains the controllers, swaps the binary in place (rename on Unix; on Windows the running binary is renamed aside first), and restarts: `syscall.Exec` on Unix, a clean exit the supervisor or service restarts on Windows. A failed install waits `check_every`, doubling with each failure in a row up to 6 hours. Without `[update] repo`, it writes `update.txt` when behind. A binary swapped by `bmesh update` is noticed by its mtime and size and restarted onto.

### Plugins

[Manual: Plugins](manual.md#plugins)

The embedded plugin is stamped `<digest12> <version>` (a digest of its files and `bmesh version`'s label) and written to `<state dir>/plugin`: on Unix a fresh directory beside it, then a symlink renamed over the old one (no moment without one); on Windows a directory swap that keeps the old one until the new is in place. Each harness found on `PATH` is pointed at it: Claude Code (a local marketplace, `claude plugin marketplace update`, `plugin update`), Antigravity (its `plugins.json`) and Codex (a generated `.codex-plugin/plugin.json`). Declared plugins are installed and enabled per harness and refreshed when the checkout's HEAD moves, recorded per harness as `<repo>@<sha>` in `plugin-sync.json`.

**Does a session load from this checkout?** (`level.LoadsPlugins`, for a secure box.) Yes when a Claude Code marketplace reads the checkout or a dir in it, a Codex install's marketplace source is in it, or Antigravity's `plugins.json` or `skills.json` points into it or a snapshot install matches a plugin in it. What it can't ask counts as yes: a `claude` or `codex` that fails to answer, a malformed Antigravity config, and, with no `claude` or `codex` on the service's `PATH`, a checkout with a marketplace manifest.

## The console

[Manual: The console](manual.md#the-console)

`internal/webv2` serves `GET /` (one HTML page), `GET /app.css` and `GET /app.js` (its CSS and JS, embedded), `GET /api/overview` (the Live tab's four sections as JSON), `GET /api/history?range=1h|6h|24h|7d` (the lazily loaded History tab: bucketed box metrics, landings, finished routine jobs and per-model usage), `GET /api/lead/{path}` (a lead's drawer: its tree, spec, unread inbox, recent events) and `GET /api/stream`, all `GET`, read straight from the hub's store behind the `Host` allowlist, with headers that keep the page from framing or loading anything but its own files. The page builds its DOM with `textContent`, never `innerHTML`.

`/api/stream` sends a `hello` frame, then one `change` frame per new event (its seq, kind and node, no text), with pings between; the page refetches what it shows on each. It starts at the log's tail, found without reading the log: it doubles `x` while an event after `x` exists, then bisects, each step one primary-key lookup.

## Metrics

[Manual: Metrics](manual.md#metrics)

`GET /metrics` renders OpenMetrics text from the store on each request: each box's last `box_metrics` row, `online` and T3 expiry; live nodes by role; the count of `landed` events; routine jobs by kind and status; usage totals by model and type, and cost by model. `internal/sysmetrics` samples the heartbeat's numbers from the OS alone, no subprocess: `/proc/stat`, `/proc/meminfo` and `statfs` on Linux; `host_statistics64`, `sysctl` and `statfs` on macOS; `GetSystemTimes`, `GlobalMemoryStatusEx` and `GetDiskFreeSpaceEx` on Windows. CPU is the busy share since the previous sample (0 on the first); disk is the filesystem holding the state dir.

## The v1 import

[Manual: Upgrading from v1](manual.md#upgrading-from-v1)

`internal/migrate.AutoImport` runs before `serve` reads its config, unless `<state dir>/v2-migrated` exists. A box with nothing of v1 is only marked. Otherwise: v1's `repos.toml` rows and `roster.json` boxes go into the store (hub box only; a corrupt roster stops the import unmarked); `config.toml` is rewritten in v2's layout from its v1 tables (`[mesh]`, v1 `[hub]` keys, ...), the old file kept as `config.toml.v1.bak`, a v1 hub address becoming `[hub] url` on port 3774 and a wildcard listen becoming loopback with a warning; the JetStream store is removed once the store holds the import, the log saying what it held. Every step is safe to run again, so an import that stopped part-way runs whole on the next start.

## Runners

[Manual: Runners](manual.md#runners)

**`t3`** speaks T3's MCP over HTTP with the token `t3 login` wrote. `initialize` runs once per process behind a mutex, so concurrent starts share one session; each send carries a `clientRequestId` keyed by the inbox message it delivers, so a retry doesn't send twice. `gemini-*` models launch on provider `antigravity` with `options.thought_level`; other models launch on `claudeAgent` with `options.effort`. A done node's thread is settled once (`settled_at`), after its final turn ends.

**`claude`** runs one headless `claude -p` per turn in the session's worktree, resuming its session id, with `BMESH_NODE`, `BMESH_TOKEN` and `BMESH_CONFIG` in its environment; a thread id is checked against the allowed shape before it reaches a path or a command, and per-thread state is written under a file lock (`flock`, `LockFileEx`). Model-backed routine jobs run through headless `agy --input-format stream-json --output-format stream-json` (prompt on stdin, scoped by `--settings` permissions with `agentMode: ""`, `--disable-slash-commands`, and `enableTerminalSandbox: true` / `toolPermission: "proceed-in-sandbox"` plus a read-only mount of the linked worktree's git common dir when commands are allowed) for `gemini-*` models, and `claude -p` for other models.

## Build and test

[Manual: Build and test](manual.md#build-and-test)

Tests use an in-memory or temporary SQLite store and a real hub over `httptest`; runner tests drive the shell fakes in `testdata/`, never a real T3 or `claude`. No test uses `/tmp`.
