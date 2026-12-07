package hub

import (
	"time"

	"github.com/rickdiculousli/buildermesh/internal/hosts"
	"github.com/rickdiculousli/buildermesh/internal/store"
	"github.com/rickdiculousli/buildermesh/internal/sysmetrics"
)

// The hub's JSON bodies. Rows travel as the store's own types (store.Node,
// store.Repo, store.Job, ...); these are the requests and replies that have
// no row of their own. Durations are whole seconds.

// Error codes an APIError carries.
const (
	CodeUnauthenticated   = "unauthenticated"
	CodeForbidden         = "forbidden"
	CodeNeedsApproval     = "needs_approval"
	CodeNotFound          = "not_found"
	CodeConflict          = "conflict"
	CodeIllegalTransition = "illegal_transition"
	CodeLeaseHeld         = "lease_held"
	CodeNotHolder         = "not_holder"
	CodeInvalid           = "invalid"
	CodeInternal          = "internal"
)

// APIError is every non-2xx reply's body.
type APIError struct {
	Code    string
	Message string
}

// InviteRequest asks for a one-time invite for Box joining as Role.
type InviteRequest struct {
	Box        string
	Role       string
	TTLSeconds int64 // default 1 hour
}

// InviteReply is the invite; Code is the secret the new box is given.
type InviteReply struct {
	ID      string
	Code    string
	Box     string
	Role    string
	Expires time.Time
}

// JoinPayload is the JSON inside a verified auth.JoinReply's Payload.
type JoinPayload struct {
	Box  string
	Role string
}

// MetricsSample is one timestamped box-metrics sample sent in heartbeat
// backfill after a connectivity drop.
type MetricsSample struct {
	At     time.Time         `json:"at"`
	Sample sysmetrics.Sample `json:"sample"`
}

// MaxBackfillSamples is the most buffered samples one heartbeat may carry.
const MaxBackfillSamples = 250

// HeartbeatRequest is a box's 30 s report. Empty fields keep what the hub
// holds; nil Metrics records no sample.
type HeartbeatRequest struct {
	Version     string
	OS          string
	T3ExpiresAt time.Time
	ReposJSON   string
	Metrics     *sysmetrics.Sample
	Backfill    []MetricsSample `json:",omitempty"`
	Notes       *string         // the box's notes.md, at most NotesMax bytes; nil keeps the hub's
}

// NotesMax is the most of a box's notes a heartbeat may carry.
const NotesMax = hosts.NotesMax

// ApprovalPending is a 202 reply: the write waits on the admin's approval.
type ApprovalPending struct {
	ApprovalID string
}

// ClaimSpecIDRequest reserves Count (default 1, at most 20) spec ids, none
// below Floor; a node's Floor may be at most 1000 past the repo's next id.
type ClaimSpecIDRequest struct {
	Count int
	Floor int
}

// ClaimSpecIDReply is the first reserved id.
type ClaimSpecIDReply struct {
	First int
}

// EventRequest moves a node to State (empty: stays where it is, a progress
// update) and records Kind as one event. Actor, when set, must be the
// caller's own actor. A node's Kind is one of started, progress, ask,
// blocked, stopped and done.
type EventRequest struct {
	State          store.State
	Kind           string
	Text           string
	PayloadJSON    string // a JSON object; the hub adds "node" and "state"
	IdempotencyKey string
	Actor          string
}

// AppendEventRequest is an event a box daemon or the operator records with
// no node behind it (a scaffold's landing), under the caller's own actor.
// Kind is dotted (repo.landed); PayloadJSON, when set, a JSON object.
type AppendEventRequest struct {
	Kind           string
	Text           string
	PayloadJSON    string
	IdempotencyKey string
}

// StreamReset is the kind of the frame a stream opens with when the
// caller's after_seq is past the hub's log, as after the hub's database was
// recreated: its Seq is 0, its payload {"after_seq":N,"last_seq":M}, and the
// stream replays the log from its start after it.
const StreamReset = "stream.reset"

// EventReply is the event's seq; Dup is true for a repeated idempotency key.
type EventReply struct {
	Seq int64
	Dup bool
}

// HoldRequest puts a lead hold on a node.
type HoldRequest struct {
	Gate string // land | now
	Text string
}

// ReadyRequest records where a node's landing request stands.
type ReadyRequest struct {
	Phase string // "" | queued | refused | landed | cancelled; a node sets only "", queued or cancelled
	Text  string
}

// InboxRequest sends a message; From, when set, must be the caller's actor.
type InboxRequest struct {
	From           string
	Kind           string // default message; a node sends only message, report or reply
	Body           string
	MetaJSON       string
	IdempotencyKey string
}

// InboxReply is the message's id; Dup is true for a repeated idempotency key.
type InboxReply struct {
	ID  int64
	Dup bool
}

// ClaimRequest asks for the oldest job on Queue (or the specific job ID
// when set), reclaiming a running one whose heartbeat is StaleAfterSeconds
// old, or the hub's StaleAfter when that is longer (default 5 minutes).
type ClaimRequest struct {
	Queue             string
	ID                string `json:",omitempty"`
	StaleAfterSeconds int64
}

// UnclaimRequest hands a claimed job back to its queue; Reason (why this
// worker cannot run it) is kept as the job's output meanwhile.
type UnclaimRequest struct {
	Reason string
}

// CompleteRequest finishes a claimed job as ok or fail.
type CompleteRequest struct {
	Status    store.JobStatus
	Output    string
	ResultKey string
}

// LeaseRequest is an acquire's or renew's time to live, at most 30 minutes.
type LeaseRequest struct {
	TTLSeconds int64
}

// ResolveRequest settles an approval. Sig is the approval key's signature
// an approved level approval carries (auth.SignLevelApproval of its
// LevelApproval), which a secure box checks before it moves.
type ResolveRequest struct {
	Status store.ApprovalStatus
	Sig    string `json:",omitempty"`
}

// LevelApproval is a level approval's payload: move Repo's checkout from
// FromSHA to SHA.
type LevelApproval struct {
	Repo    string `json:"repo"`
	SHA     string `json:"sha"`
	FromSHA string `json:"from_sha"`
}

// DrainRequest drains a build family's pending feedback.
type DrainRequest struct {
	Family string
}

// RepoEdit is a repo_edit approval's payload: Op "put" with Repo, or
// "delete" of Name, proposed by By.
type RepoEdit struct {
	Op   string
	Name string
	Repo *store.Repo `json:",omitempty"`
	By   string
}
