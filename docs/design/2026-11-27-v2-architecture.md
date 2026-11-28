# buildermesh v2: SQLite Hub, Desired-State Boxes, Lean Core

Status: design settled with Rick on 2026-11-27 (grilling Q1–Q13) following a full repo audit of ergonomics, reliability, tooling fit, overengineering, and security. Supersedes the NATS JetStream hub/leaf substrate of [2026-10-14](2026-10-14-buildermesh.md) and the v1 fleet/web/upgrade sprawl, while preserving [2026-10-24-lean](2026-10-24-lean.md)'s core model ("one way in, state out of git") and every non-negotiable (single Go binary, zero external infrastructure required, 1 box or N boxes over Tailscale, T3 Code as the console, no vendor relay, portable on macOS, Linux, and Windows).

## Why

The 2026-11-27 audit of the ~55k non-test Go LOC (+ ~40k test LOC, ~4.4k web JS/CSS) traced roughly 80% of the repo's ergonomics gaps, reliability bugs, performance hotspots, and security bypasses to three root structural choices:

1. **NATS JetStream stretched into an ACID database, lock manager, OLAP store, and auth boundary.** Thirteen KV buckets, two 30-day streams, hand-rolled `multi_last` wire JSON, 5 ms `caughtUp` spin-polls, 100-message `-NAK` inbox scans, 373-LOC polling priority leases, client-clock expiry, 30-day full-stream replays on web requests, a 2.5-minute serial daemon test suite, and a single shared `nats.token` that lets any peer or prompt-injected agent bypass the signed-hosts boundary via unsigned `bm-ready`, `bm-nodes`, `bm.inbox.*`, and `bm.feedback.>`.
2. **Three conflicting cross-box control planes and frozen startup config.** Signed NATS host jobs (3k LOC), ad-hoc `ssh -o BatchMode=yes ... bash -lc` (`ideate`, `fix`, `work`'s `build`), and unsigned NATS KV side-effects all act on remote boxes. Meanwhile, `routines()` trapped update notices and self-update behind `[runner] checkouts != ""` (silently disabling them on secure/Mac boxes), `hostsNode`'s hot-reloaded `repos.toml` never reached `routines`/`fixer`/`web`, `land` never leveled other boxes, and `putPresence` advertised uncloned repos.
3. **Observability and meta-tooling sprawl.** Over 12k LOC of custom BI/APM dashboards (`web` + 15 JS modules, `hoststat` with macOS `lsof` polling, `audit` bash lexer, `usage` baseline heuristics) plus a custom TOML upgrade-notes DSL (`internal/upgrade`) and half-working legacy paths (`tmux`, `pooled`/`yield` scheduler, pre-lean git compat) eclipsed the core workflow.

**Target:** Cut the codebase from **~55k → ~20k non-test Go LOC**, drop the test suite from **~3 minutes → <15 seconds**, make cross-box capability (repos, plugins, skills, scaffolds, binary updates) genuinely passive, and enforce real security boundaries by construction.

## Settled Decisions (Q1–Q13)

| # | Area | Decision |
|---|---|---|
| 1 | **Substrate** | Replace NATS JetStream + `bmesh hub` + leaf nodes with an embedded **SQLite WAL + HTTP/SSE hub** inside `bmesh serve`. |
| 2 | **Transport & Auth (Q1)** | Per-box Ed25519 identity (joined via one-time invite code) + daemon-minted, hub-enforced capability tokens scoped to `(box, node_path, role)`. Plain HTTP on loopback/Tailscale by default; optional TLS / Tailscale Serve off-tailnet. |
| 3 | **Repo Registry (Q2)** | Hub SQLite is the single source of truth (`bmesh repo add/edit/remove`), pushed live to all boxes over SSE; TOML `import`/`export` for backup or bulk edits. |
| 4 | **Passive Reconciler (Q3, Q13)** | Auto fast-forward on every `land`/wake (never touches dirty/diverged; holds plugin-bearing repos on `secure` boxes); opt-in `auto_clone` per repo/box; decoupled self-update + atomic multi-harness plugin sync (`claude`, `agy`, `codex`); declarative `plugins` on tools repos (auto-install + commit-SHA refresh tracking across all 3 harnesses). |
| 5 | **Feature Cuts (Q4)** | Delete `hoststat`, `audit`, `usage` baselines/heuristics (keep simple SQLite token/cost rows), `upgrade` TOML DSL (replaced by automatic idempotent Go migrations + `CHANGELOG.md`), `tmux` runner, `pooled`/`batch_idle`/`go`/preemptible yield leases/`proc` CPU stall checkups, and pre-lean compat paths. |
| 6 | **Visuals Split (Q5)** | Tiny built-in ~1–1.5k LOC 4-section **Live Ops Console** (`Needs You`, `Live Leads & Trees` + detail drawer, `Routines`, `Specs`); all historical charts, trends, and host metrics move to optional **Grafana**. |
| 7 | **Box CPU / RAM / Disk (Q11)** | Collect 3 lightweight OS-native numbers (`cpu_pct`, `mem_used/total`, `disk_used/total`; ~150 LOC, zero `lsof`, zero per-process tables) on each box's 30 s heartbeat into SQLite + zero-dep stdlib `GET /metrics` (OpenMetrics) — zero external exporters required on Linux, macOS, or Windows. |
| 8 | **`addons/t3done` (Q6)** | Keep as a tiny (~250 LOC) optional add-on (SQLite is already linked for the hub) until T3 MCP exposes `pendingBackgroundTasks`. |
| 9 | **OS Support (Q7)** | First-class macOS, Linux, **and Windows** (real `LockFileEx` file locking, `serve --restart --detach`, `schtasks`, Windows-safe plugin swap, 3-metric heartbeat). |
| 10 | **Keychain Approvals (Q9)** | On `secure`/`admin` boxes, macOS Keychain + `osascript` approval applies **only** to 3 human-trust boundaries: (1) box invite/revoke, (2) moving a plugin-loaded repo checkout on a `secure` box, (3) repo registry edits proposed from a *non-admin* box. Direct admin edits and non-plugin operations run without Keychain friction. |
| 11 | **Auto-Scaffold (Q10)** | On each repo's `host`, the reconciler auto-commits and pushes `bmesh: scaffold <repo>` in a temp worktree under `land.<repo>` when `bmesh` or registry fields change (`AGENTS.md` managed blocks, `.bmesh/config.toml`, `.bmesh/routines/*.toml`), preserving hand-customized rule blocks. |
| 12 | **CLI & Vocabulary (Q12)** | Clean break on `v2.0` from 47 top-level commands to ~15 orthogonal noun-verb commands, first-class `stopped` state in DB enum, disambiguated "hold" vocabulary, and updated embedded `skills/` + `scripts/skilltest`. |
| 13 | **Execution & Cutover (Q8)** | Staged in-place refactor on a `v2` branch preserving proven pure packages (`spec`, `checkout`, `runner/t3v2`, `hosts/keystore.go`, `skilltest`; `merge`, the rebase conflict auto-resolver, stays deleted), with a one-shot `v1 -> v2` auto-import on first start. |

---

## Pillar 1: Embedded SQLite WAL + HTTP/SSE Hub (`internal/store`, `internal/hub`)

### Process Model

There is **one** daemon binary and **one** daemon process per box: `bmesh serve`.

| Mode | Command / Config | Behavior |
|---|---|---|
| **Single box** (default) | `bmesh serve` | Embeds SQLite WAL at `<state dir>/hub.db` and serves the hub API + Live Ops Console on loopback (`127.0.0.1:3774`). |
| **Multi-box hub** | `bmesh serve --hub` (`[hub] listen = "<tailnet-ip>:3774"`) | Opens `<state dir>/hub.db` (WAL, `busy_timeout=5000`, single writer pool + concurrent readers), serves box API + SSE + Live Ops Console + `/metrics`, and runs this box's own local daemon controllers. |
| **Multi-box member** | `bmesh serve` (`[hub] url = "http://<hub-tailnet-ip>:3774"`) | Holds one persistent SSE stream to the hub, serves local loopback UI redirect/proxy if desired, and runs this box's local daemon controllers. |

No separate `bmesh hub` process, no NATS leaf node, no `hub.json`/`serve.json` skew, and no `nats.token` file to copy by hand.

### Normalized SQLite Schema

All hub state lives in one SQLite database managed by automatic, idempotent Go migrations (`schema_migrations`) run on `serve` startup:

```sql
boxes (
  name TEXT PRIMARY KEY,
  pubkey BLOB NOT NULL,
  role TEXT NOT NULL,            -- 'admin' | 'worker' | 'secure'
  os TEXT NOT NULL,              -- 'darwin' | 'linux' | 'windows'
  version TEXT NOT NULL,         -- binary release/commit
  online INTEGER NOT NULL,
  last_seen INTEGER NOT NULL,    -- hub unix seconds
  t3_expires_at INTEGER,         -- nullable; enables cross-box T3 expiry visibility
  notes TEXT NOT NULL DEFAULT '',
  repos_json TEXT NOT NULL       -- disk-verified per-repo status: {cloned, head, dirty, branch}
)

repos (
  name TEXT PRIMARY KEY,
  path TEXT NOT NULL,            -- default relative/expanded path template
  mode TEXT NOT NULL,            -- 'ship' | 'companion' | 'publish' | 'fork' | 'dormant'
  remote TEXT NOT NULL DEFAULT '',
  host TEXT NOT NULL DEFAULT '',
  ux_host TEXT NOT NULL DEFAULT '',
  pin TEXT NOT NULL DEFAULT '',
  auto_clone INTEGER NOT NULL DEFAULT 0,
  verify_json TEXT NOT NULL DEFAULT '[]',
  surfaces_json TEXT NOT NULL DEFAULT '[]',
  routines_json TEXT NOT NULL DEFAULT '["verify","review"]',
  code_json TEXT NOT NULL DEFAULT '[]',
  plugins_json TEXT NOT NULL DEFAULT '[]',   -- e.g. ["*"] or ["pocock","method"]
  setup_cmd TEXT NOT NULL DEFAULT '',
  setup_inputs_json TEXT NOT NULL DEFAULT '[]',
  setup_timeout TEXT NOT NULL DEFAULT '10m',
  next_spec_id INTEGER NOT NULL DEFAULT 1,   -- replaces bm-specids CAS loop
  updated_at INTEGER NOT NULL
)

nodes (
  path TEXT PRIMARY KEY,         -- '<lead>', '<lead>.<exec>', '<repo>-round-<N>', etc.
  role TEXT NOT NULL,            -- 'lead' | 'executor' | 'round' | 'engineer' | 'fixer' | 'routine'
  parent TEXT NOT NULL DEFAULT '',
  family TEXT NOT NULL DEFAULT '',
  repo TEXT NOT NULL DEFAULT '',
  spec_id INTEGER,
  host TEXT NOT NULL,
  branch TEXT NOT NULL DEFAULT '',
  runner_kind TEXT NOT NULL DEFAULT '',      -- 't3' | 'claude' | ''
  runner_thread TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,           -- 'idle'|'working'|'asking'|'silent'|'landing'|'held'|'blocked'|'stopped'|'done'
  state_text TEXT NOT NULL DEFAULT '',
  state_at INTEGER NOT NULL,
  hold_gate TEXT NOT NULL DEFAULT '',        -- '' | 'land' | 'now'
  hold_text TEXT NOT NULL DEFAULT '',
  ready_phase TEXT NOT NULL DEFAULT '',      -- '' | 'queued' | 'refused' | 'landed' | 'cancelled'
  ready_text TEXT NOT NULL DEFAULT '',       -- done line or refusal summary
  settled_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
)

events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  at INTEGER NOT NULL,
  from_actor TEXT NOT NULL,      -- node path, 'daemon.<box>', or 'operator'
  to_actor TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,            -- 'started'|'progress'|'ask'|'blocked'|'stopped'|'done'|'landed'|...
  text TEXT NOT NULL DEFAULT '',
  payload_json TEXT NOT NULL DEFAULT '{}',
  idempotency_key TEXT UNIQUE    -- permanent dedup (replaces 2-minute Nats-Msg-Id window)
)

inbox (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  to_path TEXT NOT NULL,
  from_actor TEXT NOT NULL,
  kind TEXT NOT NULL,            -- 'message' | 'report' | 'reply' | 'release'
  body TEXT NOT NULL,
  meta_json TEXT NOT NULL DEFAULT '{}',
  created_at INTEGER NOT NULL,
  read_at INTEGER,               -- NULL while unread; replaces pull-consumer Ack/-NAK hacks
  idempotency_key TEXT UNIQUE
)

jobs (
  id TEXT PRIMARY KEY,
  queue TEXT NOT NULL,           -- 'routine.<kind>' or 'box.<name>'
  repo TEXT NOT NULL DEFAULT '',
  commit_sha TEXT NOT NULL DEFAULT '',
  tree_hash TEXT NOT NULL DEFAULT '',
  payload_json TEXT NOT NULL,
  requester TEXT NOT NULL,
  status TEXT NOT NULL,          -- 'queued' | 'running' | 'ok' | 'fail' | 'cancelled'
  claimed_by TEXT NOT NULL DEFAULT '',
  heartbeat_at INTEGER,
  output TEXT NOT NULL DEFAULT '',
  result_key TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  finished_at INTEGER
)

results (
  key TEXT PRIMARY KEY,          -- '<kind>:<tree_hash>:<args_hash>'
  kind TEXT NOT NULL,
  repo TEXT NOT NULL,
  tree_hash TEXT NOT NULL,
  patch_id TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  ok INTEGER NOT NULL,
  output TEXT NOT NULL DEFAULT '',
  recorded_by TEXT NOT NULL,
  recorded_at INTEGER NOT NULL
)

leases (
  slot TEXT PRIMARY KEY,         -- 'land.<repo>', 'slot.<repo>.<name>', 'ready.<path>'
  holder TEXT NOT NULL,
  expires_at INTEGER NOT NULL    -- hub server unix seconds (immune to client clock skew)
)

approvals (
  id TEXT PRIMARY KEY,
  box TEXT NOT NULL,             -- target box owning the approval
  kind TEXT NOT NULL,            -- 'level' | 'repo_edit'
  target TEXT NOT NULL,          -- repo name
  summary TEXT NOT NULL,
  payload_json TEXT NOT NULL,
  status TEXT NOT NULL,          -- 'pending' | 'approved' | 'denied' | 'expired'
  created_at INTEGER NOT NULL,
  resolved_at INTEGER
)

feedback (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  family TEXT NOT NULL,
  repo TEXT NOT NULL,
  from_node TEXT NOT NULL,
  spec_id INTEGER,
  commit_sha TEXT NOT NULL DEFAULT '',
  location TEXT NOT NULL DEFAULT '',
  fixed_sha TEXT NOT NULL DEFAULT '',
  text TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  drained_at INTEGER
)

steps (
  repo TEXT NOT NULL,
  spec_id INTEGER NOT NULL,
  step_num INTEGER NOT NULL,
  note TEXT NOT NULL DEFAULT '',
  done_at INTEGER NOT NULL,
  done_by TEXT NOT NULL,
  PRIMARY KEY (repo, spec_id, step_num)
)

usage (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  at INTEGER NOT NULL,
  box TEXT NOT NULL,
  repo TEXT NOT NULL,
  node_path TEXT NOT NULL,
  role TEXT NOT NULL,
  model TEXT NOT NULL,
  input_tokens INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL,
  cache_read_tokens INTEGER NOT NULL,
  cost_usd REAL NOT NULL DEFAULT 0
)

box_metrics (
  at INTEGER NOT NULL,
  box TEXT NOT NULL,
  cpu_pct REAL NOT NULL,
  mem_used_bytes INTEGER NOT NULL,
  mem_total_bytes INTEGER NOT NULL,
  disk_used_bytes INTEGER NOT NULL,
  disk_total_bytes INTEGER NOT NULL,
  PRIMARY KEY (box, at)
)
```

Retention pruning runs inside the hub once per hour (e.g., `box_metrics` 30d, `events`/`inbox`/`jobs`/`usage` 90d, `results` per `[results] keep`).

### Hub HTTP + SSE API

All writes are JSON over HTTP/1.1 or HTTP/2; all real-time updates (events, registry changes, jobs, holds, approvals, landings) flow over **one** `GET /v1/stream?after_seq=<N>` SSE endpoint with automatic client reconnect and catch-up replay:

- **Box & Fleet:** `POST /v1/boxes/invite`, `POST /v1/boxes/join`, `DELETE /v1/boxes/{name}`, `POST /v1/boxes/{name}/heartbeat`, `GET /v1/boxes`
- **Registry:** `GET /v1/repos`, `GET /v1/repos/{name}`, `PUT /v1/repos/{name}`, `DELETE /v1/repos/{name}`, `POST /v1/repos/{name}/claim-spec-id`
- **Nodes & Messaging:** `GET/POST /v1/nodes`, `GET/PATCH/DELETE /v1/nodes/{path}`, `POST /v1/nodes/{path}/event`, `POST/DELETE /v1/nodes/{path}/hold`, `POST /v1/nodes/{path}/ready`, `GET/POST /v1/inbox/{path}`, `POST /v1/inbox/{id}/read`
- **Jobs, Results, Leases:** `GET/POST /v1/jobs`, `GET /v1/jobs/{id}`, `POST /v1/jobs/claim`, `POST /v1/jobs/{id}/heartbeat`, `POST /v1/jobs/{id}/complete`, `POST /v1/jobs/{id}/unclaim` (a worker hands back a job it can't run; it is never offered to that worker again), `POST /v1/jobs/{id}/cancel`, `GET/POST /v1/results`, `GET /v1/leases/{slot}`, `POST /v1/leases/{slot}/acquire|renew|release`, `DELETE /v1/leases/{slot}` (force-release)
- **Approvals, Feedback, Steps, Usage:** `GET/POST /v1/approvals`, `POST /v1/approvals/{id}/resolve`, `GET/POST /v1/feedback`, `POST /v1/feedback/drain`, `GET/POST /v1/steps`, `GET/POST /v1/usage`
- **Events, Streaming & Observability:** `POST /v1/events` (a box's or the operator's event no node is behind, such as `repo.landed`), `GET /v1/events?node=&kind=&limit=` (recent events; a node reads its own tree's), `GET /v1/stream` (SSE, gapless replay then live, `stream.reset` when the caller is past the log's end), `GET /metrics` (OpenMetrics text), `GET /` + `GET /api/*` (Live Ops Console, loopback/configured-host `Host`-header checked)

### Auth & Security Model (Structural by Design)

1. **Box Authentication:** Every box holds an Ed25519 keypair (`0600` on disk; admin/approval key in macOS Keychain or scrypt-encrypted file, reusing `internal/hosts/keystore.go`). Every box request signs `(method, path, body_sha256, timestamp, nonce)` with its Ed25519 key (verified against `boxes.pubkey` within ±2 min clock window; nonce cache in hub RAM). On a single box, loopback requests use a local `0600` daemon secret.
2. **Scoped Capability Tokens for Agent Sessions:** When a box daemon starts a lead, engineer, fixer, or executor, it requests/mints a short-lived HMAC/Ed25519 bearer token bound to `{box, node_path, role, exp}` passed via `BMESH_TOKEN` (never the box key). The hub enforces strict capability rules on every route:
   - A `lead` token may only emit events/ready/progress/done for its own `node_path`, claim/create executors under `<node_path>.*`, queue routines, send inbox messages, and read its own inbox.
   - An agent token **cannot** create/modify nodes on another box, alter `worktree`/`runner_thread` of any node, write `approvals`, modify `repos`, or spoof `from_actor`.
   - `fixer` auto-start never runs on a `secure` box and requires explicit `repo.host == box`.
3. **Local Ground Truth for Dangerous Local Actions:** Each box daemon persists its own spawned sessions (`<state dir>/local-nodes/<path>.json`: trusted `worktree`, `repo_path`, `runner_thread`, `role`). `land`, `wake`, `poll`, `stop`, and `prune` **only** trust local paths verified against local ownership and registered repo/worktree roots (with `--` before git args and `p.Branch != branch` merge checks) — closing F-01, F-02, F-03, and F-06 at the root.
4. **Three Human Keychain Approval Boundaries (Q9):**
   - Inviting or revoking a box on the fleet (`admin` Keychain + `osascript`).
   - Fast-forwarding/installing a plugin-bearing repo checkout on a `secure` box when the commit did not originate locally (`secure` box Keychain + `osascript`, fail-closed across Claude, Antigravity, and Codex).
   - Applying a `bmesh repo` edit submitted by a *non-admin* box (`admin` Keychain + `osascript`; edits typed directly by the operator on the admin box apply immediately).
5. **Transport:** Plain HTTP is allowed only on loopback (`127.0.0.1`, `::1`) and Tailscale ranges (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`); non-loopback/non-tailnet binds require TLS (`--tls-cert`/`--tls-key` or Tailscale Serve). The Live Ops Console enforces an explicit `Host` header allowlist (`403` otherwise, closing F-05).

---

## Pillar 2: Unified Box Daemon & Desired-State Controllers (`internal/daemon`)

`bmesh serve` runs **one shared live state cache** updated by the single SSE stream from the hub — zero frozen `d.Cfg.Repos` at boot, zero 60 s `ListNodes` storms, and zero `ssh bash -lc` side-channels. Six small, independent controllers subscribe to that cache:

### 1. Presence & Box Metrics Controller
- Sends a 30 s heartbeat to the hub carrying:
  - Binary version/OS, T3 token expiry (`t3_expires_at`, so `bmesh status` on any box warns when *any* box's T3 login is under 7 days or expired),
  - **Disk-verified** repo state (`os.Stat` cloned/absent, HEAD SHA, branch, dirty — never advertising uncloned repos),
  - **3 lightweight OS-native metrics** (`cpu_pct`, `mem_used/total`, `disk_used/total` via `/proc` on Linux, `sysctl`/`host_statistics64`/`statfs` on macOS, `GetSystemTimes`/`GlobalMemoryStatusEx`/`GetDiskFreeSpaceEx` on Windows — ~150 LOC total, zero `lsof`, zero per-process scraping).

### 2. Event-Driven Passive Leveler (`internal/level`)
- Triggers on three events: (a) hub emits `repo.landed` (instant cross-box leveling within seconds), (b) daemon startup / laptop wake (SSE reconnect), and (c) a gentle 15-minute reconciliation tick.
- If `repo.auto_clone == true` (or box-level `auto_clone = true` for `ship` repos) and the checkout is absent with `repo.remote != ""`, clones it cleanly.
- Fast-forwards clean `main` checkouts (never touches dirty, diverged, or non-`main` branches; surfaces drift in `status` and `Needs You`).
- **Fail-closed `secure`-box plugin check (fixes F-04):** Checks Claude marketplaces, Codex installs (`plugin.Within` + on-disk fallback + fail-closed on errors), and Antigravity configs/snapshots (resolving symlinks and existing ancestors). If `secure` and commit came from elsewhere, opens an `approvals` row and notifies; once approved, fast-forwards and invokes the Plugin Controller.

### 3. Decoupled Self-Update & Multi-Harness Plugin Controller (`internal/selfupdate`, `internal/plugin`)
- **Runs on every box** (completely independent of `routines`, fixing the Mac routines-off blind spot).
- **Binary updates:** Checks target release on `[update] repo` or upstream Go module; on auto-updating boxes, builds into a sibling temp file, runs `<new> config check`, drains active work, swaps binary (real `LockFileEx` on Windows), and restarts (`syscall.Exec` on Unix; clean exit 0 under `serve --restart` on Windows). On manual-update boxes, writes `<state dir>/update.txt` for SessionStart hooks and auto-restarts `serve` cleanly when `bmesh update` swaps in a new binary.
- **Embedded `bmesh` plugin:** Stamps `<digest12> <version>` from the build tag (never hardcoded `0.8.0`), swaps `<state dir>/plugin` via **atomic symlink** on Unix (`ln -s` + `rename`, zero missing-dir window) or safe dir swap on Windows, and automatically wires/refreshes **all detected harnesses (`claude` including `marketplace update` + `plugin update`, `agy`, and `codex`)** on startup and update.
- **Declarative external plugin repos (Q13):** For any repo row with `plugins` set (e.g. `plugins = ["*"]` or named plugins on `rickdiculousli-tools`):
  - Ensures declared plugins are **installed and enabled** across every detected harness on the box (so new boxes and newly added plugins require zero manual commands).
  - Tracks `<repo>@<commit_sha>` per harness in `<state dir>/plugin-sync.json`, refreshing cached plugin snapshots whenever HEAD moves even if `plugin.json`'s `version` string was not bumped.
  - On `secure` boxes, runs immediately after the single Keychain approval of the repo's fast-forward (or immediately if the commit was authored locally).

### 4. Declarative Repo Scaffold Controller (`internal/scaffold`)
- Runs on each `ship` repo's designated `host` whenever the repo row changes or `bmesh` updates to a new version.
- Handles new repos, added/removed `routines`, new `setup` config (creating `.bmesh/config.toml` if missing), and updated `AGENTS.md` managed blocks (`done`, `proposals`, `mesh`, and uncustomized `rules`).
- Applies changes in a temporary worktree, runs `verify` if routines/config changed, acquires the `land.<repo>` mutex lease, commits `bmesh: scaffold <repo>`, and pushes `origin/main` (preserving any hand-customized rule block and surfacing it in `status`).

### 5. Session, Landing, Box-RPC & Auto-Prune Controller
- **Box RPC queue (`queue = 'box.<name>'`):** Handles remote `build`, `ideate`, `fix`, `stop`, and `prune` requests dispatched through the hub — **zero SSH required**.
- **Runners (`internal/runner`):** Only `t3` (with `singleflight`/mutex-protected MCP `initialize` and inbox-ID-keyed `clientRequestId`) and `claude` (with strict thread-ID validation and `flock`/`LockFileEx`). Optional `addons/t3done` stays behind `[addons] enable = ["t3-done"]`.
- **Daemon lander & wake:** Serializes `land` per repo with hub-clock `land.<repo>` mutex leases, re-checks `hold_gate` right before `git push`, never discards a succeeded push on transient network errors, and settles finished T3 units cleanly.
- **Auto-prune:** Sweeps clean, merged, `done` bmesh worktrees older than `[prune] after` (default `7d`) so finished worktrees and node rows don't accumulate forever.

### 6. On-Demand Routine Worker Controller (Opt-In per Box)
- Enabled via `[routines] enabled = true` (off by default on `secure` laptops).
- Subscribes to `jobs` in `queue = 'routine.<kind>'` for repos defined in the live hub registry.
- **Fetches a repo only when a job arrives** (eliminating 1-minute `git fetch` storms on idle repos).
- Runs two modes only: `inline` (local in caller's worktree) and `queued` (fresh detached worktree per job), backed by content-addressed `results` (`<kind>:<tree_hash>:<args_hash>`), simple SQLite mutex leases for hardware/exclusive slots, and plain command timeouts.

---

## Pillar 3: Visuals & Observability Split

### Built-in Live Operations Console (`internal/web`, ~1–1.5k LOC total)

One embedded single-page app served by `bmesh serve`, SSE-driven, read-only (`GET`), strict `Host` header validation, zero `innerHTML`/`eval`:

1. **Needs You:** Asking, blocked, silent leads, pending `secure` approvals, and any box with T3 sign-in expiring in `< 7d` or expired.
2. **Live Leads & Trees:** Active leads grouped by repo with nested executors, current landing step, and a click-through detail drawer (T3 thread link, spec markdown, live inbox).
3. **Routines:** Active/queued routine jobs and recent pass/fail results.
4. **Specs:** Compact filterable list of `proposed` / `building` (joined from live `nodes`) / `done` specs.

### Optional Grafana Stack (`contrib/grafana/`)

Zero Grafana runtime dependency in `bmesh`. Everything historical and analytical leaves the binary:

- **`GET /metrics`** (~80 LOC Go stdlib, OpenMetrics format): counters/gauges/histograms for `bmesh_box_cpu_percent`, `bmesh_box_memory_bytes`, `bmesh_box_disk_bytes`, `bmesh_box_online`, `bmesh_t3_token_seconds_remaining`, `bmesh_nodes_active`, `bmesh_landings_total`, `bmesh_landing_duration_seconds`, `bmesh_routine_jobs_total`, `bmesh_routine_duration_seconds`, `bmesh_tokens_total`, and `bmesh_cost_usd_total`.
- **Direct Read-Only SQLite Access:** Grafana's SQLite datasource plugin can also mount `<state dir>/hub.db?mode=ro` directly for ad-hoc tabular queries over `nodes`, `events`, `usage`, `box_metrics`, and `jobs` — running with **just Grafana** (no scraper) if desired, or paired with VictoriaMetrics/Prometheus scraping `GET /metrics`.
- Ship `contrib/grafana/dashboard.json` and a minimal `contrib/grafana/compose.yaml` in the repo.

---

## Pillar 4: CLI & Vocabulary Collapse (Stage 4)

Collapse the 47 top-level commands and 4 overloaded uses of "hold" into ~15 orthogonal commands:

| Domain | V2 Commands | Replaces / Disambiguates |
|---|---|---|
| **Setup & Run** | `init`, `serve`, `update`, `t3` | Drops `hub`, `plugin` (folded into `update` / `box`), `config check` (`serve --check`) |
| **Visibility** | `status [path]` | Unifies `mesh-status`, `thread-status`, cross-box T3 expiry, uncloned repos, scaffold/plugin drift, pending approvals |
| **Workflow** | `ideate`, `spec`, `build`, `land` (`--sync`), `hold` / `release` | `land` defaults to daemon-assisted (`ready` folded in); `hold` means **lead hold only** (renamed: `approval` for secure box, `queued` for routine jobs, `gate` for build-family feedback gate) |
| **Fleet** | `repo` (`list\|add\|edit\|remove\|import\|export\|sync\|scaffold\|prune\|release`), `box` (`list\|invite\|approve\|deny\|revoke\|notes`) | Unifies `repos`, `hosts`, `sync`, `scaffold`, `prune`, `release` |
| **Agent Plumbing** | `node` (`whoami\|event\|send\|inbox\|stop\|forget\|executor\|feedback\|context`), `routine` (`list\|run\|queue\|wait\|result`), `lease` | Collapses `started\|progress\|blocked\|ask\|done`, `executor`, `feedback`, `result`, `lock-lease`, `run`, `setup` |

---

## What Goes, What Stays

| Goes (~30k LOC deleted) | Stays (~20k LOC kept & tightened) |
|---|---|
| `nats-server/v2`, `nats.go`, `bmesh hub`, leaf nodes, 13 KV buckets, `multi_last`, `caughtUp`, `FetchMatch`, `bm-specids` CAS | Embedded SQLite WAL (`modernc.org/sqlite`) + HTTP/SSE hub + scoped capability tokens |
| `ssh -o BatchMode=yes` cross-box dispatch in `ideate`/`fix`/`work` | Hub Box-RPC queue (`box.<name>`) |
| `internal/hoststat` (1.1k LOC `lsof`/`ps`/`vm_stat`) | 150-LOC 3-metric OS-native heartbeat (`cpu`/`mem`/`disk`) + `/metrics` + Grafana |
| `internal/audit` (1.0k LOC bash lexer) | Move to `scripts/skilltest` if needed; out of `bmesh` binary |
| `internal/usage` runaway baselines & transcript phase heuristics | Simple per-turn/per-job token & cost rows in SQLite |
| ~80% of `internal/web` (15 JS modules, burndowns, timelines, host charts) | ~1–1.5k LOC 4-section Live Ops Console (`Host`-header validated) |
| `internal/upgrade` TOML DSL + 8 local update state files | Automatic idempotent Go migrations + plain `CHANGELOG.md` |
| `tmux` runner; pre-lean compat (`NNN: done at`, pre-097/121) | `t3` + `claude` runners; optional `addons/t3done`; Windows support (`LockFileEx`, `schtasks`, `serve --restart`) |
| `pooled` routines, `batch_idle`/`go`, preemptible yield leases, `internal/proc` CPU checkups | `inline` + `queued` fresh routines, content-addressed `results`, simple SQLite mutex leases, plain timeouts |
| `internal/hosts` replay salts, `bm-roster` KV sync, `defaultAccept = ["ping"]` | `internal/hosts/keystore.go` (Ed25519 + macOS Keychain/`osascript` for the 3 approval boundaries) |
| `internal/merge` (the rebase conflict auto-resolver): a conflicting rebase is refused and handed back to the lead | Proven core packages: `internal/spec`, `internal/checkout`, `internal/runner/t3v2`, `internal/brief`, `scripts/skilltest` |

---

## Staged Build Order & Cutover (`v2` Branch)

Build on a dedicated `v2` branch so `main` stays stable for `k16`, Mac, and Windows until cutover:

1. **Stage 1 — Amputate Dead Weight:** Delete `hoststat`, `audit`, `tmux`, `upgrade` DSL, `pooled`/`yield`/`proc` checkups, pre-lean compat paths, and BI views from `web`. Slim `usage` to simple counters. Verify the stripped codebase compiles and tests pass cleanly.
2. **Stage 2 — Swap Substrate (SQLite WAL + HTTP/SSE Hub + Auth):** Implement `internal/store` (SQLite schema + auto-migrations), `internal/hub` (HTTP/SSE API, Ed25519 box auth, scoped node capability tokens, `GET /metrics`), and replace `internal/mesh` + SSH dispatch with the hub client. Convert `internal/daemon` tests to parallel `:memory:` SQLite (`<15s` full suite). Add real Windows `LockFileEx`.
3. **Stage 3 — Unified Desired-State Box Daemon:** Build the 6 SSE-driven controllers on one shared live snapshot: Presence + 3-Metric Heartbeat, Event-Driven Passive Leveler (with `auto_clone` + fail-closed Claude/Agy/Codex `secure` holds), Decoupled Self-Update + Atomic Multi-Harness Plugin Sync (embedded `bmesh` + declarative external `plugins` by commit SHA), Declarative Auto-Scaffold, Session/Landing/Box-RPC/Auto-Prune, and On-Demand Routine Worker.
4. **Stage 4 — Surface Collapse, Live Ops Console, Grafana & Security Pass:** Collapse CLI to ~15 commands, update embedded `skills/` (measured with `scripts/skilltest`), build the 4-section Live Ops Console + `contrib/grafana/`, write the one-shot `v1 -> v2` auto-importer, and run a final security review on the ~20k-LOC surface.

### Cutover (`v2.0`)

Because `v2` replaces the NATS hub protocol with HTTP/SSE, cutover is a single ~5-minute flag-day upgrade per fleet:
1. Land or stop active leads on `v1`.
2. Upgrade the hub box (`k16`) to `v2.0` and start `bmesh serve --hub` (disable the retired `bmesh-hub` service). First start detects existing `config.toml`, `repos.toml`, `t3-token.json`, and box/roster keys, imports them into `hub.db`, and removes the old JetStream store.
3. Upgrade remaining boxes (Mac) to `v2.0`; first start imports local keys/T3 token, connects to `--hub`, and reconciles repos and plugins automatically.
4. Single-box users (including Windows): `bmesh update` → restart `bmesh serve` → automatic import into `hub.db`. No specs or landing proofs are touched (they live in git).
