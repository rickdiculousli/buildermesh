package hub

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("POST /v1/boxes/join", s.join)
	s.handle("POST /v1/boxes/invite", s.invite)
	s.handle("GET /v1/boxes", s.listBoxes)
	s.handle("DELETE /v1/boxes/{name}", s.deleteBox)
	s.handle("POST /v1/boxes/{name}/heartbeat", s.heartbeat)

	s.handle("GET /v1/repos", s.listRepos)
	s.handle("GET /v1/repos/{name}", s.getRepo)
	s.handle("PUT /v1/repos/{name}", s.putRepo)
	s.handle("DELETE /v1/repos/{name}", s.deleteRepo)
	s.handle("POST /v1/repos/{name}/claim-spec-id", s.claimSpecID)

	s.handle("GET /v1/nodes", s.listNodes)
	s.handle("POST /v1/nodes", s.createNode)
	s.handle("GET /v1/nodes/{path}", s.getNode)
	s.handle("PATCH /v1/nodes/{path}", s.patchNode)
	s.handle("DELETE /v1/nodes/{path}", s.deleteNode)
	s.handle("POST /v1/nodes/{path}/event", s.nodeEvent)
	s.handle("POST /v1/nodes/{path}/hold", s.hold)
	s.handle("DELETE /v1/nodes/{path}/hold", s.release)
	s.handle("POST /v1/nodes/{path}/ready", s.ready)
	s.handle("GET /v1/inbox/{path}", s.listInbox)
	s.handle("POST /v1/inbox/{path}", s.sendInbox)
	s.handle("POST /v1/inbox/{id}/read", s.readInbox)

	s.handle("POST /v1/jobs", s.enqueue)
	s.handle("GET /v1/jobs", s.listJobs)
	s.handle("GET /v1/jobs/{id}", s.getJob)
	s.handle("POST /v1/jobs/claim", s.claim)
	s.handle("POST /v1/jobs/{id}/heartbeat", s.jobHeartbeat)
	s.handle("POST /v1/jobs/{id}/complete", s.complete)
	s.handle("POST /v1/jobs/{id}/unclaim", s.unclaim)
	s.handle("POST /v1/jobs/{id}/cancel", s.cancel)
	s.handle("GET /v1/results", s.findResult)
	s.handle("POST /v1/results", s.putResult)
	s.handle("GET /v1/leases/{slot}", s.getLease)
	s.handle("DELETE /v1/leases/{slot}", s.forceRelease)
	s.handle("POST /v1/leases/{slot}/{op}", s.lease)

	s.handle("GET /v1/approvals", s.listApprovals)
	s.handle("POST /v1/approvals", s.createApproval)
	s.handle("POST /v1/approvals/{id}/resolve", s.resolve)
	s.handle("GET /v1/feedback", s.listFeedback)
	s.handle("POST /v1/feedback", s.addFeedback)
	s.handle("POST /v1/feedback/drain", s.drain)
	s.handle("GET /v1/steps", s.listSteps)
	s.handle("POST /v1/steps", s.markStep)
	s.handle("GET /v1/usage", s.listUsage)
	s.handle("POST /v1/usage", s.addUsage)

	s.handle("POST /v1/events", s.appendEvent)
	s.handle("GET /v1/stream", s.stream)
	s.handle("GET /v1/events", s.recentEvents)
	m.HandleFunc("GET /metrics", s.metrics)
}

// invite is the operator's or admin box's, with the human's say-so.
func (s *Server) invite(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := auth.CanManageBoxes(p); err != nil {
		return err
	}
	if err := s.requireApproved(r.Context(), p, "invite a box"); err != nil {
		return err
	}
	var req InviteRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = s.cfg.DefaultInviteTTL
	}
	inv, err := auth.GenerateInvite(req.Box, req.Role, ttl)
	if err != nil {
		return badRequest("%v", err)
	}
	// GenerateInvite dates the invite by the wall clock; the hub's clock decides.
	inv.Expires = s.now().Add(ttl)
	s.mu.Lock()
	s.invites[req.Box] = inv
	s.mu.Unlock()
	return ok(w, InviteReply{ID: inv.ID, Code: inv.Code(), Box: inv.Box, Role: inv.Role, Expires: inv.Expires})
}

// join is POST /v1/boxes/join, proven by the invite's MAC rather than a
// principal: it adds the box with its key and answers with a MACed reply.
func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	var req auth.JoinRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, s, badRequest("join request: %v", err))
		return
	}
	s.mu.Lock()
	inv := s.invites[req.Box]
	s.mu.Unlock()
	if inv == nil {
		writeErr(w, s, fmt.Errorf("%w: no invite for box %s", auth.ErrUnauthenticated, req.Box))
		return
	}
	if err := inv.VerifyJoinRequest(req, s.now()); err != nil {
		if errors.Is(err, auth.ErrBadMAC) || errors.Is(err, auth.ErrInviteBurned) ||
			errors.Is(err, auth.ErrInviteUsed) || errors.Is(err, auth.ErrInviteExpired) {
			writeErr(w, s, fmt.Errorf("%w: %w", auth.ErrUnauthenticated, err))
			return
		}
		s.replyJoin(w, inv, req, http.StatusBadRequest, JoinPayload{}, err.Error())
		return
	}
	s.mu.Lock()
	if s.invites[req.Box] == inv {
		delete(s.invites, req.Box)
	}
	s.mu.Unlock()
	pub, _ := hex.DecodeString(req.PubKey)              // VerifyJoinRequest checked it,
	approval, _ := hex.DecodeString(req.ApprovalPubKey) // and this when set
	s.boxMu.Lock()
	err := s.st.UpsertBox(r.Context(), store.Box{Name: inv.Box, Pubkey: pub, ApprovalPubkey: approval, Role: inv.Role, Online: true})
	s.boxMu.Unlock()
	if err != nil {
		s.replyJoin(w, inv, req, http.StatusInternalServerError, JoinPayload{}, err.Error())
		return
	}
	if err := s.emit(r.Context(), "hub", "box.joined", "", map[string]any{"box": inv.Box, "role": inv.Role}); err != nil {
		s.cfg.Logf("hub: join %s: %v", inv.Box, err)
	}
	s.replyJoin(w, inv, req, http.StatusOK, JoinPayload{Box: inv.Box, Role: inv.Role}, "")
}

func (s *Server) replyJoin(w http.ResponseWriter, inv *auth.Invite, req auth.JoinRequest, status int, payload JoinPayload, errText string) {
	rep := auth.JoinReply{HubKey: hex.EncodeToString(s.cfg.HubKey), Error: errText}
	if errText == "" {
		pj, _ := json.Marshal(payload)
		rep.Payload = string(pj)
	}
	if err := auth.AuthenticateJoinReply(inv.Code(), req, &rep); err != nil {
		writeErr(w, s, err)
		return
	}
	writeJSON(w, status, rep)
}

func (s *Server) listBoxes(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	boxes, err := s.st.ListBoxes(r.Context())
	if err != nil {
		return err
	}
	return ok(w, boxes)
}

// deleteBox revokes a box: the operator's or admin box's, with the human's
// say-so.
func (s *Server) deleteBox(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := auth.CanManageBoxes(p); err != nil {
		return err
	}
	if err := s.requireApproved(r.Context(), p, "revoke a box"); err != nil {
		return err
	}
	name := r.PathValue("name")
	s.boxMu.Lock()
	err := s.st.DeleteBox(r.Context(), name)
	s.boxMu.Unlock()
	if err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.invites, name)
	s.mu.Unlock()
	if err := s.emit(r.Context(), p.Actor(), "box.removed", "", map[string]any{"box": name}); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

// heartbeat is a box's own 30 s report; only that box (or the operator on
// it) may send it.
func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	name := r.PathValue("name")
	if !isBoxOrOperatorOn(p, name) {
		return forbidden("%s may not heartbeat for box %s", p.Actor(), name)
	}
	var req HeartbeatRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Notes != nil && len(*req.Notes) > NotesMax {
		return badRequest("notes are %d bytes, more than %d", len(*req.Notes), NotesMax)
	}
	if len(req.Backfill) > MaxBackfillSamples {
		return badRequest("backfill has %d samples, more than %d", len(req.Backfill), MaxBackfillSamples)
	}
	hb := store.Heartbeat{Box: name, Version: req.Version, OS: req.OS, T3ExpiresAt: req.T3ExpiresAt, ReposJSON: req.ReposJSON, Notes: req.Notes}
	if m := req.Metrics; m != nil {
		hb.Metrics = &store.BoxMetrics{CPUPct: m.CPUPct, MemUsedBytes: int64(m.MemUsedBytes), MemTotalBytes: int64(m.MemTotalBytes),
			DiskUsedBytes: int64(m.DiskUsedBytes), DiskTotalBytes: int64(m.DiskTotalBytes)}
	}
	if len(req.Backfill) > 0 {
		keep := store.DefaultRetention.BoxMetrics
		if s.cfg.Retention != nil && s.cfg.Retention.BoxMetrics > 0 {
			keep = s.cfg.Retention.BoxMetrics
		}
		now := s.now()
		lo, hi := now.Add(-keep), now.Add(time.Minute)
		hb.Backfill = make([]store.BoxMetrics, 0, len(req.Backfill))
		for _, bs := range req.Backfill {
			if bs.At.IsZero() || bs.At.Before(lo) || bs.At.After(hi) {
				continue
			}
			m := bs.Sample
			hb.Backfill = append(hb.Backfill, store.BoxMetrics{
				At: bs.At.UTC(), CPUPct: m.CPUPct,
				MemUsedBytes: int64(m.MemUsedBytes), MemTotalBytes: int64(m.MemTotalBytes),
				DiskUsedBytes: int64(m.DiskUsedBytes), DiskTotalBytes: int64(m.DiskTotalBytes),
			})
		}
	}
	s.boxMu.Lock()
	prev, err := s.st.GetBox(r.Context(), name)
	if err == nil {
		err = s.st.HeartbeatBox(r.Context(), hb)
	}
	s.boxMu.Unlock()
	if err != nil {
		return err
	}
	if !prev.Online {
		if err := s.emit(r.Context(), p.Actor(), "box.online", "", map[string]any{"box": name}); err != nil {
			return err
		}
	}
	return ok(w, struct{}{})
}
