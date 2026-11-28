package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	repos, err := s.st.ListRepos(r.Context())
	if err != nil {
		return err
	}
	return ok(w, repos)
}

func (s *Server) getRepo(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	repo, err := s.st.GetRepo(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	return ok(w, repo)
}

// putRepo writes a registry row. The operator and the admin box write it
// directly; another box's edit becomes a repo_edit approval for the admin
// box, answered 202 with its id; a node is refused.
func (s *Server) putRepo(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var repo store.Repo
	if err := decode(r, &repo); err != nil {
		return err
	}
	name := r.PathValue("name")
	if !auth.ValidRepoName(name) {
		return badRequest("%q is not a valid repo name", name)
	}
	if repo.Name != "" && repo.Name != name {
		return badRequest("body names repo %q, path %q", repo.Name, name)
	}
	repo.Name = name
	return s.editRepo(w, r.Context(), p, RepoEdit{Op: "put", Name: name, Repo: &repo, By: p.Actor()})
}

func (s *Server) deleteRepo(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	return s.editRepo(w, r.Context(), p, RepoEdit{Op: "delete", Name: r.PathValue("name"), By: p.Actor()})
}

// editRepo applies e directly for the operator and the admin box, but one
// that creates or changes what a box runs needs the human's say-so too.
func (s *Server) editRepo(w http.ResponseWriter, ctx context.Context, p auth.Principal, e RepoEdit) error {
	err := auth.CanManageRepos(p)
	if errors.Is(err, auth.ErrNeedsApproval) {
		id, err := s.proposeRepoEdit(ctx, e)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusAccepted, ApprovalPending{ApprovalID: id})
		return nil
	}
	if err != nil {
		return err
	}
	if e.Op == "put" {
		changes, err := s.changesExec(ctx, *e.Repo)
		if err != nil {
			return err
		}
		if changes {
			if err := s.requireApproved(ctx, p, "set repo "+e.Name+"'s verify, setup, routines or plugins"); err != nil {
				return err
			}
		}
	}
	if err := s.applyRepoEdit(ctx, p.Actor(), e); err != nil {
		return err
	}
	return ok(w, struct{}{})
}

// execFields are a repo's columns that decide what a box runs.
func execFields(r store.Repo) [4]string {
	r = r.Defaults()
	return [4]string{r.VerifyJSON, r.SetupCmd, r.RoutinesJSON, r.PluginsJSON}
}

// changesExec is whether writing repo creates or changes its execFields,
// against the defaults for a new repo.
func (s *Server) changesExec(ctx context.Context, repo store.Repo) (bool, error) {
	cur, err := s.st.GetRepo(ctx, repo.Name)
	if errors.Is(err, store.ErrNotFound) {
		cur, err = store.Repo{}, nil
	}
	return execFields(cur) != execFields(repo), err
}

// proposeRepoEdit files e as a pending approval on the admin box.
func (s *Server) proposeRepoEdit(ctx context.Context, e RepoEdit) (string, error) {
	if e.Op == "put" {
		// Refuse a malformed row now rather than at approval.
		if e.Repo.Path == "" || e.Repo.Mode == "" {
			return "", badRequest("repo %s: path and mode are required", e.Name)
		}
	} else if _, err := s.st.GetRepo(ctx, e.Name); err != nil {
		return "", err
	}
	admin, err := s.adminBox(ctx)
	if err != nil {
		return "", err
	}
	pj, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	id := store.NewID()
	a, err := s.st.CreateApproval(ctx, store.Approval{ID: id, Box: admin, Kind: "repo_edit", Target: e.Name,
		Summary: fmt.Sprintf("%s proposes to %s repo %s", e.By, e.Op, e.Name), PayloadJSON: string(pj)},
		event(e.By, "approval.created", "", map[string]any{"id": id, "box": admin, "kind": "repo_edit", "target": e.Name}))
	if err != nil {
		return "", err
	}
	s.bc.notify()
	return a.ID, nil
}

// adminBox is the box repo_edit approvals go to: the first admin by name.
func (s *Server) adminBox(ctx context.Context) (string, error) {
	boxes, err := s.st.ListBoxes(ctx)
	if err != nil {
		return "", err
	}
	for _, b := range boxes {
		if b.Role == auth.BoxAdmin {
			return b.Name, nil
		}
	}
	return "", fmt.Errorf("no admin box to approve the edit: %w", store.ErrConflict)
}

// repoWrite is e as the store writes it, with the event that tells the
// boxes, so they reconcile live.
func repoWrite(actor string, e RepoEdit) (store.RepoWrite, store.Event, error) {
	switch e.Op {
	case "put":
		if e.Repo == nil || e.Repo.Name != e.Name {
			return store.RepoWrite{}, store.Event{}, badRequest("repo edit of %s without its repo", e.Name)
		}
		return store.RepoWrite{Put: e.Repo}, event(actor, "repo.updated", "", map[string]any{"repo": e.Name}), nil
	case "delete":
		return store.RepoWrite{Delete: e.Name}, event(actor, "repo.deleted", "", map[string]any{"repo": e.Name}), nil
	}
	return store.RepoWrite{}, store.Event{}, badRequest("repo edit op %q", e.Op)
}

// applyRepoEdit writes e with its event in one transaction.
func (s *Server) applyRepoEdit(ctx context.Context, actor string, e RepoEdit) error {
	rw, ev, err := repoWrite(actor, e)
	if err != nil {
		return err
	}
	if rw.Put != nil {
		err = s.st.UpsertRepo(ctx, *rw.Put, ev)
	} else {
		err = s.st.DeleteRepo(ctx, rw.Delete, ev)
	}
	if err == nil {
		s.bc.notify()
	}
	return err
}

// Spec id claims: at most maxSpecIDs at once, and a session's floor at most
// maxSpecJump past the repo's next id.
const (
	maxSpecIDs  = 20
	maxSpecJump = 1000
)

// claimSpecID reserves spec ids; any principal may, as ideation and leads
// number their specs.
func (s *Server) claimSpecID(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req ClaimSpecIDRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Count == 0 {
		req.Count = 1
	}
	if req.Count < 1 || req.Count > maxSpecIDs {
		return badRequest("count %d, want 1 to %d", req.Count, maxSpecIDs)
	}
	jump := 0
	if p.Kind == auth.KindNode {
		jump = maxSpecJump
	}
	first, err := s.st.ClaimSpecID(r.Context(), r.PathValue("name"), req.Count, req.Floor, jump)
	if err != nil {
		return err
	}
	return ok(w, ClaimSpecIDReply{First: first})
}
