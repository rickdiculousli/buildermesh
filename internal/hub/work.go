package hub

import (
	"context"
	"crypto/ed25519"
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
// commands on a box) and build.<name> (queued spec builds waiting on slots
// or lower specs on that box) from that box's own daemon, the admin box or
// the operator.
func checkQueue(p auth.Principal, queue string) error {
	switch {
	case strings.HasPrefix(queue, "routine.") && len(queue) > len("routine."):
		return nil
	case strings.HasPrefix(queue, "box.") && len(queue) > len("box."):
		switch {
		case p.Kind == auth.KindNode:
			return forbidden("node %s may not queue box commands", p.NodePath)
		case p.Kind == auth.KindBox && p.BoxRole != auth.BoxAdmin && queue != "box."+p.Box:
			return forbidden("box %s may not queue commands for %s", p.Box, queue)
		}
		return nil
	case strings.HasPrefix(queue, "build.") && len(queue) > len("build."):
		switch {
		case p.Kind == auth.KindNode:
			return forbidden("node %s may not queue builds", p.NodePath)
		case p.Kind == auth.KindBox && p.BoxRole != auth.BoxAdmin && queue != "build."+p.Box:
			return forbidden("box %s may not queue commands for %s", p.Box, queue)
		}
		return nil
	}
	return badRequest("queue %q, want routine.<kind>, box.<name> or build.<name>", queue)
}

// checkEnqueue allows everything checkQueue allows, plus a live fixer node
// queuing a non-forced build (with no operator context) for its own repo
// under its own family on its own box.
func (s *Server) checkEnqueue(ctx context.Context, p auth.Principal, j store.Job) error {
	if p.Kind == auth.KindNode && p.NodeRole == auth.RoleFixer && j.Queue == "box."+p.Box {
		n, err := s.st.GetNode(ctx, p.NodePath)
		if err != nil {
			return err
		}
		if n.Host != p.Box || n.State == store.Done || n.State == store.Stopped || n.State == store.Blocked {
			return forbidden("fixer %s is %s on %s and may not queue builds", p.NodePath, n.State, n.Host)
		}
		var req struct {
			Op     string
			Repo   string
			Family string
			Args   json.RawMessage
		}
		if err := json.Unmarshal([]byte(j.PayloadJSON), &req); err != nil {
			return badRequest("box command payload: %v", err)
		}
		var args struct {
			Family  string
			Context string
			Force   bool
		}
		if len(req.Args) > 0 {
			if err := json.Unmarshal(req.Args, &args); err != nil {
				return badRequest("box command args: %v", err)
			}
		}
		fam := req.Family
		if args.Family != "" {
			if fam != "" && fam != args.Family {
				return forbidden("fixer %s: mismatched family in build request", p.NodePath)
			}
			fam = args.Family
		}
		if req.Op != "build" || req.Repo == "" || req.Repo != n.Repo || j.Repo != n.Repo || fam != p.NodePath || args.Force || args.Context != "" {
			return forbidden("fixer %s may only queue non-forced build (without operator context) for repo %s under family %s", p.NodePath, n.Repo, p.NodePath)
		}
		return nil
	}
	return checkQueue(p, j.Queue)
}

// Hub policy for jobs and leases, whatever a caller asks.
const (
	minStaleAfter = time.Minute      // the shortest heartbeat silence that reclaims a job
	maxLeaseTTL   = 30 * time.Minute // a holder renews for longer
)

// protectedSlot is a lease only a box daemon or the operator may hold: a
// repo's landing and a node's landing request.
func protectedSlot(slot string) bool {
	return strings.HasPrefix(slot, "land.") || strings.HasPrefix(slot, "ready.")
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
	if err := s.checkEnqueue(r.Context(), p, j); err != nil {
		return err
	}
	if j.ID == "" {
		j.ID = store.NewID()
	}
	if j, err = s.st.EnqueueJob(r.Context(), j, event(p.Actor(), "job.queued", "", map[string]any{"id": j.ID, "queue": j.Queue, "repo": j.Repo})); err != nil {
		return err
	}
	s.bc.notify()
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
// daemon, box.<name> only to that box. Nodes never work queues. A running
// job unheartbeated for the hub's StaleAfter, or the caller's longer one,
// is reclaimed. 204 when the queue is empty.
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
	if name, isBuild := strings.CutPrefix(req.Queue, "build."); isBuild && !isBoxOrOperatorOn(p, name) {
		return forbidden("%s may not work box %s's build queue", p.Actor(), name)
	}
	stale := max(s.cfg.StaleAfter, time.Duration(req.StaleAfterSeconds)*time.Second)
	var (
		j     store.Job
		found bool
		err   error
	)
	if req.ID != "" {
		j, found, err = s.st.ClaimJobID(r.Context(), req.Queue, req.ID, p.Actor(), stale)
	} else {
		j, found, err = s.st.ClaimJob(r.Context(), req.Queue, p.Actor(), stale)
	}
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

// unclaim hands the caller's running job back to its queue, which never
// offers it to the caller again, and tells the mesh it is queued once more.
func (s *Server) unclaim(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req UnclaimRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	j, err := s.st.UnclaimJob(r.Context(), r.PathValue("id"), p.Actor(), req.Reason)
	if err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "job.queued", "", map[string]any{"id": j.ID, "queue": j.Queue, "repo": j.Repo, "declined_by": p.Actor()}); err != nil {
		return err
	}
	return ok(w, j)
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
// tell a box's routine result from one a session wrote; a session never
// replaces a box's or the operator's (the store refuses it).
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
// caller's own actor for at most maxLeaseTTL. A held slot is 409
// lease_held. Nodes may not touch the land.* and ready.* slots.
func (s *Server) lease(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req LeaseRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	slot, ttl := r.PathValue("slot"), time.Duration(req.TTLSeconds)*time.Second
	if p.Kind == auth.KindNode && protectedSlot(slot) {
		return forbidden("node %s may not hold lease %s", p.NodePath, slot)
	}
	if ttl > maxLeaseTTL {
		return badRequest("lease ttl %s is past the %s cap; renew instead", ttl, maxLeaseTTL)
	}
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

// forceRelease is DELETE /v1/leases/{slot}: the operator or the admin box
// frees a slot whoever holds it, for a holder that died holding it.
func (s *Server) forceRelease(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := auth.CanManageBoxes(p); err != nil {
		return err
	}
	slot := r.PathValue("slot")
	holder, err := s.st.ForceReleaseLease(r.Context(), slot)
	if err != nil {
		return err
	}
	if holder != "" {
		if err := s.emit(r.Context(), p.Actor(), "lease.released", "", map[string]any{"slot": slot, "holder": holder}); err != nil {
			return err
		}
	}
	return ok(w, struct{}{})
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
	if a.ID == "" {
		a.ID = store.NewID()
	}
	a, err := s.st.CreateApproval(r.Context(), a, event(p.Actor(), "approval.created", "", map[string]any{"id": a.ID, "box": a.Box, "kind": a.Kind, "target": a.Target}))
	if err != nil {
		return err
	}
	s.bc.notify()
	return ok(w, a)
}

// resolve settles an approval, with the human's say-so; an approved
// repo_edit is applied in the same transaction. Resolving it again to the
// same status is a no-op; to another is a conflict.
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
	if err := s.requireApproved(r.Context(), p, "resolve an approval"); err != nil {
		return err
	}
	var apply *store.RepoWrite
	var evs []store.Event
	if a.Kind == "repo_edit" && req.Status == store.ApprovalApproved && a.Status == store.ApprovalPending {
		if err := auth.CanManageRepos(p); err != nil {
			return err
		}
		var e RepoEdit
		if err := json.Unmarshal([]byte(a.PayloadJSON), &e); err != nil || e.Name != a.Target {
			return badRequest("approval %s carries no valid repo edit", a.ID)
		}
		rw, ev, err := repoWrite(p.Actor(), e)
		if err != nil {
			return err
		}
		apply, evs = &rw, append(evs, ev)
	}
	if a.Kind == "level" && req.Status == store.ApprovalApproved && a.Status == store.ApprovalPending {
		if err := s.checkLevelSig(r.Context(), a, req.Sig); err != nil {
			return err
		}
	}
	evs = append(evs, event(p.Actor(), "approval.resolved", "", map[string]any{"id": a.ID, "box": a.Box, "kind": a.Kind, "status": req.Status}))
	if err := s.st.ResolveApproval(r.Context(), a.ID, req.Status, req.Sig, apply, evs...); err != nil {
		return err
	}
	s.bc.notify()
	return ok(w, struct{}{})
}

// checkLevelSig refuses approving level approval a without its box's
// approval key's signature of it, when the box has that key; the secure
// box checks the signature again itself before it moves.
func (s *Server) checkLevelSig(ctx context.Context, a store.Approval, sig string) error {
	b, err := s.st.GetBox(ctx, a.Box)
	if err != nil || len(b.ApprovalPubkey) == 0 {
		return err
	}
	var lp LevelApproval
	if json.Unmarshal([]byte(a.PayloadJSON), &lp) != nil ||
		!auth.VerifyLevelApproval(ed25519.PublicKey(b.ApprovalPubkey), a.Box, a.ID, lp.Repo, lp.SHA, sig) {
		return forbidden("approving level approval %s needs box %s's approval-key signature of it", a.ID, a.Box)
	}
	return nil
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

// drain hands a family's pending feedback to whoever acts on it: the
// operator, a box daemon, or the family's own lead or fixer (a node whose
// family, or whose path, is it).
func (s *Server) drain(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req DrainRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Family == "" {
		return badRequest("drain needs a family")
	}
	if p.Kind == auth.KindNode {
		n, err := s.st.GetNode(r.Context(), p.NodePath)
		if err != nil {
			return err
		}
		mine := n.Family == req.Family || n.Path == req.Family
		if !mine || p.NodeRole != auth.RoleLead && p.NodeRole != auth.RoleFixer {
			return forbidden("%s %s may not drain family %s's feedback", p.NodeRole, p.NodePath, req.Family)
		}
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
