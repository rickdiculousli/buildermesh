package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
		return auth.VerifyNodeToken(strings.TrimSpace(tok), s.keys, s.now())
	}
	if r.Header.Get(auth.HeaderLocalToken) != "" {
		p, err := auth.VerifyLocalToken(r, s.cfg.LocalToken, s.cfg.LocalBox, auth.BoxAdmin)
		if err != nil {
			return auth.Principal{}, err
		}
		return auth.Principal{Kind: auth.KindOperator, Box: p.Box}, nil
	}
	return auth.Principal{}, fmt.Errorf("%w: no credentials", auth.ErrUnauthenticated)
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

// decode reads r's JSON body into v, refusing unknown fields; an empty body
// leaves v as it is.
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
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
