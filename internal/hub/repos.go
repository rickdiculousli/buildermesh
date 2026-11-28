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
	if repo.Name != "" && repo.Name != name {
		return badRequest("body names repo %q, path %q", repo.Name, name)
	}
	repo.Name = name
	return s.editRepo(w, r.Context(), p, RepoEdit{Op: "put", Name: name, Repo: &repo, By: p.Actor()})
}

func (s *Server) deleteRepo(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	return s.editRepo(w, r.Context(), p, RepoEdit{Op: "delete", Name: r.PathValue("name"), By: p.Actor()})
}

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
	if err := s.applyRepoEdit(ctx, p.Actor(), e); err != nil {
		return err
	}
	return ok(w, struct{}{})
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
	a, err := s.st.CreateApproval(ctx, store.Approval{Box: admin, Kind: "repo_edit", Target: e.Name,
		Summary: fmt.Sprintf("%s proposes to %s repo %s", e.By, e.Op, e.Name), PayloadJSON: string(pj)})
	if err != nil {
		return "", err
	}
	return a.ID, s.emit(ctx, e.By, "approval.created", "", map[string]any{"id": a.ID, "box": admin, "kind": a.Kind, "target": e.Name})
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

// applyRepoEdit writes e and tells the boxes, so they reconcile live.
func (s *Server) applyRepoEdit(ctx context.Context, actor string, e RepoEdit) error {
	switch e.Op {
	case "put":
		if e.Repo == nil {
			return badRequest("repo edit without a repo")
		}
		if err := s.st.UpsertRepo(ctx, *e.Repo); err != nil {
			return err
		}
		return s.emit(ctx, actor, "repo.updated", "", map[string]any{"repo": e.Name})
	case "delete":
		if err := s.st.DeleteRepo(ctx, e.Name); err != nil {
			return err
		}
		return s.emit(ctx, actor, "repo.deleted", "", map[string]any{"repo": e.Name})
	}
	return badRequest("repo edit op %q", e.Op)
}

// claimSpecID reserves spec ids; any principal may, as ideation and leads
// number their specs.
func (s *Server) claimSpecID(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	var req ClaimSpecIDRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	first, err := s.st.ClaimSpecID(r.Context(), r.PathValue("name"), max(1, req.Count), req.Floor)
	if err != nil {
		return err
	}
	return ok(w, ClaimSpecIDReply{First: first})
}
