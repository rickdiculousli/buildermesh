package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// apiFunc serves one authenticated route as principal p.
type apiFunc func(w http.ResponseWriter, r *http.Request, p auth.Principal) error

// handle registers f at pattern behind authentication.
func (s *Server) handle(pattern string, f apiFunc) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
		if err != nil {
			writeErr(w, s, badRequest("read body: %v", err))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		p, err := s.authenticate(r, body)
		if err == nil {
			err = f(w, r, p)
		}
		if err != nil {
			writeErr(w, s, err)
		}
	})
}

// authenticate is who r speaks for: a signed box, a node token, or the
// local operator by the loopback secret, tried in that order.
func (s *Server) authenticate(r *http.Request, body []byte) (auth.Principal, error) {
	if r.Header.Get(auth.HeaderSignature) != "" {
		return s.verifier.Verify(r, body)
	}
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		p, err := auth.VerifyNodeToken(strings.TrimSpace(tok), s.keys, s.now())
		if err != nil {
			return auth.Principal{}, err
		}
		return p, s.checkNodeRow(r.Context(), p)
	}
	if r.Header.Get(auth.HeaderLocalToken) != "" {
		if err := s.localTokenAllowed(r.Context()); err != nil {
			return auth.Principal{}, err
		}
		p, err := auth.VerifyLocalToken(r, s.cfg.LocalToken, s.cfg.LocalBox, auth.BoxAdmin)
		if err != nil {
			return auth.Principal{}, err
		}
		approved, err := s.hasNoApprovalKey(r.Context(), p.Box)
		if err != nil {
			return auth.Principal{}, err
		}
		return auth.Principal{Kind: auth.KindOperator, Box: p.Box, Approved: approved}, nil
	}
	return auth.Principal{}, fmt.Errorf("%w: no credentials", auth.ErrUnauthenticated)
}

func unauthenticated(format string, a ...any) error {
	return fmt.Errorf("%w: %s", auth.ErrUnauthenticated, fmt.Sprintf(format, a...))
}

// checkNodeRow refuses a node token unless the node it names is on the mesh,
// on the token's box, in the token's role: a box can mint a token for any
// path, but only its own registered nodes are anyone.
func (s *Server) checkNodeRow(ctx context.Context, p auth.Principal) error {
	n, err := s.st.GetNode(ctx, p.NodePath)
	if errors.Is(err, store.ErrNotFound) {
		return unauthenticated("node token for %s: no such node", p.NodePath)
	}
	if err != nil {
		return err
	}
	if n.Host != p.Box || n.Role != p.NodeRole {
		return unauthenticated("node token for %s as %s on %s: the node is a %s on %s", p.NodePath, p.NodeRole, p.Box, n.Role, n.Host)
	}
	return nil
}

// localTokenAllowed refuses the loopback secret on a hub serving several
// boxes, where each box signs with its own key.
func (s *Server) localTokenAllowed(ctx context.Context) error {
	if s.cfg.MultiBox {
		return unauthenticated("local token on a multi-box hub")
	}
	if s.cfg.Listen != "" {
		host, _, err := net.SplitHostPort(s.cfg.Listen)
		ip, perr := netip.ParseAddr(host)
		if err != nil || host != "localhost" && (perr != nil || !ip.Unmap().IsLoopback()) {
			return unauthenticated("local token on a hub listening on %s", s.cfg.Listen)
		}
	}
	boxes, err := s.st.ListBoxes(ctx)
	if err != nil {
		return err
	}
	if len(boxes) > 1 {
		return unauthenticated("local token on a hub with %d boxes", len(boxes))
	}
	return nil
}

// hasNoApprovalKey is whether box has no approval key on the hub (or isn't
// on it at all).
func (s *Server) hasNoApprovalKey(ctx context.Context, box string) (bool, error) {
	b, err := s.st.GetBox(ctx, box)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	return len(b.ApprovalPubkey) == 0, err
}

// requireApproved refuses what, unless p carries the human's say-so: its
// request signed with its box's approval key, or its box has none.
func (s *Server) requireApproved(ctx context.Context, p auth.Principal, what string) error {
	if p.Approved {
		return nil
	}
	if p.Kind == auth.KindNode {
		return forbidden("node %s may not %s", p.NodePath, what)
	}
	none, err := s.hasNoApprovalKey(ctx, p.Box)
	if err != nil || none {
		return err
	}
	return forbidden("to %s, sign with box %s's approval key", what, p.Box)
}

// stillValid is whether p, authenticated when a stream opened, still is:
// its box on the mesh, its node token unexpired and its node registered.
func (s *Server) stillValid(ctx context.Context, p auth.Principal) error {
	switch p.Kind {
	case auth.KindOperator:
		return s.localTokenAllowed(ctx)
	case auth.KindNode:
		if !s.now().Before(p.ExpiresAt) {
			return unauthenticated("node token expired")
		}
		if err := s.checkNodeRow(ctx, p); err != nil {
			return err
		}
	}
	if _, err := s.st.GetBox(ctx, p.Box); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return unauthenticated("box %s left the mesh", p.Box)
		}
		return err
	}
	return nil
}

func badRequest(format string, a ...any) error {
	return fmt.Errorf("%w: %s", store.ErrInvalid, fmt.Sprintf(format, a...))
}

func notFound(format string, a ...any) error {
	return fmt.Errorf("%w: %s", store.ErrNotFound, fmt.Sprintf(format, a...))
}

func forbidden(format string, a ...any) error {
	return fmt.Errorf("%w: %s", auth.ErrForbidden, fmt.Sprintf(format, a...))
}

// errCode maps an error to its HTTP status and APIError code.
func errCode(err error) (int, string) {
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		return http.StatusUnauthorized, CodeUnauthenticated
	case errors.Is(err, auth.ErrNeedsApproval):
		return http.StatusForbidden, CodeNeedsApproval
	case errors.Is(err, auth.ErrForbidden):
		return http.StatusForbidden, CodeForbidden
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, CodeNotFound
	case errors.Is(err, store.ErrLeaseHeld):
		return http.StatusConflict, CodeLeaseHeld
	case errors.Is(err, store.ErrNotHolder):
		return http.StatusConflict, CodeNotHolder
	case errors.Is(err, store.ErrIllegalTransition):
		return http.StatusConflict, CodeIllegalTransition
	case errors.Is(err, store.ErrExists), errors.Is(err, store.ErrConflict):
		return http.StatusConflict, CodeConflict
	case errors.Is(err, store.ErrInvalid):
		return http.StatusBadRequest, CodeInvalid
	}
	return http.StatusInternalServerError, CodeInternal
}

func writeErr(w http.ResponseWriter, s *Server, err error) {
	status, code := errCode(err)
	if status == http.StatusInternalServerError {
		s.cfg.Logf("hub: %v", err)
	}
	writeJSON(w, status, APIError{Code: code, Message: err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// ok writes v as a 200 reply.
func ok(w http.ResponseWriter, v any) error {
	writeJSON(w, http.StatusOK, v)
	return nil
}

// decode reads r's JSON body into v; an empty body leaves v as it is.
// Unknown fields are ignored, so a newer box's additive fields reach an
// older hub.
func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return badRequest("body: %v", err)
	}
	return nil
}

func queryInt(r *http.Request, name string) (int64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, badRequest("%s=%q is not an integer", name, v)
	}
	return n, nil
}

func queryBool(r *http.Request, name string) bool {
	b, _ := strconv.ParseBool(r.URL.Query().Get(name))
	return b
}

// isBoxOrOperatorOn is whether p is box's own daemon or the operator on it.
func isBoxOrOperatorOn(p auth.Principal, box string) bool {
	return (p.Kind == auth.KindBox || p.Kind == auth.KindOperator) && p.Box == box
}
