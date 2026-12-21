package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
)

// EventKind names what an Event reports.
type EventKind string

const (
	// EventSent: a user message was written to the CLI (Text, Steer).
	EventSent EventKind = "sent"
	// EventAccepted: the CLI took a sent message into a turn (Text, Stream =
	// the CLI's echo of it). Steer is true when it was folded into the
	// running turn, false when it starts a new turn. Messages are taken in
	// the order they were sent.
	EventAccepted EventKind = "accepted"
	// EventStream: a line the CLI wrote (Stream). A turn ends with the line
	// for which Stream.IsResult() is true.
	EventStream EventKind = "stream"
	// EventPermission: the CLI asks whether a tool may run (Permission); the
	// CanUseTool / OnAskUser callback is running now.
	EventPermission EventKind = "permission"
	// EventPermissionDone: that request is settled (Permission.Outcome).
	EventPermissionDone EventKind = "permission_done"
	// EventStarted: a Session started a claude process (Resumed: with
	// --resume, else with --session-id).
	EventStarted EventKind = "started"
	// EventStopped: a Session is stopping its process on purpose (Text:
	// "idle", "stop", "release" or "close"); EventExited follows.
	EventStopped EventKind = "stopped"
	// EventGoal: the agent has a goal version (Goal): it started with it,
	// or it answered a message that came with it. In a kept process it has
	// the Seq of the line that showed it, after that line's own event.
	EventGoal EventKind = "goal"
	// EventExited: the claude process ended (Err is its exit error, nil on a
	// clean exit). It is the last event of a Client.
	EventExited EventKind = "exited"
)

// eventBarrier is internal (Client.flush); OnEvent never sees it.
const eventBarrier EventKind = "\x00barrier"

// Event is one entry of a session's event stream (Config.OnEvent): every line
// the CLI writes, plus what the SDK itself did, in the order it happened, for
// the whole life of the process, between turns too.
type Event struct {
	Kind   EventKind
	Time   time.Time
	Stream *claudecli.StreamEvent // EventStream
	Text   string                 // EventSent: the message
	// Steer on EventAccepted is true when the CLI folded the message into
	// the running turn: it hands it to the model at the next step of that
	// turn, which ends with one result for both messages. A turn with no next
	// step (no tool call left) does not take it: the message then starts a
	// turn of its own (verified on CLI 2.1.352).
	// On EventSent, Steer only says a turn was running when the message was
	// written; EventAccepted says what the CLI did with it.
	Steer bool
	// Resumed is set on EventStarted when the process continues an existing
	// transcript (--resume).
	Resumed bool
	Err     error // EventExited
	// Detached (EventExited of a kept process): only the connection to the
	// keeper ended; no exit of the agent was recorded and it may run on.
	Detached bool
	// Permission is set on EventPermission and EventPermissionDone.
	Permission *PermissionEvent
	// Goal is set on EventGoal.
	Goal *agent.GoalApplied
	// Proc numbers the process of a Session the event came from: 1 for the
	// first, then one more per restart; 0 outside a Session. The last events
	// of a process that ended can arrive after its successor's EventStarted.
	Proc int
	// Seq is the keeper journal seq of the line this event came from, when
	// the process is a transport.LineSource (a keeper); 0 otherwise. A
	// consumer that records the last Seq it handled re-attaches with it as
	// Config.Committed and gets every later event once.
	Seq int64
	// Keeper is the KeeperID of the keeper whose journal Seq numbers.
	Keeper string
	// PriorCost is set on the first event after EventStarted of a process
	// taken over from a keeper: the process's total_cost_usd as of its last
	// result not emitted (Config.Committed), so a consumer measures the
	// next turn's cost from it, not from 0.
	PriorCost float64
	// Settled (EventPermission of a kept process): a request read from the
	// journal that was answered before this attach. It is history; no
	// callback runs for it and it must not be offered for an answer.
	Settled bool

	barrier chan struct{} // eventBarrier: closed when the pump reaches it
	epoch   int64         // EventStream: results read before this line (see Client.results)
	taken   int64         // EventStream: messages echoed or refused up to this line
	echoing bool          // EventStream: the CLI had echoed a message before this line
}

func (c *Client) emitPermission(kind EventKind, pe PermissionEvent, seq int64) {
	if c.qcond == nil { // a bare Client in unit tests has no event queue
		return
	}
	c.enqueue(Event{Kind: kind, Permission: &pe, Seq: seq})
}

// Send writes a user message and returns without waiting for the reply. The
// reply arrives on Config.OnEvent; the turn ends with a result line. Send may
// be called while a turn is running (also while a Query waits): the CLI then
// folds the message into the running turn, see Event.Steer. Safe to call from
// any goroutine.
func (c *Client) Send(ctx context.Context, prompt string) error {
	return c.send(ctx, prompt, nil)
}

// send writes one message. numbered, when set, gets the message's number
// before it is written, so a Query knows which echo is its own before the
// CLI can echo it.
func (c *Client) send(ctx context.Context, prompt string, numbered func(seq int64)) error {
	return c.sendContent(ctx, prompt, prompt, numbered, "")
}

// sendContent writes one user message whose content is a string or content
// blocks; summary is EventSent.Text.
func (c *Client) sendContent(ctx context.Context, content any, summary string, numbered func(seq int64), id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed.Load() {
		return fmt.Errorf("client is closed")
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()

	c.turnMu.Lock()
	steer := c.busy.Load()
	c.sent++
	seq := c.sent

	c.interrupted = false
	c.busy.Store(true)
	c.turnMu.Unlock()
	if numbered != nil {
		numbered(seq)
	}
	var uuid string
	if id != "" {
		uuid = NewSessionID()
	}
	if err := c.writeCommand(ctx, id, userMessage{
		UUID:    uuid,
		Type:    "user",
		Message: userMessageBody{Role: "user", Content: content},
	}, ""); err != nil {
		if errors.Is(err, keeper.ErrUncertain) {
			// The keeper may have taken it: count it as sent (the CLI's echo
			// will say; EventSent comes from the journal if it landed), and
			// tell the caller not to send it again.
			c.turnMu.Lock()
			c.announced = seq
			c.turnCond.Broadcast()
			c.turnMu.Unlock()
			return fmt.Errorf("%w: %w", ErrMaybeSent, err)
		}
		if c.kept && errors.Is(err, keeper.ErrRecorded) {
			return err // journaled: its done record takes it back, once
		}
		c.turnMu.Lock()
		c.sent--

		if c.echoing {
			c.busy.Store(c.open || c.taken < c.sent)
		} else {
			c.busy.Store(steer)
		}
		c.turnCond.Broadcast() // a reader waiting for this EventSent stops waiting
		c.turnMu.Unlock()
		return err
	}
	if !c.kept { // a kept process's EventSent comes from its journal line
		c.enqueue(Event{Kind: EventSent, Text: summary, Steer: steer})
	}
	c.turnMu.Lock()
	c.announced = seq
	c.turnCond.Broadcast()
	c.turnMu.Unlock()
	return nil
}

// Done is closed when the claude process has exited.
func (c *Client) Done() <-chan struct{} { return c.done }

// Busy reports whether a turn is running or a sent message waits for one:
// some message has not been answered by a result yet, or the CLI runs a
// turn of its own (after a background task ended).
func (c *Client) Busy() bool { return c.busy.Load() }

// Tasks returns the background tasks running now (sub-agents the agent
// started, shell commands moved to the background), as their task_started
// lines said, oldest first. A turn can end while they run; the CLI then
// starts a turn by itself when one ends. See claudecli.TaskEvent.
func (c *Client) Tasks() []claudecli.TaskEvent {
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	return slices.Clone(c.tasks)
}

// Active reports whether the agent is doing anything: Busy, or a background
// task runs. Closing stdin of an active process makes the CLI wait for its
// tasks (and the turn it starts after them) before it exits.
func (c *Client) Active() bool {
	// Both under turnMu, where the read loop changes them together.
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	return c.busy.Load() || len(c.tasks) > 0
}

// StopTask stops one background task (control request stop_task). The CLI
// reports it ended (killed / stopped) and then starts a turn by itself to
// tell the agent (verified on 2.1.352). An unknown id is not an error.
func (c *Client) StopTask(ctx context.Context, taskID string) error {
	_, err := c.sendControl(ctx, "stop_task", map[string]any{"task_id": taskID})
	return err
}

// ErrMaybeSent: the message may have reached the agent (a kept process lost
// the answer to the write). It is counted as sent; do not send it again.
var ErrMaybeSent = errors.New("client: message may have been sent")
