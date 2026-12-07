package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
)

// JobStatus is where a job stands.
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobOK        JobStatus = "ok"
	JobFail      JobStatus = "fail"
	JobCancelled JobStatus = "cancelled"
)

// Job is one unit of queued work: a routine run (queue routine.<kind>) or a
// box RPC (queue box.<name>).
type Job struct {
	ID          string
	Queue       string
	Repo        string
	CommitSHA   string
	TreeHash    string
	PayloadJSON string
	Requester   string
	Status      JobStatus
	ClaimedBy   string
	HeartbeatAt time.Time
	Output      string
	ResultKey   string
	CreatedAt   time.Time
	FinishedAt  time.Time
	// DeclinedJSON is the JSON list of workers that handed the job back
	// (UnclaimJob); the queue never offers it to them again.
	DeclinedJSON string
}

const jobCols = `id, queue, repo, commit_sha, tree_hash, payload_json, requester, status, claimed_by,
	heartbeat_at, output, result_key, created_at, finished_at, declined_json`

func scanJob(r scanner) (Job, error) {
	var j Job
	var hb, fin sql.NullInt64
	var created int64
	err := r.Scan(&j.ID, &j.Queue, &j.Repo, &j.CommitSHA, &j.TreeHash, &j.PayloadJSON, &j.Requester, &j.Status, &j.ClaimedBy,
		&hb, &j.Output, &j.ResultKey, &created, &fin, &j.DeclinedJSON)
	j.HeartbeatAt, j.CreatedAt, j.FinishedAt = fromNull(hb), fromUnix(created), fromNull(fin)
	return j, err
}

// EnqueueJob queues j (a random ID when unset) and returns it as stored,
// appending evs in the same transaction.
func (s *Store) EnqueueJob(ctx context.Context, j Job, evs ...Event) (Job, error) {
	if j.Queue == "" || j.Requester == "" {
		return Job{}, fmt.Errorf("enqueue job: queue and requester are required: %w", ErrInvalid)
	}
	if j.ID == "" {
		j.ID = NewID()
	}
	j.Status, j.CreatedAt, j.PayloadJSON, j.DeclinedJSON = JobQueued, s.now(), or(j.PayloadJSON, "{}"), "[]"
	j.ClaimedBy, j.HeartbeatAt, j.Output, j.ResultKey, j.FinishedAt = "", time.Time{}, "", "", time.Time{}
	err := s.write(ctx, func(tx *sql.Tx) error {
		n, err := affected(tx.ExecContext(ctx, `INSERT INTO jobs(id, queue, repo, commit_sha, tree_hash, payload_json, requester, status, created_at)
			VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
			j.ID, j.Queue, j.Repo, j.CommitSHA, j.TreeHash, j.PayloadJSON, j.Requester, j.Status, j.CreatedAt.Unix()))
		if err == nil && n == 0 {
			err = fmt.Errorf("job %s: %w", j.ID, ErrExists)
		}
		if err != nil {
			return err
		}
		return insertEvents(ctx, tx, j.CreatedAt, evs)
	})
	return j, err
}

func (s *Store) GetJob(ctx context.Context, id string) (Job, error) {
	return one(ctx, s.r, scanJob, "job "+id, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id)
}

// JobFilter narrows ListJobs; zero fields match everything. Limit <= 0 is 1000.
type JobFilter struct {
	Queue, Repo string
	Statuses    []JobStatus
	Limit       int
}

// ListJobs is the matching jobs, newest first.
func (s *Store) ListJobs(ctx context.Context, f JobFilter) ([]Job, error) {
	var where []string
	var args []any
	if f.Queue != "" {
		where, args = append(where, "queue = ?"), append(args, f.Queue)
	}
	if f.Repo != "" {
		where, args = append(where, "repo = ?"), append(args, f.Repo)
	}
	if len(f.Statuses) > 0 {
		c, a := in("status", f.Statuses)
		where, args = append(where, c), append(args, a...)
	}
	q := `SELECT ` + jobCols + ` FROM jobs`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	if f.Limit <= 0 {
		f.Limit = 1000
	}
	return list(ctx, s.r, scanJob, q+` ORDER BY created_at DESC, rowid DESC LIMIT ?`, append(args, f.Limit)...)
}

// ClaimJob hands worker the oldest job on queue that is queued, or running
// with no heartbeat for staleAfter (its worker presumed dead; staleAfter <= 0
// never reclaims), and that worker never handed back. ok is false when there
// is none.
func (s *Store) ClaimJob(ctx context.Context, queue, worker string, staleAfter time.Duration) (j Job, ok bool, err error) {
	if worker == "" {
		return Job{}, false, fmt.Errorf("claim job: empty worker: %w", ErrInvalid)
	}
	now := s.now().Unix()
	stale := `0`
	args := []any{worker, now, queue}
	if staleAfter > 0 {
		stale = `status = 'running' AND heartbeat_at <= ?`
		args = append(args, now-seconds(staleAfter))
	}
	j, err = scanJob(s.w.QueryRowContext(ctx, `UPDATE jobs SET status = 'running', claimed_by = ?, heartbeat_at = ?
		WHERE id = (SELECT id FROM jobs WHERE queue = ? AND (status = 'queued' OR (`+stale+`))
			AND NOT EXISTS (SELECT 1 FROM json_each(jobs.declined_json) WHERE value = ?)
			ORDER BY created_at, rowid LIMIT 1)
		RETURNING `+jobCols, append(args, worker)...))
	if isNoRows(err) {
		return Job{}, false, nil
	}
	return j, err == nil, err
}

// ClaimJobID claims one specific job id on queue if it is queued or stale
// running and worker never handed it back. ok is false otherwise.
func (s *Store) ClaimJobID(ctx context.Context, queue, id, worker string, staleAfter time.Duration) (j Job, ok bool, err error) {
	if worker == "" || id == "" {
		return Job{}, false, fmt.Errorf("claim job: worker and id are required: %w", ErrInvalid)
	}
	now := s.now().Unix()
	stale := `0`
	args := []any{worker, now, id, queue}
	if staleAfter > 0 {
		stale = `status = 'running' AND heartbeat_at <= ?`
		args = append(args, now-seconds(staleAfter))
	}
	j, err = scanJob(s.w.QueryRowContext(ctx, `UPDATE jobs SET status = 'running', claimed_by = ?, heartbeat_at = ?
		WHERE id = ? AND queue = ? AND (status = 'queued' OR (`+stale+`))
			AND NOT EXISTS (SELECT 1 FROM json_each(jobs.declined_json) WHERE value = ?)
		RETURNING `+jobCols, append(args, worker)...))
	if isNoRows(err) {
		return Job{}, false, nil
	}
	return j, err == nil, err
}

// HeartbeatJob keeps worker's claim on job id alive. ErrNotHolder means the
// job is no longer running under worker (reclaimed, cancelled or finished).
func (s *Store) HeartbeatJob(ctx context.Context, id, worker string) error {
	return s.runningJob(ctx, id, worker, `heartbeat_at = ?`, s.now().Unix())
}

// CompleteJob finishes worker's running job id as ok or fail.
func (s *Store) CompleteJob(ctx context.Context, id, worker string, status JobStatus, output, resultKey string) error {
	if status != JobOK && status != JobFail {
		return fmt.Errorf("complete job %s: status %q: %w", id, status, ErrInvalid)
	}
	return s.runningJob(ctx, id, worker, `status = ?, output = ?, result_key = ?, finished_at = ?`, status, output, resultKey, s.now().Unix())
}

// UnclaimJob hands worker's running job id back to its queue, queued and
// unclaimed, and never offers it to worker again: a box that cannot run it
// (another OS, no checkout of its repo) passes it to one that can, without
// failing it. why stays the job's output until a worker finishes it.
// ErrNotHolder means the job is no longer running under worker.
func (s *Store) UnclaimJob(ctx context.Context, id, worker, why string) (Job, error) {
	j, err := scanJob(s.w.QueryRowContext(ctx, `UPDATE jobs SET status = 'queued', claimed_by = '', heartbeat_at = NULL, output = ?,
		declined_json = json_insert(declined_json, '$[#]', ?)
		WHERE id = ? AND status = 'running' AND claimed_by = ?
		RETURNING `+jobCols, why, worker, id, worker))
	if !isNoRows(err) {
		return j, err
	}
	if _, err := s.GetJob(ctx, id); err != nil {
		return Job{}, err
	}
	return Job{}, fmt.Errorf("job %s: not running under %s: %w", id, worker, ErrNotHolder)
}

func (s *Store) runningJob(ctx context.Context, id, worker, set string, args ...any) error {
	n, err := affected(s.w.ExecContext(ctx, `UPDATE jobs SET `+set+` WHERE id = ? AND status = 'running' AND claimed_by = ?`,
		append(args, id, worker)...))
	if err != nil || n > 0 {
		return err
	}
	if _, err := s.GetJob(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("job %s: not running under %s: %w", id, worker, ErrNotHolder)
}

// CancelJob cancels a queued or running job; cancelling it again is a no-op,
// and a finished job is ErrConflict.
func (s *Store) CancelJob(ctx context.Context, id string) error {
	n, err := affected(s.w.ExecContext(ctx, `UPDATE jobs SET status = 'cancelled', finished_at = ?
		WHERE id = ? AND status IN ('queued', 'running')`, s.now().Unix(), id))
	if err != nil || n > 0 {
		return err
	}
	j, err := s.GetJob(ctx, id)
	if err != nil || j.Status == JobCancelled {
		return err
	}
	return fmt.Errorf("job %s is %s: %w", id, j.Status, ErrConflict)
}

// Result is a content-addressed check outcome.
type Result struct {
	Key        string // ResultKey(kind, tree_hash, args_hash)
	Kind       string
	Repo       string
	TreeHash   string
	PatchID    string
	Model      string
	OK         bool
	Output     string
	RecordedBy string
	RecordedAt time.Time
}

// ResultKey is a result's primary key.
func ResultKey(kind, treeHash, argsHash string) string {
	return kind + ":" + treeHash + ":" + argsHash
}

const resultCols = `key, kind, repo, tree_hash, patch_id, model, ok, output, recorded_by, recorded_at`

func scanResult(r scanner) (Result, error) {
	var x Result
	var ok int
	var at int64
	err := r.Scan(&x.Key, &x.Kind, &x.Repo, &x.TreeHash, &x.PatchID, &x.Model, &ok, &x.Output, &x.RecordedBy, &at)
	x.OK, x.RecordedAt = ok != 0, fromUnix(at)
	return x, err
}

// TrustedRecorder is whether a result's recorder is a box daemon or the
// operator, whose results a session's may never replace and the only ones
// a landing or a done counts.
func TrustedRecorder(by string) bool { return by == "operator" || strings.HasPrefix(by, "box:") }

// PutResult records r at now, replacing any result under the same key,
// except that a result a box or the operator recorded is never replaced by
// anyone else's: that is auth.ErrForbidden.
func (s *Store) PutResult(ctx context.Context, r Result) error {
	if r.Key == "" || r.Kind == "" || r.TreeHash == "" || r.RecordedBy == "" {
		return fmt.Errorf("put result: key, kind, tree hash and recorder are required: %w", ErrInvalid)
	}
	n, err := affected(s.w.ExecContext(ctx, `INSERT INTO results(`+resultCols+`) VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET kind=excluded.kind, repo=excluded.repo, tree_hash=excluded.tree_hash, patch_id=excluded.patch_id,
			model=excluded.model, ok=excluded.ok, output=excluded.output, recorded_by=excluded.recorded_by, recorded_at=excluded.recorded_at
		WHERE ? OR NOT (results.recorded_by = 'operator' OR results.recorded_by LIKE 'box:%')`,
		r.Key, r.Kind, r.Repo, r.TreeHash, r.PatchID, r.Model, boolInt(r.OK), r.Output, r.RecordedBy, s.now().Unix(), TrustedRecorder(r.RecordedBy)))
	if err == nil && n == 0 {
		err = fmt.Errorf("result %s was recorded by a box or the operator; %s may not replace it: %w", r.Key, r.RecordedBy, auth.ErrForbidden)
	}
	return err
}

// FindResult is the result for (kind, treeHash, argsHash); ok false when none.
func (s *Store) FindResult(ctx context.Context, kind, treeHash, argsHash string) (Result, bool, error) {
	return found(one(ctx, s.r, scanResult, "result", `SELECT `+resultCols+` FROM results WHERE key = ?`, ResultKey(kind, treeHash, argsHash)))
}

// FindResultByPatch is the newest kind result for repo with this patch id and
// model that a box or the operator recorded (TrustedRecorder) with no args
// (its key ends in ":"), so a rebase that keeps the diff keeps its review and
// neither a session's nor an args-ed run ever stands in.
func (s *Store) FindResultByPatch(ctx context.Context, kind, repo, patchID, model string) (Result, bool, error) {
	if patchID == "" {
		return Result{}, false, nil
	}
	return found(one(ctx, s.r, scanResult, "result", `SELECT `+resultCols+` FROM results
		WHERE kind = ? AND repo = ? AND patch_id = ? AND model = ? AND key LIKE '%:' AND (recorded_by = 'operator' OR recorded_by LIKE 'box:%')
		ORDER BY recorded_at DESC, rowid DESC LIMIT 1`, kind, repo, patchID, model))
}

// found turns ErrNotFound into ok false.
func found[T any](v T, err error) (T, bool, error) {
	if err != nil {
		if isNotFound(err) {
			return v, false, nil
		}
		return v, false, err
	}
	return v, true, nil
}
