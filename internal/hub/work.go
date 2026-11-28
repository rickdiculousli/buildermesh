package hub

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// asSelf is the caller's actor for a field the caller may fill only with
// itself: empty becomes p.Actor(), anything else is refused.
func asSelf(p auth.Principal, field, got string) (string, error) {
	if got != "" && got != p.Actor() {
		return "", forbidden("%s may not write %s %q", p.Actor(), field, got)
	}
	return p.Actor(), nil
}

// checkQueue: routine.<kind> takes jobs from anyone; box.<name> (remote
// commands on a box) only from a box daemon or the operator.
func checkQueue(p auth.Principal, queue string) error {
	switch {
	case strings.HasPrefix(queue, "routine.") && len(queue) > len("routine."):
		return nil
	case strings.HasPrefix(queue, "box.") && len(queue) > len("box."):
		if p.Kind == auth.KindNode {
			return forbidden("node %s may not queue box commands", p.NodePath)
		}
		return nil
	}
	return badRequest("queue %q, want routine.<kind> or box.<name>", queue)
}

func (s *Server) enqueue(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var j store.Job
	if err := decode(r, &j); err != nil {
		return err
	}
	var err error
	if j.Requester, err = asSelf(p, "requester", j.Requester); err != nil {
		return err
	}
	if err := checkQueue(p, j.Queue); err != nil {
		return err
	}
	if j, err = s.st.EnqueueJob(r.Context(), j); err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "job.queued", "", map[string]any{"id": j.ID, "queue": j.Queue, "repo": j.Repo}); err != nil {
		return err
	}
	return ok(w, j)
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	q := r.URL.Query()
	limit, err := queryInt(r, "limit")
	if err != nil {
		return err
	}
	f := store.JobFilter{Queue: q.Get("queue"), Repo: q.Get("repo"), Limit: int(limit)}
	for _, st := range q["status"] {
		f.Statuses = append(f.Statuses, store.JobStatus(st))
	}
	jobs, err := s.st.ListJobs(r.Context(), f)
	if err != nil {
		return err
	}
	return ok(w, jobs)
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	j, err := s.st.GetJob(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return ok(w, j)
}

// claim hands the caller the next job on a queue: a routine queue to any box
// daemon, box.<name> only to that box. Nodes never work queues. 204 when
// the queue is empty.
func (s *Server) claim(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req ClaimRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if err := checkQueue(p, req.Queue); err != nil {
		return err
	}
	if p.Kind == auth.KindNode {
		return forbidden("node %s may not claim jobs", p.NodePath)
	}
	if name, isBox := strings.CutPrefix(req.Queue, "box."); isBox && !isBoxOrOperatorOn(p, name) {
		return forbidden("%s may not work box %s's queue", p.Actor(), name)
	}
	j, found, err := s.st.ClaimJob(r.Context(), req.Queue, p.Actor(), time.Duration(req.StaleAfterSeconds)*time.Second)
	if err != nil {
		return err
	}
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return ok(w, j)
}

func (s *Server) jobHeartbeat(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := s.st.HeartbeatJob(r.Context(), r.PathValue("id"), p.Actor()); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req CompleteRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	id := r.PathValue("id")
	if err := s.st.CompleteJob(r.Context(), id, p.Actor(), req.Status, req.Output, req.ResultKey); err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "job.finished", "", map[string]any{"id": id, "status": req.Status, "result_key": req.ResultKey}); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

// cancel: the operator or a box cancels any job, a node only its own.
func (s *Server) cancel(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	j, err := s.st.GetJob(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if p.Kind == auth.KindNode && j.Requester != p.Actor() {
		return forbidden("node %s may not cancel job %s of %s", p.NodePath, j.ID, j.Requester)
	}
	if err := s.st.CancelJob(r.Context(), j.ID); err != nil {
		return err
	}
	if j.Status != store.JobCancelled {
		if err := s.emit(r.Context(), p.Actor(), "job.cancelled", "", map[string]any{"id": j.ID, "queue": j.Queue}); err != nil {
			return err
		}
	}
	return ok(w, struct{}{})
}

// findResult is GET /v1/results?kind=&tree=&args= (by key), or
// ?kind=&repo=&patch=&model= (newest by patch id); 404 when none.
func (s *Server) findResult(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	q := r.URL.Query()
	var res store.Result
	var found bool
	var err error
	if q.Has("patch") {
		res, found, err = s.st.FindResultByPatch(r.Context(), q.Get("kind"), q.Get("repo"), q.Get("patch"), q.Get("model"))
	} else {
		res, found, err = s.st.FindResult(r.Context(), q.Get("kind"), q.Get("tree"), q.Get("args"))
	}
	if err != nil {
		return err
	}
	if !found {
		return notFound("no such result")
	}
	return ok(w, res)
}

// putResult records a result under the caller's own name, so a lander can
// tell a box's routine result from one a session wrote.
func (s *Server) putResult(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var res store.Result
	if err := decode(r, &res); err != nil {
		return err
	}
	var err error
	if res.RecordedBy, err = asSelf(p, "recorded_by", res.RecordedBy); err != nil {
		return err
	}
	if err := s.st.PutResult(r.Context(), res); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

func (s *Server) getLease(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	l, found, err := s.st.GetLease(r.Context(), r.PathValue("slot"))
	if err != nil {
		return err
	}
	if !found {
		return notFound("lease %s is free", r.PathValue("slot"))
	}
	return ok(w, l)
}

// lease is POST /v1/leases/{slot}/acquire|renew|release, held by the
// caller's own actor. A held slot is 409 lease_held.
func (s *Server) lease(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req LeaseRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	slot, ttl := r.PathValue("slot"), time.Duration(req.TTLSeconds)*time.Second
	var l store.Lease
	var err error
	switch r.PathValue("op") {
	case "acquire":
		l, err = s.st.AcquireLease(r.Context(), slot, p.Actor(), ttl)
	case "renew":
		l, err = s.st.RenewLease(r.Context(), slot, p.Actor(), ttl)
	case "release":
		if err := s.st.ReleaseLease(r.Context(), slot, p.Actor()); err != nil {
			return err
		}
		return ok(w, struct{}{})
	default:
		return notFound("lease op %q", r.PathValue("op"))
	}
	if err != nil {
		return err
	}
	return ok(w, l)
}

func (s *Server) listApprovals(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	q := r.URL.Query()
	as, err := s.st.ListApprovals(r.Context(), q.Get("box"), store.ApprovalStatus(q.Get("status")))
	if err != nil {
		return err
	}
	return ok(w, as)
}

// createApproval files an approval a box raises for itself (a secure box's
// level); repo_edit approvals come only from a repo edit.
func (s *Server) createApproval(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var a store.Approval
	if err := decode(r, &a); err != nil {
		return err
	}
	if p.Kind == auth.KindNode {
		return forbidden("node %s may not write approvals", p.NodePath)
	}
	if a.Box == "" {
		a.Box = p.Box
	}
	if !isBoxOrOperatorOn(p, a.Box) {
		return forbidden("%s may not raise an approval for box %s", p.Actor(), a.Box)
	}
	if a.Kind == "repo_edit" {
		return forbidden("repo_edit approvals are raised by editing the repo")
	}
	a, err := s.st.CreateApproval(r.Context(), a)
	if err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "approval.created", "", map[string]any{"id": a.ID, "box": a.Box, "kind": a.Kind, "target": a.Target}); err != nil {
		return err
	}
	return ok(w, a)
}

// resolve settles an approval; an approved repo_edit is applied first, so a
// retry after a failure applies it again and then settles it.
func (s *Server) resolve(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req ResolveRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	a, err := s.st.GetApproval(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := auth.CanResolveApproval(p, a.Box); err != nil {
		return err
	}
	if a.Status != store.ApprovalPending {
		// Same status again is a no-op; another is a conflict.
		if err := s.st.ResolveApproval(r.Context(), a.ID, req.Status); err != nil {
			return err
		}
		return ok(w, struct{}{})
	}
	if a.Kind == "repo_edit" && req.Status == store.ApprovalApproved {
		if err := auth.CanManageRepos(p); err != nil {
			return err
		}
		var e RepoEdit
		if err := json.Unmarshal([]byte(a.PayloadJSON), &e); err != nil || e.Name != a.Target {
			return badRequest("approval %s carries no valid repo edit", a.ID)
		}
		if err := s.applyRepoEdit(r.Context(), p.Actor(), e); err != nil {
			return err
		}
	}
	if err := s.st.ResolveApproval(r.Context(), a.ID, req.Status); err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "approval.resolved", "", map[string]any{"id": a.ID, "box": a.Box, "kind": a.Kind, "status": req.Status}); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

func (s *Server) listFeedback(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	fs, err := s.st.ListFeedback(r.Context(), r.URL.Query().Get("family"), queryBool(r, "pending"))
	if err != nil {
		return err
	}
	return ok(w, fs)
}

func (s *Server) addFeedback(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var f store.Feedback
	if err := decode(r, &f); err != nil {
		return err
	}
	var err error
	if f.FromNode, err = asSelf(p, "from_node", f.FromNode); err != nil {
		return err
	}
	seq, err := s.st.AddFeedback(r.Context(), f)
	if err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "feedback.added", "", map[string]any{"seq": seq, "family": f.Family, "repo": f.Repo}); err != nil {
		return err
	}
	f.Seq = seq
	return ok(w, f)
}

func (s *Server) drain(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req DrainRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Family == "" {
		return badRequest("drain needs a family")
	}
	fs, err := s.st.DrainFeedback(r.Context(), req.Family)
	if err != nil {
		return err
	}
	return ok(w, fs)
}

func (s *Server) listSteps(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	spec, err := strconv.Atoi(r.URL.Query().Get("spec"))
	if err != nil {
		return badRequest("spec=<id> is required")
	}
	steps, err := s.st.ListSteps(r.Context(), r.URL.Query().Get("repo"), spec)
	if err != nil {
		return err
	}
	return ok(w, steps)
}

func (s *Server) markStep(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var st store.Step
	if err := decode(r, &st); err != nil {
		return err
	}
	var err error
	if st.DoneBy, err = asSelf(p, "done_by", st.DoneBy); err != nil {
		return err
	}
	if err := s.st.MarkStep(r.Context(), st); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

func (s *Server) listUsage(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	since, err := queryInt(r, "since")
	if err != nil {
		return err
	}
	us, err := s.st.ListUsage(r.Context(), time.Unix(since, 0))
	if err != nil {
		return err
	}
	return ok(w, us)
}

// addUsage records a usage row for the caller's own box, and for a node its
// own path and role.
func (s *Server) addUsage(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var u store.Usage
	if err := decode(r, &u); err != nil {
		return err
	}
	if u.Box != "" && u.Box != p.Box {
		return forbidden("%s may not record usage for box %s", p.Actor(), u.Box)
	}
	u.Box = p.Box
	if p.Kind == auth.KindNode {
		if u.NodePath != "" && u.NodePath != p.NodePath {
			return forbidden("node %s may not record usage for %s", p.NodePath, u.NodePath)
		}
		u.NodePath, u.Role = p.NodePath, p.NodeRole
	}
	u.ID = 0
	id, err := s.st.AddUsage(r.Context(), u)
	if err != nil {
		return err
	}
	u.ID = id
	return ok(w, u)
}
