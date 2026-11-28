# Grafana for bmesh (optional)

bmesh never needs Grafana. The built-in Live Ops Console shows what is happening now; this bundle is for history: box CPU, memory and disk over time, nodes, landings, routine jobs, tokens and spend. Pick one of the two ways in.

| File | What it is |
|---|---|
| `dashboard.json` | The dashboard: a **Box health** row and a **Mesh throughput and spend** row, every query on the hub's `GET /metrics` names. Import it into any Grafana with a Prometheus-compatible data source. |
| `compose.yaml` | VictoriaMetrics scraping the hub, and Grafana with the dashboard provisioned. |
| `scrape.yaml` | The scrape config VictoriaMetrics reads. |
| `provisioning/` | Grafana's data source and dashboard provisioning for the compose stack. |

## A. Scrape `GET /metrics` (VictoriaMetrics + Grafana)

On the box that runs the hub (`bmesh serve`, or `bmesh serve --hub` for several boxes):

```sh
cd contrib/grafana
docker compose up -d                                # hub on 127.0.0.1:3774
BMESH_HUB=100.101.102.103:3774 docker compose up -d # hub on its tailnet address
```

Open <http://127.0.0.1:3000> (first sign-in `admin` / `admin`); the bmesh dashboard is the home page. VictoriaMetrics scrapes every 30 s and keeps 90 days.

- `/metrics` sits behind the hub's Host allowlist like everything else, so the scrape must reach the hub by loopback or by the address it listens on (or a host in `AllowedHosts`). Both containers use the host's network for that reason, and both listen on `127.0.0.1` only. On Docker Desktop (macOS, Windows), turn on host networking in its settings first.
- Any Prometheus-compatible scraper works the same way: point it at `http://<hub>/metrics` and import `dashboard.json`, choosing that data source in the dashboard's **Data source** picker.

What the dashboard reads (the names `GET /metrics` serves):

| Metric | Labels | Panel |
|---|---|---|
| `bmesh_box_cpu_percent` | `box` | CPU |
| `bmesh_box_memory_used_bytes`, `bmesh_box_memory_total_bytes` | `box` | Memory used; Memory and disk, bytes |
| `bmesh_box_disk_used_bytes`, `bmesh_box_disk_total_bytes` | `box` | Disk used; Memory and disk, bytes |
| `bmesh_box_online` | `box` | Box online |
| `bmesh_t3_token_seconds_remaining` | `box` | T3 sign-in days remaining |
| `bmesh_nodes_active` | `role` | Active nodes; Active nodes by role |
| `bmesh_landings_total` | none | Landings in range; Landings per hour |
| `bmesh_routine_jobs_total` | `kind`, `status` | Routine jobs finished per hour; Routine jobs in flight |
| `bmesh_tokens_total` | `model`, `type` (`input`, `output`, `cache_read`) | Tokens per hour |
| `bmesh_cost_usd_total` | `model` | Estimated cost in range; Cost per day |

The counters are counted from rows still inside the hub's retention, so a retention prune reads as a counter reset, which `increase()` already handles. Landings carry no ok/refused split, and tokens no repo or role label: the hub doesn't export them. For those, query the database directly (B).

## B. Grafana only, reading `hub.db`

No scraper: Grafana's SQLite data source ([`frser-sqlite-datasource`](https://grafana.com/grafana/plugins/frser-sqlite-datasource/)) opens the hub's database read-only.

> **Run Grafana on the hub's own host, or read a snapshot.** `hub.db` runs in WAL mode, and every reader of a live WAL database shares the writer's `hub.db-shm` as memory mapped on one host. A reader on another kernel can't share it: that includes Grafana in Docker Desktop on macOS or Windows (its containers run in a VM that reaches your files through file sharing), a network mount, or another box. Such a reader can read torn pages or corrupt the live database even with `mode=ro`. So pick one:
>
> - **Live:** Grafana running natively on the hub's box, or in Docker on a Linux hub with the state directory bind-mounted (same kernel). Follow steps 1–3 below.
> - **Snapshot:** anywhere else, snapshot the database on the hub's box with SQLite's online backup, which is safe while the hub writes, and point Grafana at the copy opened `immutable=1`. For example, every five minutes from cron:
>
>   ```sh
>   sqlite3 "<state dir>/hub.db" ".backup '<snapshots>/hub-snapshot.tmp'" &&
>     mv "<snapshots>/hub-snapshot.tmp" "<snapshots>/hub-snapshot.db"
>   ```
>
>   The data source path is then `file:<snapshots>/hub-snapshot.db?immutable=1`, and `<snapshots>` can be mounted `:ro`. The copy has no WAL, so it needs no `-shm`; the `mv` swaps it in whole, so Grafana never reads half a copy.

1. Install the plugin: `grafana cli plugins install frser-sqlite-datasource` (or `GF_INSTALL_PLUGINS=frser-sqlite-datasource` in Docker).
2. Give Grafana the hub's state directory (the one holding `hub.db`), on the same host as the hub. The database runs in WAL mode, so SQLite needs to reach `hub.db-wal` and `hub.db-shm` beside it: mount the directory, not the file, and don't mount it `:ro`.
3. Add the data source with path `file:<state dir>/hub.db?mode=ro`. `mode=ro` keeps Grafana from writing; the hub stays the database's only writer.

Times in `hub.db` are unix seconds. Set each query's **Time formatted columns** to `time`. Example queries:

```sql
-- CPU % per box (time series)
SELECT at AS time, box, cpu_pct FROM box_metrics
WHERE at >= $__unixEpochFrom() ORDER BY at;

-- Memory and disk used % per box (time series)
SELECT at AS time, box,
       100.0 * mem_used_bytes / mem_total_bytes AS mem_pct,
       100.0 * disk_used_bytes / disk_total_bytes AS disk_pct
FROM box_metrics WHERE at >= $__unixEpochFrom() ORDER BY at;

-- Live nodes by state (table)
SELECT state, role, count(*) AS n FROM nodes
WHERE state NOT IN ('done', 'stopped') GROUP BY state, role;

-- Landings per day (time series)
SELECT (at / 86400) * 86400 AS time, count(*) AS landings FROM events
WHERE kind = 'landed' AND at >= $__unixEpochFrom() GROUP BY 1 ORDER BY 1;

-- Routine jobs by kind and status (table)
SELECT substr(queue, 9) AS kind, status, count(*) AS n,
       avg(finished_at - created_at) AS avg_seconds
FROM jobs WHERE queue LIKE 'routine.%' AND created_at >= $__unixEpochFrom()
GROUP BY kind, status;

-- Tokens and cost per day, by repo, model and role (time series)
SELECT (at / 86400) * 86400 AS time, repo, model, role,
       sum(input_tokens + output_tokens) AS tokens, sum(cost_usd) AS cost_usd
FROM usage WHERE at >= $__unixEpochFrom() GROUP BY 1, repo, model, role ORDER BY 1;
```

If the macros aren't available in your plugin version, replace `$__unixEpochFrom()` with `strftime('%s','now','-7 days')`.
