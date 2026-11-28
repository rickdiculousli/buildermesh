// Package hubclient is the typed Go client of the v2 hub's /v1 API, for box
// daemons (signed with the box key), agent sessions (a node token from
// BMESH_TOKEN) and the CLI on a single box (the loopback secret), with an
// SSE subscriber that reconnects and catches up by seq.
package hubclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

// The refusals a call's error matches with errors.Is. They are the store's
// and auth's own sentinels, so code written against either reads the same.
var (
	ErrNotFound          = store.ErrNotFound
	ErrForbidden         = auth.ErrForbidden
	ErrNeedsApproval     = auth.ErrNeedsApproval // also matches ErrForbidden
	ErrUnauthenticated   = auth.ErrUnauthenticated
	ErrConflict          = store.ErrConflict // every 409
	ErrLeaseHeld         = store.ErrLeaseHeld
	ErrNotHolder         = store.ErrNotHolder
	ErrIllegalTransition = store.ErrIllegalTransition
	ErrInvalid           = store.ErrInvalid
)

var codeErr = map[string]error{
	hub.CodeNotFound:          ErrNotFound,
	hub.CodeForbidden:         ErrForbidden,
	hub.CodeNeedsApproval:     ErrNeedsApproval,
	hub.CodeUnauthenticated:   ErrUnauthenticated,
	hub.CodeConflict:          ErrConflict,
	hub.CodeLeaseHeld:         ErrLeaseHeld,
	hub.CodeNotHolder:         ErrNotHolder,
	hub.CodeIllegalTransition: ErrIllegalTransition,
	hub.CodeInvalid:           ErrInvalid,
}

// Error is a hub refusal: the HTTP status and the hub's APIError.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("hub: %d %s: %s", e.Status, e.Code, e.Message) }

// Unwrap is the sentinels e matches: its code's, and ErrConflict for any 409.
func (e *Error) Unwrap() []error {
	var out []error
	if s, ok := codeErr[e.Code]; ok {
		out = append(out, s)
	}
	if e.Status == http.StatusConflict && e.Code != hub.CodeConflict {
		out = append(out, ErrConflict)
	}
	return out
}

// Auth sets a request's credentials; body is the bytes it sends.
type Auth func(req *http.Request, body []byte, now time.Time) error

// BoxAuth signs each request with the box's Ed25519 key.
func BoxAuth(box string, priv ed25519.PrivateKey) Auth {
	return func(req *http.Request, body []byte, now time.Time) error {
		return auth.SignRequest(req, box, priv, body, now)
	}
}

// ApprovalAuth signs each request with the box's approval key, the human's
// (Keychain) key the box registered at join: the hub reads such a request
// as approved, which inviting and revoking boxes, resolving approvals and
// setting what a repo runs need once the box has one.
func ApprovalAuth(box string, approvalPriv ed25519.PrivateKey) Auth {
	return BoxAuth(box, approvalPriv)
}

// NodeTokenAuth sends a node token (BMESH_TOKEN) as a bearer token.
func NodeTokenAuth(token string) Auth {
	return func(req *http.Request, _ []byte, _ time.Time) error {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
}

// LocalTokenAuth sends the single-box loopback secret.
func LocalTokenAuth(secret string) Auth {
	return func(req *http.Request, _ []byte, _ time.Time) error {
		req.Header.Set(auth.HeaderLocalToken, secret)
		return nil
	}
}

// Client talks to one hub. Its fields may be set before first use.
type Client struct {
	BaseURL string // e.g. "http://100.64.0.1:3774"
	Auth    Auth
	HTTP    *http.Client     // default http.DefaultClient; calls are bounded by their ctx
	Now     func() time.Time // the clock requests are signed with; default time.Now

	// Subscribe's reconnect backoff (default 250 ms doubling to 30 s), and
	// how long a stream may go without a byte before it reconnects (default
	// 60 s; the hub pings every 15 s).
	MinBackoff, MaxBackoff, IdleTimeout time.Duration
}

// New is a client of the hub at baseURL using a.
func New(baseURL string, a Auth) *Client {
	return &Client{BaseURL: strings.TrimSuffix(baseURL, "/"), Auth: a}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// request builds a signed request for path (already escaped) with query q
// and JSON body in (nil sends none).
func (c *Client) request(ctx context.Context, method, path string, q url.Values, in any, sign bool) (*http.Request, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sign && c.Auth != nil {
		if err := c.Auth(req, body, c.now()); err != nil {
			return nil, err
		}
	}
	return req, nil
}

// do sends a request and decodes a 2xx reply into out (when non-nil); it
// returns the status, and a non-2xx reply as *Error.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, in, out any) (int, error) {
	req, err := c.request(ctx, method, path, q, in, true)
	if err != nil {
		return 0, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, apiError(resp.StatusCode, data)
	}
	if out != nil && resp.StatusCode != http.StatusNoContent {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("hub: %s %s: decode reply: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

func apiError(status int, data []byte) error {
	var ae hub.APIError
	if json.Unmarshal(data, &ae) != nil || ae.Code == "" {
		ae = hub.APIError{Code: "http_" + fmt.Sprint(status), Message: strings.TrimSpace(string(data))}
	}
	return &Error{Status: status, Code: ae.Code, Message: ae.Message}
}

// seg escapes one path segment.
func seg(s string) string { return url.PathEscape(s) }
