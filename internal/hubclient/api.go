package hubclient

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/rickdiculousli/buildermesh/internal/auth"
	"github.com/rickdiculousli/buildermesh/internal/hub"
	"github.com/rickdiculousli/buildermesh/internal/store"
)

func secs(d time.Duration) int64 { return int64((d + time.Second - 1) / time.Second) }

// Boxes

// Invite asks for a one-time invite for box joining as role, good for ttl
// (0: the hub's default).
func (c *Client) Invite(ctx context.Context, box, role string, ttl time.Duration) (hub.InviteReply, error) {
	var rep hub.InviteReply
	_, err := c.do(ctx, "POST", "/v1/boxes/invite", nil, hub.InviteRequest{Box: box, Role: role, TTLSeconds: secs(ttl)}, &rep)
	return rep, err
}

// JoinResult is what a verified join hands the new box.
type JoinResult struct {
	HubKey ed25519.PublicKey
	Box    string
	Role   string
}

// Join adds box, with public key pub, to the mesh under invite code. It
// sends no credentials: the invite's MAC proves the request, and the
// reply's MAC proves the hub.
func (c *Client) Join(ctx context.Context, code, box string, pub ed25519.PublicKey) (JoinResult, error) {
	return c.JoinWithApprovalKey(ctx, code, box, pub, nil)
}

// JoinWithApprovalKey is Join that also registers approvalPub, the box's
// approval key (see ApprovalAuth); nil registers none, and a re-join
// without one keeps the box's current one.
func (c *Client) JoinWithApprovalKey(ctx context.Context, code, box string, pub, approvalPub ed25519.PublicKey) (JoinResult, error) {
	req := auth.JoinRequest{Box: box, PubKey: hex.EncodeToString(pub)}
	if approvalPub != nil {
		req.ApprovalPubKey = hex.EncodeToString(approvalPub)
	}
	if err := auth.AuthenticateJoinRequest(code, &req); err != nil {
		return JoinResult{}, err
	}
	hreq, err := c.request(ctx, "POST", "/v1/boxes/join", nil, req, false)
	if err != nil {
		return JoinResult{}, err
	}
	resp, err := c.httpClient().Do(hreq)
	if err != nil {
		return JoinResult{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return JoinResult{}, err
	}
	var rep auth.JoinReply
	if json.Unmarshal(data, &rep) != nil || rep.MAC == "" {
		if resp.StatusCode >= 300 {
			return JoinResult{}, apiError(resp.StatusCode, data)
		}
		return JoinResult{}, errors.New("hub: join reply carries no MAC")
	}
	if err := auth.VerifyJoinReply(code, req, rep); err != nil {
		return JoinResult{}, err
	}
	var p hub.JoinPayload
	if err := json.Unmarshal([]byte(rep.Payload), &p); err != nil {
		return JoinResult{}, fmt.Errorf("hub: join payload: %w", err)
	}
	key, err := hex.DecodeString(rep.HubKey)
	if err != nil {
		return JoinResult{}, fmt.Errorf("hub: join reply hub key: %w", err)
	}
	return JoinResult{HubKey: key, Box: p.Box, Role: p.Role}, nil
}

func (c *Client) ListBoxes(ctx context.Context) ([]store.Box, error) {
	var out []store.Box
	_, err := c.do(ctx, "GET", "/v1/boxes", nil, nil, &out)
	return out, err
}

// DeleteBox revokes a box; its key and every node token it minted stop working.
func (c *Client) DeleteBox(ctx context.Context, name string) error {
	_, err := c.do(ctx, "DELETE", "/v1/boxes/"+seg(name), nil, nil, nil)
	return err
}

// Heartbeat reports box's presence and metrics.
func (c *Client) Heartbeat(ctx context.Context, box string, hb hub.HeartbeatRequest) error {
	_, err := c.do(ctx, "POST", "/v1/boxes/"+seg(box)+"/heartbeat", nil, hb, nil)
	return err
}

// Repos

func (c *Client) ListRepos(ctx context.Context) ([]store.Repo, error) {
	var out []store.Repo
	_, err := c.do(ctx, "GET", "/v1/repos", nil, nil, &out)
	return out, err
}

func (c *Client) GetRepo(ctx context.Context, name string) (store.Repo, error) {
	var out store.Repo
	_, err := c.do(ctx, "GET", "/v1/repos/"+seg(name), nil, nil, &out)
	return out, err
}

// PutRepo writes repo's registry row. From a non-admin box the edit waits
// on the admin box: the approval's id is returned with ErrNeedsApproval.
func (c *Client) PutRepo(ctx context.Context, repo store.Repo) (approvalID string, err error) {
	return c.editRepo(ctx, "PUT", repo.Name, repo)
}

// DeleteRepo removes a registry row, or proposes it as PutRepo does.
func (c *Client) DeleteRepo(ctx context.Context, name string) (approvalID string, err error) {
	return c.editRepo(ctx, "DELETE", name, nil)
}

func (c *Client) editRepo(ctx context.Context, method, name string, in any) (string, error) {
	var pend hub.ApprovalPending
	status, err := c.do(ctx, method, "/v1/repos/"+seg(name), nil, in, &pend)
	if err == nil && status == http.StatusAccepted {
		return pend.ApprovalID, ErrNeedsApproval
	}
	return "", err
}

// ClaimSpecID reserves count spec ids for repo, none below floor, and
// returns the first.
func (c *Client) ClaimSpecID(ctx context.Context, repo string, count, floor int) (int, error) {
	var rep hub.ClaimSpecIDReply
	_, err := c.do(ctx, "POST", "/v1/repos/"+seg(repo)+"/claim-spec-id", nil, hub.ClaimSpecIDRequest{Count: count, Floor: floor}, &rep)
	return rep.First, err
}

// Nodes and messaging

func (c *Client) ListNodes(ctx context.Context, f store.NodeFilter) ([]store.Node, error) {
	q := url.Values{}
	for k, v := range map[string]string{"repo": f.Repo, "parent": f.Parent, "family": f.Family, "host": f.Host, "role": f.Role} {
		if v != "" {
			q.Set(k, v)
		}
	}
	for _, s := range f.States {
		q.Add("state", string(s))
	}
	var out []store.Node
	_, err := c.do(ctx, "GET", "/v1/nodes", q, nil, &out)
	return out, err
}

func (c *Client) GetNode(ctx context.Context, path string) (store.Node, error) {
	var out store.Node
	_, err := c.do(ctx, "GET", "/v1/nodes/"+seg(path), nil, nil, &out)
	return out, err
}

// CreateNode adds n; an empty Host is the caller's own box.
func (c *Client) CreateNode(ctx context.Context, n store.Node) (store.Node, error) {
	var out store.Node
	_, err := c.do(ctx, "POST", "/v1/nodes", nil, n, &out)
	return out, err
}

// UpdateNode sets u's non-nil fields and returns the node as stored.
func (c *Client) UpdateNode(ctx context.Context, path string, u store.NodeUpdate) (store.Node, error) {
	var out store.Node
	_, err := c.do(ctx, "PATCH", "/v1/nodes/"+seg(path), nil, u, &out)
	return out, err
}

func (c *Client) DeleteNode(ctx context.Context, path string) error {
	_, err := c.do(ctx, "DELETE", "/v1/nodes/"+seg(path), nil, nil, nil)
	return err
}

// Emit moves node path's state and records the event.
func (c *Client) Emit(ctx context.Context, path string, e hub.EventRequest) (hub.EventReply, error) {
	var rep hub.EventReply
	_, err := c.do(ctx, "POST", "/v1/nodes/"+seg(path)+"/event", nil, e, &rep)
	return rep, err
}

// AppendEvent records an event with no node behind it (a box's
// repo.landed) under the caller's actor; a box or the operator only.
func (c *Client) AppendEvent(ctx context.Context, e hub.AppendEventRequest) (hub.EventReply, error) {
	var rep hub.EventReply
	_, err := c.do(ctx, "POST", "/v1/events", nil, e, &rep)
	return rep, err
}

// Hold puts a lead hold (gate land or now) on a node.
func (c *Client) Hold(ctx context.Context, path, gate, text string) error {
	_, err := c.do(ctx, "POST", "/v1/nodes/"+seg(path)+"/hold", nil, hub.HoldRequest{Gate: gate, Text: text}, nil)
	return err
}

// Release lifts a node's lead hold.
func (c *Client) Release(ctx context.Context, path string) error {
	_, err := c.do(ctx, "DELETE", "/v1/nodes/"+seg(path)+"/hold", nil, nil, nil)
	return err
}

// SetReady records where node path's landing request stands.
func (c *Client) SetReady(ctx context.Context, path, phase, text string) error {
	_, err := c.do(ctx, "POST", "/v1/nodes/"+seg(path)+"/ready", nil, hub.ReadyRequest{Phase: phase, Text: text}, nil)
	return err
}

// Inbox is up to limit (0: the hub's default) of path's messages, oldest first.
func (c *Client) Inbox(ctx context.Context, path string, unreadOnly bool, limit int) ([]store.InboxMsg, error) {
	q := url.Values{}
	if unreadOnly {
		q.Set("unread", "1")
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out []store.InboxMsg
	_, err := c.do(ctx, "GET", "/v1/inbox/"+seg(path), q, nil, &out)
	return out, err
}

// Send puts a message in path's inbox.
func (c *Client) Send(ctx context.Context, path string, m hub.InboxRequest) (hub.InboxReply, error) {
	var rep hub.InboxReply
	_, err := c.do(ctx, "POST", "/v1/inbox/"+seg(path), nil, m, &rep)
	return rep, err
}

// MarkRead marks message id of to's inbox read.
func (c *Client) MarkRead(ctx context.Context, to string, id int64) error {
	_, err := c.do(ctx, "POST", "/v1/inbox/"+strconv.FormatInt(id, 10)+"/read", url.Values{"to": {to}}, nil, nil)
	return err
}

// Jobs, results, leases

// Enqueue queues j as the caller; it returns the job as stored.
func (c *Client) Enqueue(ctx context.Context, j store.Job) (store.Job, error) {
	var out store.Job
	_, err := c.do(ctx, "POST", "/v1/jobs", nil, j, &out)
	return out, err
}

func (c *Client) ListJobs(ctx context.Context, f store.JobFilter) ([]store.Job, error) {
	q := url.Values{}
	if f.Queue != "" {
		q.Set("queue", f.Queue)
	}
	if f.Repo != "" {
		q.Set("repo", f.Repo)
	}
	for _, s := range f.Statuses {
		q.Add("status", string(s))
	}
	if f.Limit > 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	var out []store.Job
	_, err := c.do(ctx, "GET", "/v1/jobs", q, nil, &out)
	return out, err
}

func (c *Client) GetJob(ctx context.Context, id string) (store.Job, error) {
	var out store.Job
	_, err := c.do(ctx, "GET", "/v1/jobs/"+seg(id), nil, nil, &out)
	return out, err
}

// Claim takes the oldest job on queue, reclaiming a running one whose
// heartbeat is staleAfter old (0 never); ok is false when there is none.
func (c *Client) Claim(ctx context.Context, queue string, staleAfter time.Duration) (j store.Job, ok bool, err error) {
	status, err := c.do(ctx, "POST", "/v1/jobs/claim", nil, hub.ClaimRequest{Queue: queue, StaleAfterSeconds: secs(staleAfter)}, &j)
	return j, err == nil && status == http.StatusOK, err
}

// ClaimID claims one specific job id on queue; ok is false when it is not
// queued or reclaimable.
func (c *Client) ClaimID(ctx context.Context, queue, id string, staleAfter time.Duration) (j store.Job, ok bool, err error) {
	status, err := c.do(ctx, "POST", "/v1/jobs/claim", nil, hub.ClaimRequest{Queue: queue, ID: id, StaleAfterSeconds: secs(staleAfter)}, &j)
	return j, err == nil && status == http.StatusOK, err
}

func (c *Client) HeartbeatJob(ctx context.Context, id string) error {
	_, err := c.do(ctx, "POST", "/v1/jobs/"+seg(id)+"/heartbeat", nil, nil, nil)
	return err
}

// Complete finishes the caller's claimed job as store.JobOK or store.JobFail.
func (c *Client) Complete(ctx context.Context, id string, status store.JobStatus, output, resultKey string) error {
	_, err := c.do(ctx, "POST", "/v1/jobs/"+seg(id)+"/complete", nil, hub.CompleteRequest{Status: status, Output: output, ResultKey: resultKey}, nil)
	return err
}

// UnclaimJob hands the caller's claimed job back to its queue, which never
// offers it to the caller again; reason says why it cannot run it.
func (c *Client) UnclaimJob(ctx context.Context, id, reason string) (store.Job, error) {
	var out store.Job
	_, err := c.do(ctx, "POST", "/v1/jobs/"+seg(id)+"/unclaim", nil, hub.UnclaimRequest{Reason: reason}, &out)
	return out, err
}

func (c *Client) Cancel(ctx context.Context, id string) error {
	_, err := c.do(ctx, "POST", "/v1/jobs/"+seg(id)+"/cancel", nil, nil, nil)
	return err
}

// PutResult records r under the caller's name.
func (c *Client) PutResult(ctx context.Context, r store.Result) error {
	_, err := c.do(ctx, "POST", "/v1/results", nil, r, nil)
	return err
}

// FindResult is the result for (kind, treeHash, argsHash); ok false when none.
func (c *Client) FindResult(ctx context.Context, kind, treeHash, argsHash string) (store.Result, bool, error) {
	return c.findResult(ctx, url.Values{"kind": {kind}, "tree": {treeHash}, "args": {argsHash}})
}

// FindResultByPatch is the newest kind result for repo with this patch id and model.
func (c *Client) FindResultByPatch(ctx context.Context, kind, repo, patchID, model string) (store.Result, bool, error) {
	return c.findResult(ctx, url.Values{"kind": {kind}, "repo": {repo}, "patch": {patchID}, "model": {model}})
}

func (c *Client) findResult(ctx context.Context, q url.Values) (store.Result, bool, error) {
	var out store.Result
	_, err := c.do(ctx, "GET", "/v1/results", q, nil, &out)
	if errors.Is(err, ErrNotFound) {
		return out, false, nil
	}
	return out, err == nil, err
}

// AcquireLease takes slot for ttl as the caller. When another holds it the
// error matches ErrLeaseHeld.
func (c *Client) AcquireLease(ctx context.Context, slot string, ttl time.Duration) (store.Lease, error) {
	return c.leaseOp(ctx, slot, "acquire", ttl)
}

func (c *Client) RenewLease(ctx context.Context, slot string, ttl time.Duration) (store.Lease, error) {
	return c.leaseOp(ctx, slot, "renew", ttl)
}

func (c *Client) ReleaseLease(ctx context.Context, slot string) error {
	_, err := c.leaseOp(ctx, slot, "release", 0)
	return err
}

func (c *Client) leaseOp(ctx context.Context, slot, op string, ttl time.Duration) (store.Lease, error) {
	var l store.Lease
	_, err := c.do(ctx, "POST", "/v1/leases/"+seg(slot)+"/"+op, nil, hub.LeaseRequest{TTLSeconds: secs(ttl)}, &l)
	return l, err
}

// ForceReleaseLease frees slot whoever holds it: the operator's or the
// admin box's way out of a holder that died.
func (c *Client) ForceReleaseLease(ctx context.Context, slot string) error {
	_, err := c.do(ctx, "DELETE", "/v1/leases/"+seg(slot), nil, nil, nil)
	return err
}

// GetLease is slot's live lease; ok is false when it is free.
func (c *Client) GetLease(ctx context.Context, slot string) (store.Lease, bool, error) {
	var l store.Lease
	_, err := c.do(ctx, "GET", "/v1/leases/"+seg(slot), nil, nil, &l)
	if errors.Is(err, ErrNotFound) {
		return l, false, nil
	}
	return l, err == nil, err
}

// Approvals, feedback, steps, usage

// ListApprovals is box's approvals in status; empty matches all.
func (c *Client) ListApprovals(ctx context.Context, box string, status store.ApprovalStatus) ([]store.Approval, error) {
	q := url.Values{}
	if box != "" {
		q.Set("box", box)
	}
	if status != "" {
		q.Set("status", string(status))
	}
	var out []store.Approval
	_, err := c.do(ctx, "GET", "/v1/approvals", q, nil, &out)
	return out, err
}

// CreateApproval raises an approval for the caller's own box.
func (c *Client) CreateApproval(ctx context.Context, a store.Approval) (store.Approval, error) {
	var out store.Approval
	_, err := c.do(ctx, "POST", "/v1/approvals", nil, a, &out)
	return out, err
}

// ResolveApproval approves or denies an approval; an approved repo edit is applied.
func (c *Client) ResolveApproval(ctx context.Context, id string, status store.ApprovalStatus) error {
	_, err := c.do(ctx, "POST", "/v1/approvals/"+seg(id)+"/resolve", nil, hub.ResolveRequest{Status: status}, nil)
	return err
}

// ApproveLevel approves level approval a, signing what it moves to with
// approvalPriv, the box's approval key (auth.SignLevelApproval), so the
// secure box can check the human approved it whatever the hub's database
// says.
func (c *Client) ApproveLevel(ctx context.Context, a store.Approval, approvalPriv ed25519.PrivateKey) error {
	var lp hub.LevelApproval
	if err := json.Unmarshal([]byte(a.PayloadJSON), &lp); err != nil || a.Kind != "level" || lp.SHA == "" {
		return fmt.Errorf("approval %s is no level approval: %w", a.ID, ErrInvalid)
	}
	sig := auth.SignLevelApproval(approvalPriv, a.Box, a.ID, lp.Repo, lp.SHA)
	_, err := c.do(ctx, "POST", "/v1/approvals/"+seg(a.ID)+"/resolve", nil, hub.ResolveRequest{Status: store.ApprovalApproved, Sig: sig}, nil)
	return err
}

// AddFeedback records f from the caller and returns it with its seq.
func (c *Client) AddFeedback(ctx context.Context, f store.Feedback) (store.Feedback, error) {
	var out store.Feedback
	_, err := c.do(ctx, "POST", "/v1/feedback", nil, f, &out)
	return out, err
}

func (c *Client) ListFeedback(ctx context.Context, family string, pendingOnly bool) ([]store.Feedback, error) {
	q := url.Values{"family": {family}}
	if pendingOnly {
		q.Set("pending", "1")
	}
	var out []store.Feedback
	_, err := c.do(ctx, "GET", "/v1/feedback", q, nil, &out)
	return out, err
}

// DrainFeedback marks family's pending feedback drained and returns it.
func (c *Client) DrainFeedback(ctx context.Context, family string) ([]store.Feedback, error) {
	var out []store.Feedback
	_, err := c.do(ctx, "POST", "/v1/feedback/drain", nil, hub.DrainRequest{Family: family}, &out)
	return out, err
}

// MarkStep records a spec step done by the caller.
func (c *Client) MarkStep(ctx context.Context, st store.Step) error {
	_, err := c.do(ctx, "POST", "/v1/steps", nil, st, nil)
	return err
}

func (c *Client) ListSteps(ctx context.Context, repo string, specID int) ([]store.Step, error) {
	var out []store.Step
	_, err := c.do(ctx, "GET", "/v1/steps", url.Values{"repo": {repo}, "spec": {strconv.Itoa(specID)}}, nil, &out)
	return out, err
}

// AddUsage records a usage row for the caller's box (and node).
func (c *Client) AddUsage(ctx context.Context, u store.Usage) (store.Usage, error) {
	var out store.Usage
	_, err := c.do(ctx, "POST", "/v1/usage", nil, u, &out)
	return out, err
}

// RecentEvents is the hub's newest events (limit 0 is its default), oldest
// of them first, about node and of kind when given.
func (c *Client) RecentEvents(ctx context.Context, node, kind string, limit int) ([]store.Event, error) {
	q := url.Values{}
	if node != "" {
		q.Set("node", node)
	}
	if kind != "" {
		q.Set("kind", kind)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out []store.Event
	_, err := c.do(ctx, "GET", "/v1/events", q, nil, &out)
	return out, err
}

func (c *Client) ListUsage(ctx context.Context, since time.Time) ([]store.Usage, error) {
	var out []store.Usage
	_, err := c.do(ctx, "GET", "/v1/usage", url.Values{"since": {strconv.FormatInt(since.Unix(), 10)}}, nil, &out)
	return out, err
}
