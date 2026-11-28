package hub

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func (s *Server) listNodes(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	q := r.URL.Query()
	f := store.NodeFilter{Repo: q.Get("repo"), Parent: q.Get("parent"), Family: q.Get("family"), Host: q.Get("host"), Role: q.Get("role")}
	for _, st := range q["state"] {
		f.States = append(f.States, store.State(st))
	}
	nodes, err := s.st.ListNodes(r.Context(), f)
	if err != nil {
		return err
	}
	return ok(w, nodes)
}

func (s *Server) getNode(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	n, err := s.st.GetNode(r.Context(), r.PathValue("path"))
	if err != nil {
		return err
	}
	return ok(w, n)
}

// hubSetFields are columns a node may not set when it creates a child: the
// hold and landing request have their own routes and checks.
var hubSetFields = map[string]bool{"hold_gate": true, "hold_text": true, "ready_phase": true, "ready_text": true, "settled_at": true}

// The kinds a node may use: events about itself and messages it sends.
// Dotted event kinds (repo.updated, approval.resolved, ...) and the release
// message are the hub's, the box daemons' and the operator's.
var (
	nodeEventKinds = []string{"started", "progress", "ask", "blocked", "stopped", "done"}
	nodeInboxKinds = []string{"message", "report", "reply"}
	// nodeReadyPhases are those a node sets on itself; landed and refused
	// are the lander's word.
	nodeReadyPhases = []string{"", "queued", "cancelled"}
)

// createNode adds a node. A node or box that names no host creates it on its
// own box; naming one, even its own, counts as setting the daemon's host. A
// lead's executor takes its place in the tree from the lead's own row.
func (s *Server) createNode(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var n store.Node
	if err := decode(r, &n); err != nil {
		return err
	}
	if !auth.ValidNodePath(n.Path) {
		return badRequest("%q is not a valid node path", n.Path)
	}
	fields := []string{"path", "role"}
	for col, set := range map[string]bool{
		"host": n.Host != "", "parent": n.Parent != "", "family": n.Family != "", "repo": n.Repo != "", "spec_id": n.SpecID != 0,
		"branch": n.Branch != "", "runner_kind": n.RunnerKind != "", "runner_thread": n.RunnerThread != "", "model": n.Model != "",
		"state": n.State != "", "state_text": n.StateText != "", "hold_gate": n.HoldGate != "", "hold_text": n.HoldText != "",
		"ready_phase": n.ReadyPhase != "", "ready_text": n.ReadyText != "", "settled_at": !n.SettledAt.IsZero(),
	} {
		if set {
			fields = append(fields, col)
		}
	}
	if n.Host == "" && p.Kind != auth.KindOperator {
		n.Host = p.Box
	}
	if err := auth.CanWriteNode(p, auth.NodeWrite{Path: n.Path, Host: n.Host, Create: true, Role: n.Role, Fields: fields}); err != nil {
		return err
	}
	if p.Kind == auth.KindNode {
		for _, f := range fields {
			if hubSetFields[f] {
				return forbidden("node %s may not set %s on a new node", p.NodePath, f)
			}
		}
		lead, err := s.st.GetNode(r.Context(), p.NodePath)
		if err != nil {
			return err
		}
		if n.Branch == "" || n.Branch == "main" {
			return badRequest("executor %s needs its own branch, not %q", n.Path, n.Branch)
		}
		n.Parent, n.Family, n.Repo, n.SpecID, n.Host, n.State = lead.Path, lead.Family, lead.Repo, lead.SpecID, lead.Host, store.Idle
	}
	n, err := s.st.CreateNode(r.Context(), n, event(p.Actor(), "node.created", "", map[string]any{"node": n.Path, "host": n.Host, "role": n.Role}))
	if err != nil {
		return err
	}
	s.bc.notify()
	return ok(w, n)
}

// nodeFor is the node at r's {path} after checking p may write cols on it.
func (s *Server) nodeFor(r *http.Request, p auth.Principal, cols ...string) (store.Node, error) {
	n, err := s.st.GetNode(r.Context(), r.PathValue("path"))
	if err != nil {
		return n, err
	}
	return n, auth.CanWriteNode(p, auth.NodeWrite{Path: n.Path, Host: n.Host, Fields: cols})
}

func (s *Server) patchNode(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var u store.NodeUpdate
	if err := decode(r, &u); err != nil {
		return err
	}
	var cols []string
	for col, set := range map[string]bool{"branch": u.Branch != nil, "runner_kind": u.RunnerKind != nil, "runner_thread": u.RunnerThread != nil,
		"model": u.Model != nil, "spec_id": u.SpecID != nil, "settled_at": u.SettledAt != nil} {
		if set {
			cols = append(cols, col)
		}
	}
	if len(cols) == 0 {
		return badRequest("patch sets no field")
	}
	n, err := s.nodeFor(r, p, cols...)
	if err != nil {
		return err
	}
	if err := s.st.UpdateNodeFields(r.Context(), n.Path, u); err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "node.updated", "", map[string]any{"node": n.Path, "fields": cols}); err != nil {
		return err
	}
	return s.getNode(w, r, p)
}

// deleteNode deletes a node: as CanWriteNode lets p write it, or a lead
// its own executor (<lead>.<name>) on its box.
func (s *Server) deleteNode(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	n, err := s.st.GetNode(r.Context(), r.PathValue("path"))
	if err != nil {
		return err
	}
	ownExecutor := p.Kind == auth.KindNode && p.NodeRole == auth.RoleLead && n.Role == auth.RoleExecutor &&
		n.Parent == p.NodePath && n.Host == p.Box && strings.HasPrefix(n.Path, p.NodePath+".")
	if !ownExecutor {
		if err := auth.CanWriteNode(p, auth.NodeWrite{Path: n.Path, Host: n.Host, Fields: []string{"path"}}); err != nil {
			return err
		}
	}
	if err := s.st.DeleteNode(r.Context(), n.Path); err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "node.deleted", "", map[string]any{"node": n.Path}); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

// nodeEvent moves a node's state and records the event in one transaction;
// no State keeps the state the node has when it commits.
func (s *Server) nodeEvent(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req EventRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	n, err := s.st.GetNode(r.Context(), r.PathValue("path"))
	if err != nil {
		return err
	}
	actor := req.Actor
	if actor == "" {
		actor = p.Actor()
	}
	if err := auth.CanEmitEvent(p, n.Path, n.Host, actor); err != nil {
		return err
	}
	if p.Kind == auth.KindNode && !slices.Contains(nodeEventKinds, req.Kind) {
		return forbidden("node %s may not emit a %q event, only %v", p.NodePath, req.Kind, nodeEventKinds)
	}
	seq, dup, err := s.st.TransitionNode(r.Context(), store.Transition{Path: n.Path, To: req.State, Actor: actor, Kind: req.Kind,
		Text: req.Text, PayloadJSON: req.PayloadJSON, IdempotencyKey: req.IdempotencyKey})
	if err != nil {
		return err
	}
	s.bc.notify()
	return ok(w, EventReply{Seq: seq, Dup: dup})
}

// hold puts a lead hold on a node: the operator's or the node's box's call,
// never the node's own.
func (s *Server) hold(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req HoldRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	n, err := s.nodeFor(r, p, "hold_gate", "hold_text")
	if err != nil {
		return err
	}
	if err := s.st.SetHold(r.Context(), n.Path, req.Gate, req.Text); err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "node.held", "", map[string]any{"node": n.Path, "gate": req.Gate}); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

func (s *Server) release(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	n, err := s.nodeFor(r, p, "hold_gate", "hold_text")
	if err != nil {
		return err
	}
	if err := s.st.ClearHold(r.Context(), n.Path); err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "node.released", "", map[string]any{"node": n.Path}); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req ReadyRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	n, err := s.st.GetNode(r.Context(), r.PathValue("path"))
	if err != nil {
		return err
	}
	if err := auth.CanSetReady(p, n.Path, n.Host); err != nil {
		return err
	}
	if p.Kind == auth.KindNode && !slices.Contains(nodeReadyPhases, req.Phase) {
		return forbidden("node %s may not set its ready phase to %q", p.NodePath, req.Phase)
	}
	if err := s.st.SetReady(r.Context(), n.Path, req.Phase, req.Text); err != nil {
		return err
	}
	if err := s.emit(r.Context(), p.Actor(), "node.ready", "", map[string]any{"node": n.Path, "phase": req.Phase}); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

// canReadInbox: the operator reads any inbox, a node its own, a box those of
// the nodes on it.
func (s *Server) canReadInbox(r *http.Request, p auth.Principal, path string) error {
	switch p.Kind {
	case auth.KindOperator:
		return nil
	case auth.KindNode:
		if path == p.NodePath {
			return nil
		}
	case auth.KindBox:
		if n, err := s.st.GetNode(r.Context(), path); err == nil && n.Host == p.Box {
			return nil
		}
	}
	return forbidden("%s may not read the inbox of %s", p.Actor(), path)
}

func (s *Server) listInbox(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	path := r.PathValue("path")
	if err := s.canReadInbox(r, p, path); err != nil {
		return err
	}
	limit, err := queryInt(r, "limit")
	if err != nil {
		return err
	}
	msgs, err := s.st.ListInbox(r.Context(), path, queryBool(r, "unread"), int(limit))
	if err != nil {
		return err
	}
	return ok(w, msgs)
}

func (s *Server) sendInbox(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req InboxRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	from := req.From
	if from == "" {
		from = p.Actor()
	}
	if err := auth.CanSendInbox(p, from); err != nil {
		return err
	}
	if req.Kind == "" {
		req.Kind = "message"
	}
	if p.Kind == auth.KindNode && !slices.Contains(nodeInboxKinds, req.Kind) {
		return forbidden("node %s may not send a %q message, only %v", p.NodePath, req.Kind, nodeInboxKinds)
	}
	to := r.PathValue("path")
	id, dup, err := s.st.SendInbox(r.Context(), store.InboxMsg{To: to, From: from, Kind: req.Kind, Body: req.Body,
		MetaJSON: req.MetaJSON, IdempotencyKey: req.IdempotencyKey})
	if err != nil {
		return err
	}
	if !dup {
		if err := s.emit(r.Context(), from, "inbox.sent", to, map[string]any{"id": id, "to": to, "kind": req.Kind}); err != nil {
			return err
		}
	}
	return ok(w, InboxReply{ID: id, Dup: dup})
}

// inboxScan bounds how far readInbox looks for an already-read message.
const inboxScan = 100000

// readInbox is POST /v1/inbox/{id}/read?to=<path>: the store finds a
// message by its inbox, so the caller names whose it is, and may mark only
// messages of inboxes it may read. Marking one again is a no-op.
func (s *Server) readInbox(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return badRequest("inbox id %q", r.PathValue("id"))
	}
	to := r.URL.Query().Get("to")
	if to == "" {
		return badRequest("to=<node path> is required")
	}
	if err := s.canReadInbox(r, p, to); err != nil {
		return err
	}
	msgs, err := s.st.ListInbox(r.Context(), to, false, inboxScan)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		if m.ID != id {
			continue
		}
		if !m.ReadAt.IsZero() {
			return ok(w, struct{}{})
		}
		if err := s.st.MarkInboxRead(r.Context(), id); err != nil {
			return err
		}
		if err := s.emit(r.Context(), p.Actor(), "inbox.read", to, map[string]any{"id": id, "to": to}); err != nil {
			return err
		}
		return ok(w, struct{}{})
	}
	return notFound("message %d in %s's inbox", id, to)
}
