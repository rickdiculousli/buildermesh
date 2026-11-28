package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// Feedback is one issue a build family's nodes raised. A zero DrainedAt means
// pending.
type Feedback struct {
	Seq       int64
	Family    string
	Repo      string
	FromNode  string
	SpecID    int
	CommitSHA string
	Location  string
	FixedSHA  string
	Text      string
	CreatedAt time.Time
	DrainedAt time.Time
}

const feedbackCols = `seq, family, repo, from_node, spec_id, commit_sha, location, fixed_sha, text, created_at, drained_at`

func scanFeedback(r scanner) (Feedback, error) {
	var f Feedback
	var spec, drained sql.NullInt64
	var created int64
	err := r.Scan(&f.Seq, &f.Family, &f.Repo, &f.FromNode, &spec, &f.CommitSHA, &f.Location, &f.FixedSHA, &f.Text, &created, &drained)
	f.SpecID, f.CreatedAt, f.DrainedAt = int(spec.Int64), fromUnix(created), fromNull(drained)
	return f, err
}

// AddFeedback records f as pending and returns its seq.
func (s *Store) AddFeedback(ctx context.Context, f Feedback) (int64, error) {
	if f.Family == "" || f.Repo == "" || f.FromNode == "" || f.Text == "" {
		return 0, fmt.Errorf("add feedback: family, repo, from node and text are required: %w", ErrInvalid)
	}
	res, err := s.w.ExecContext(ctx, `INSERT INTO feedback(family, repo, from_node, spec_id, commit_sha, location, fixed_sha, text, created_at)
		VALUES(?,?,?,?,?,?,?,?,?)`, f.Family, f.Repo, f.FromNode, nullInt(f.SpecID), f.CommitSHA, f.Location, f.FixedSHA, f.Text, s.now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListFeedback is family's feedback in order, only pending when pendingOnly.
func (s *Store) ListFeedback(ctx context.Context, family string, pendingOnly bool) ([]Feedback, error) {
	q := `SELECT ` + feedbackCols + ` FROM feedback WHERE family = ?`
	if pendingOnly {
		q += ` AND drained_at IS NULL`
	}
	return list(ctx, s.r, scanFeedback, q+` ORDER BY seq`, family)
}

// DrainFeedback marks every pending feedback of family drained and returns
// those rows in order; a second drain returns only what arrived since.
func (s *Store) DrainFeedback(ctx context.Context, family string) ([]Feedback, error) {
	out, err := list(ctx, s.w, scanFeedback, `UPDATE feedback SET drained_at = ? WHERE family = ? AND drained_at IS NULL
		RETURNING `+feedbackCols, s.now().Unix(), family)
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, err
}

// Step is one checked-off step of a spec's build.
type Step struct {
	Repo    string
	SpecID  int
	StepNum int
	Note    string
	DoneAt  time.Time
	DoneBy  string
}

// MarkStep records step done now; marking it again updates the note and who
// but keeps when it was first done.
func (s *Store) MarkStep(ctx context.Context, st Step) error {
	if st.Repo == "" || st.SpecID < 1 || st.StepNum < 1 || st.DoneBy == "" {
		return fmt.Errorf("mark step: repo, spec id, step and doer are required: %w", ErrInvalid)
	}
	_, err := s.w.ExecContext(ctx, `INSERT INTO steps(repo, spec_id, step_num, note, done_at, done_by) VALUES(?,?,?,?,?,?)
		ON CONFLICT(repo, spec_id, step_num) DO UPDATE SET note = excluded.note, done_by = excluded.done_by`,
		st.Repo, st.SpecID, st.StepNum, st.Note, s.now().Unix(), st.DoneBy)
	return err
}

// ListSteps is the done steps of repo's spec, in step order.
func (s *Store) ListSteps(ctx context.Context, repo string, specID int) ([]Step, error) {
	return list(ctx, s.r, func(r scanner) (Step, error) {
		var st Step
		var at int64
		err := r.Scan(&st.Repo, &st.SpecID, &st.StepNum, &st.Note, &at, &st.DoneBy)
		st.DoneAt = fromUnix(at)
		return st, err
	}, `SELECT repo, spec_id, step_num, note, done_at, done_by FROM steps WHERE repo = ? AND spec_id = ? ORDER BY step_num`, repo, specID)
}
