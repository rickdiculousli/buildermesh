package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// migrations are applied in order, each once, each in its own transaction,
// and recorded in schema_migrations. Append; never edit a shipped one.
var migrations = []struct {
	version int
	sql     string
}{
	{1, schemaV1},
	{2, schemaV2},
	{3, schemaV3},
	{4, schemaV4},
}

func migrate(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	var have sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&have); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	if latest := migrations[len(migrations)-1].version; have.Int64 > int64(latest) {
		return fmt.Errorf("store: database schema v%d is newer than this binary's v%d", have.Int64, latest)
	}
	for _, m := range migrations {
		if int64(m.version) <= have.Int64 {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		// Re-checked under the write lock: another process may have just applied it.
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = ?`, m.version).Scan(&n); err != nil || n > 0 {
			tx.Rollback()
			if err != nil {
				return fmt.Errorf("store: migration %d: %w", m.version, err)
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, m.version, time.Now().Unix()); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: migration %d: %w", m.version, err)
		}
	}
	return nil
}

const schemaV1 = `
CREATE TABLE boxes (
	name TEXT PRIMARY KEY,
	pubkey BLOB NOT NULL,
	role TEXT NOT NULL,
	os TEXT NOT NULL,
	version TEXT NOT NULL,
	online INTEGER NOT NULL,
	last_seen INTEGER NOT NULL,
	t3_expires_at INTEGER,
	notes TEXT NOT NULL DEFAULT '',
	repos_json TEXT NOT NULL
);

CREATE TABLE repos (
	name TEXT PRIMARY KEY,
	path TEXT NOT NULL,
	mode TEXT NOT NULL,
	remote TEXT NOT NULL DEFAULT '',
	host TEXT NOT NULL DEFAULT '',
	ux_host TEXT NOT NULL DEFAULT '',
	pin TEXT NOT NULL DEFAULT '',
	auto_clone INTEGER NOT NULL DEFAULT 0,
	verify_json TEXT NOT NULL DEFAULT '[]',
	surfaces_json TEXT NOT NULL DEFAULT '[]',
	routines_json TEXT NOT NULL DEFAULT '["verify","review"]',
	code_json TEXT NOT NULL DEFAULT '[]',
	plugins_json TEXT NOT NULL DEFAULT '[]',
	setup_cmd TEXT NOT NULL DEFAULT '',
	setup_inputs_json TEXT NOT NULL DEFAULT '[]',
	setup_timeout TEXT NOT NULL DEFAULT '10m',
	next_spec_id INTEGER NOT NULL DEFAULT 1,
	updated_at INTEGER NOT NULL
);

CREATE TABLE nodes (
	path TEXT PRIMARY KEY,
	role TEXT NOT NULL,
	parent TEXT NOT NULL DEFAULT '',
	family TEXT NOT NULL DEFAULT '',
	repo TEXT NOT NULL DEFAULT '',
	spec_id INTEGER,
	host TEXT NOT NULL,
	branch TEXT NOT NULL DEFAULT '',
	runner_kind TEXT NOT NULL DEFAULT '',
	runner_thread TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	state_text TEXT NOT NULL DEFAULT '',
	state_at INTEGER NOT NULL,
	hold_gate TEXT NOT NULL DEFAULT '',
	hold_text TEXT NOT NULL DEFAULT '',
	ready_phase TEXT NOT NULL DEFAULT '',
	ready_text TEXT NOT NULL DEFAULT '',
	settled_at INTEGER,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX nodes_repo ON nodes(repo);
CREATE INDEX nodes_parent ON nodes(parent);

CREATE TABLE events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	at INTEGER NOT NULL,
	from_actor TEXT NOT NULL,
	to_actor TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	text TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL DEFAULT '{}',
	idempotency_key TEXT UNIQUE
);
CREATE INDEX events_from_actor ON events(from_actor, seq);
CREATE INDEX events_at ON events(at);

CREATE TABLE inbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	to_path TEXT NOT NULL,
	from_actor TEXT NOT NULL,
	kind TEXT NOT NULL,
	body TEXT NOT NULL,
	meta_json TEXT NOT NULL DEFAULT '{}',
	created_at INTEGER NOT NULL,
	read_at INTEGER,
	idempotency_key TEXT UNIQUE
);
CREATE INDEX inbox_to_read ON inbox(to_path, read_at);
CREATE INDEX inbox_created ON inbox(created_at);

CREATE TABLE jobs (
	id TEXT PRIMARY KEY,
	queue TEXT NOT NULL,
	repo TEXT NOT NULL DEFAULT '',
	commit_sha TEXT NOT NULL DEFAULT '',
	tree_hash TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL,
	requester TEXT NOT NULL,
	status TEXT NOT NULL,
	claimed_by TEXT NOT NULL DEFAULT '',
	heartbeat_at INTEGER,
	output TEXT NOT NULL DEFAULT '',
	result_key TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	finished_at INTEGER
);
CREATE INDEX jobs_queue_status ON jobs(queue, status, created_at);
CREATE INDEX jobs_finished ON jobs(finished_at);

CREATE TABLE results (
	key TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	repo TEXT NOT NULL,
	tree_hash TEXT NOT NULL,
	patch_id TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	ok INTEGER NOT NULL,
	output TEXT NOT NULL DEFAULT '',
	recorded_by TEXT NOT NULL,
	recorded_at INTEGER NOT NULL
);
CREATE INDEX results_kind_tree ON results(kind, tree_hash);
CREATE INDEX results_kind_patch ON results(kind, repo, patch_id);
CREATE INDEX results_recorded ON results(recorded_at);

CREATE TABLE leases (
	slot TEXT PRIMARY KEY,
	holder TEXT NOT NULL,
	expires_at INTEGER NOT NULL
);

CREATE TABLE approvals (
	id TEXT PRIMARY KEY,
	box TEXT NOT NULL,
	kind TEXT NOT NULL,
	target TEXT NOT NULL,
	summary TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	status TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	resolved_at INTEGER
);
CREATE INDEX approvals_box_status ON approvals(box, status);

CREATE TABLE feedback (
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
);
CREATE INDEX feedback_family_drained ON feedback(family, drained_at);

CREATE TABLE steps (
	repo TEXT NOT NULL,
	spec_id INTEGER NOT NULL,
	step_num INTEGER NOT NULL,
	note TEXT NOT NULL DEFAULT '',
	done_at INTEGER NOT NULL,
	done_by TEXT NOT NULL,
	PRIMARY KEY (repo, spec_id, step_num)
);

CREATE TABLE usage (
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
);
CREATE INDEX usage_at ON usage(at);

CREATE TABLE box_metrics (
	at INTEGER NOT NULL,
	box TEXT NOT NULL,
	cpu_pct REAL NOT NULL,
	mem_used_bytes INTEGER NOT NULL,
	mem_total_bytes INTEGER NOT NULL,
	disk_used_bytes INTEGER NOT NULL,
	disk_total_bytes INTEGER NOT NULL,
	PRIMARY KEY (box, at)
);
CREATE INDEX box_metrics_at ON box_metrics(at);
`

// schemaV2 gives each box an optional approval key, the human's, apart from
// its daemon's; and indexes events by kind for the landing counter.
const schemaV2 = `
ALTER TABLE boxes ADD COLUMN approval_pubkey BLOB;
CREATE INDEX events_kind ON events(kind, seq);
`

// schemaV3 keeps, per job, the workers that handed it back as one they
// cannot run, so the queue never offers it to them again.
const schemaV3 = `
ALTER TABLE jobs ADD COLUMN declined_json TEXT NOT NULL DEFAULT '[]';
`

// schemaV4 keeps, per approval, the approval key's signature of what an
// approved level approval moves to, which a secure box checks itself.
const schemaV4 = `
ALTER TABLE approvals ADD COLUMN sig TEXT NOT NULL DEFAULT '';
`
