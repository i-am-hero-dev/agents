package agent

import (
	"context"
	"encoding/json"
	"errors"
)

// State is where a session stands, as a host shows it.
type State string

const (
	// StateIdle: no agent process; the next Send starts one (resuming the
	// conversation if there is one).
	StateIdle State = "idle"
	// StateLive: a process runs and no turn is in progress.
	StateLive State = "live"
	// StateBusy: a turn is running or a sent message waits for one.
	StateBusy State = "busy"
	// StateReleased: handed over (Release); Send or Reacquire take it back.
	StateReleased State = "released"
	// StateHeld: someone else holds the session (e.g. a terminal); Send and
	// Reacquire return an error until they let go.
	StateHeld State = "held"
	// StateFailed: the last attempt to start the agent failed.
	StateFailed State = "failed"
	// StateClosed: closed for good.
	StateClosed State = "closed"
)

// Decision answers an Approval.
type Decision struct {
	Allow bool `json:"allow"`
	// Message is the reason given to the agent on a deny.
	Message string `json:"message,omitempty"`
	// Input, on an allow, replaces the tool's input (nil keeps it). For a
	// question the agent asked, it is the input with the answers filled in.
	Input json.RawMessage `json:"input,omitempty"`
}

// ErrUnknownApproval: Approve was given an id that is not pending (never
// was, already answered, timed out, or withdrawn by the agent).
var ErrUnknownApproval = errors.New("agent: no such pending approval")

// ErrUnsupported: the session's provider or its transport cannot do what
// was asked (see UnsupportedError and Capabilities).
var ErrUnsupported = errors.New("agent: not supported")

// UnsupportedError names what a transport (or, with Transport naming the
// provider, a provider) cannot do.
type UnsupportedError struct {
	Transport string
	What      string
}

func (e *UnsupportedError) Error() string {
	return "agent: transport " + e.Transport + " cannot " + e.What
}

func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupported }

// ErrHeld: someone else holds the session. Implementations wrap it in their
// own error type; test it with errors.Is.
var ErrHeld = errors.New("agent: session is held elsewhere")

// Session is one long-lived agent conversation as a host drives it. The
// calls carry no provider types: a Claude session implements it
// (providers/claude/claudehost), and so does the in-memory fake in
// host/hosttest. A call the provider cannot do returns an error wrapping
// ErrUnsupported; Capabilities says beforehand which ones those are.
//
// Every event goes to the session's EventLog, numbered; Events replays and
// follows it. Approvals are addressed by Approval.ID and stay pending until
// answered, timed out, or withdrawn; a pending approval is never allowed by
// itself.
type Session interface {
	ID() string
	// Capabilities says what this session's provider and transport can do.
	// It does not change over the session's life.
	Capabilities() Capabilities
	// Send writes a user message and returns without waiting for the reply.
	Send(ctx context.Context, text string) error
	// SendParts is Send for a message with images and file references. A
	// refused part returns an *InputError (ErrInvalidInput) and nothing
	// is sent; the agent is not started for it.
	SendParts(ctx context.Context, parts []Part) error
	// Events replays the events after seq after, then follows new ones (see
	// EventLog.Follow). A *GapError means the UI must reload history.
	Events(ctx context.Context, after int64) (<-chan Event, error)
	// Log is the session's event log.
	Log() *EventLog
	// Interrupt stops the running turn, if any.
	Interrupt(ctx context.Context) error
	// SetModel and SetPermissionMode change the session for the rest of its
	// life: the running agent at once where the provider can, and every
	// agent started later. Compact shrinks the conversation and returns when
	// done.
	SetModel(ctx context.Context, model string) error
	SetPermissionMode(ctx context.Context, mode string) error
	Compact(ctx context.Context) error
	// SpentUSD is what the turns of this Session object cost so far (the
	// sum of TurnResult.CostUSD), counted before each turn_end event is
	// logged. The host adds what the registry kept from earlier objects.
	SpentUSD() float64
	// Tasks lists the background tasks (sub-agents) running now, oldest
	// first. While any runs, State is busy and a host does not evict the
	// session. StopTask stops one (an unknown id is not an error); the
	// session reports it ended with an EventTask. Stop stops them all.
	Tasks() []Task
	StopTask(ctx context.Context, id string) error
	// Approve answers a pending approval. ErrUnknownApproval if it is not
	// pending.
	Approve(ctx context.Context, id string, d Decision) error
	// Pending lists the approvals waiting for an answer, oldest first.
	Pending() []Approval
	// Stop ends the agent process (interrupting a running turn and its
	// background tasks: it never waits for them) and keeps
	// the session: State becomes idle and the next Send starts it again,
	// resuming the conversation. A host uses it to evict idle sessions.
	Stop(ctx context.Context) error
	// Release hands the session over (ends a turn, stops the process,
	// drops its lock); Reacquire takes it back.
	Release(ctx context.Context) error
	Reacquire(ctx context.Context) error
	State() State
	// Close stops the session for good and closes its event log.
	Close() error
}
