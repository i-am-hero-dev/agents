// Package hosttest is an in-memory agent.Session for tests of code that
// drives sessions (a host, a web handler), with no agent process.
//
// The fake agent answers a message at once: "accepted", a text "echo: <msg>"
// and a turn end. A message that starts with "tool " asks for approval of a
// tool named after it ("tool Bash ls" asks for Bash); allowed, it emits a
// tool call and its result, denied it says so. Either way the turn then ends.
//
// A message that contains "background task" starts a background task (a
// sub-agent) and ends the turn while it runs: State stays busy until the
// task ends by StopTask (stopped), Interrupt or Stop (stopped) or
// FinishTask (completed). StopTask and FinishTask are followed by a turn of
// the agent's own, as a real agent tells itself that a task ended.
package hosttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/i-am-hero-dev/agents/agent"
)

// Session is the fake. Create it with New.
type Session struct {
	id        string
	log       *agent.EventLog
	approvals agent.Approvals

	mu       sync.Mutex
	state    agent.State
	n        int // approval ids
	turns    sync.WaitGroup
	turnCtx  context.Context // shared by running turns; Interrupt cancels it
	cancel   context.CancelFunc
	heldBy   *string // shared "lock"; non-nil and != id = held
	model    string
	mode     string
	cost     float64 // per turn
	spent    float64
	stopping bool         // stop runs: no new turn may start
	crashed  bool         // Crash runs: turns end with no further event
	running  int          // turns not yet ended
	tasks    []agent.Task // background tasks running
	goal     agent.GoalState
	Messages []string // what was sent, in order (read under Lock)
}

// New returns an idle fake session.
func New(id string) *Session {
	return &Session{id: id, log: agent.NewEventLog(0, 0), state: agent.StateIdle}
}

// HoldBy makes the session held by someone else until Free (as a terminal
// holding the lock would).
func (s *Session) HoldBy(who string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldBy = &who
	if s.state != agent.StateClosed {
		s.state = agent.StateHeld
	}
}

// Free drops the outside hold.
func (s *Session) Free() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldBy = nil
}

// Lock and Unlock guard Messages.
func (s *Session) Lock()   { s.mu.Lock() }
func (s *Session) Unlock() { s.mu.Unlock() }

func (s *Session) ID() string { return s.id }

// Capabilities: the fake does everything a Session can.
func (s *Session) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		Resume: true, Images: true, FileRefs: true, Steer: true,
		SetModel: true, SetPermissionMode: true, Compact: true,
		Approvals: true, Tasks: true, Release: true, Cost: true,
		GoalAtLaunch: true, GoalLive: true,
	}
}
func (s *Session) Log() *agent.EventLog      { return s.log }
func (s *Session) Pending() []agent.Approval { return s.approvals.List() }

func (s *Session) State() agent.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *Session) Events(ctx context.Context, after int64) (<-chan agent.Event, error) {
	return s.log.Follow(ctx, after)
}

func (s *Session) heldErr() error {
	if s.heldBy != nil {
		return fmt.Errorf("%w: by %s", agent.ErrHeld, *s.heldBy)
	}
	return nil
}

// start makes the fake "process" live. Callers hold mu.
func (s *Session) start() error {
	switch s.state {
	case agent.StateClosed:
		return errors.New("hosttest: session is closed")
	case agent.StateLive, agent.StateBusy:
		return nil
	}
	if err := s.heldErr(); err != nil {
		s.state = agent.StateHeld
		return err
	}
	s.state = agent.StateLive
	s.log.Append(agent.Event{Kind: agent.EventStarted})
	s.applyGoal(agent.GoalBySystemPrompt)
	return nil
}

// applyGoal gives the fake agent a goal it does not have yet. Callers hold mu.
func (s *Session) applyGoal(by agent.GoalMethod) {
	if !s.goal.Pending() {
		return
	}
	s.goal.Applied = agent.GoalApplied{Version: s.goal.Desired.Version, Method: by}
	a := s.goal.Applied
	s.log.Append(agent.Event{Kind: agent.EventGoal, Goal: &a})
}

// SetGoal stores the goal; the next start, or the next message that begins
// a turn, gives it to the fake agent.
func (s *Session) SetGoal(_ context.Context, g agent.Goal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goal.Set(g)
}

func (s *Session) Goal() agent.GoalState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goal
}

func (s *Session) Send(ctx context.Context, text string) error {
	return s.send(ctx, text)
}

// MaxImageBytes is the fake's limit per image.
const MaxImageBytes = 1 << 20

// SendParts checks the parts like a real provider would (one field per part,
// a non-empty image of at most MaxImageBytes) and sends a text summary:
// the text, "@file", "[image <type> <n> bytes]".
func (s *Session) SendParts(ctx context.Context, parts []agent.Part) error {
	if len(parts) == 0 {
		return &agent.InputError{Part: -1, Reason: "no parts"}
	}
	var sum []string
	for i, p := range parts {
		n := 0
		for _, set := range []bool{p.Text != "", p.Image != nil, p.File != ""} {
			if set {
				n++
			}
		}
		switch {
		case n != 1:
			return &agent.InputError{Part: i, Reason: "set exactly one of Text, Image, File"}
		case p.Text != "":
			sum = append(sum, p.Text)
		case p.File != "":
			sum = append(sum, "@"+p.File)
		case len(p.Image.Data) == 0 || len(p.Image.Data) > MaxImageBytes:
			return &agent.InputError{Part: i, Reason: fmt.Sprintf("image of %d bytes", len(p.Image.Data))}
		default:
			sum = append(sum, fmt.Sprintf("[image %s %d bytes]", p.Image.MediaType, len(p.Image.Data)))
		}
	}
	return s.send(ctx, strings.Join(sum, " "))
}

func (s *Session) send(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return errors.New("hosttest: session is stopping")
	}
	if err := s.start(); err != nil {
		return err
	}
	steer := s.state == agent.StateBusy
	s.Messages = append(s.Messages, text)
	s.log.Append(agent.Event{Kind: agent.EventSent, Text: text, Steer: steer})
	if !steer {
		s.applyGoal(agent.GoalByGuidance)
	}
	s.state = agent.StateBusy
	s.running++
	if s.turnCtx == nil {
		s.turnCtx, s.cancel = context.WithCancel(context.Background())
	}
	s.turns.Add(1)
	go s.turn(s.turnCtx, text)
	return nil
}

func (s *Session) turn(ctx context.Context, text string) {
	defer s.turns.Done()
	s.log.Append(agent.Event{Kind: agent.EventAccepted, Text: text})
	if tool, ok := strings.CutPrefix(text, "tool "); ok {
		name, _, _ := strings.Cut(tool, " ")
		s.mu.Lock()
		s.n++
		a := agent.Approval{ID: fmt.Sprintf("req-%d", s.n), Tool: name, Input: json.RawMessage(`{}`)}
		s.mu.Unlock()
		d, err := s.approvals.Wait(ctx, a, func() {
			s.log.Append(agent.Event{Kind: agent.EventApproval, Approval: &a})
		})
		done := a
		switch {
		case err != nil:
			done.Outcome, done.Message = "cancelled", err.Error()
		case d.Allow:
			done.Outcome = "allow"
		default:
			done.Outcome, done.Message = "deny", d.Message
		}
		s.log.Append(agent.Event{Kind: agent.EventApprovalDone, Approval: &done})
		if s.isCrashed() {
			return
		}
		if done.Outcome == "allow" {
			call := &agent.ToolCall{ID: a.ID, Name: name, Input: a.Input}
			s.log.Append(agent.Event{Kind: agent.EventToolUse, Tool: call})
			s.log.Append(agent.Event{Kind: agent.EventToolResult, Tool: &agent.ToolCall{ID: a.ID, Output: "ran " + name}})
		} else {
			s.log.Append(agent.Event{Kind: agent.EventText, Text: "not allowed: " + done.Message})
		}
	} else if tool, ok := strings.CutPrefix(text, "hang "); ok {
		// A tool call that never returns: it starts and waits until the
		// turn is interrupted or the fake process crashes.
		s.mu.Lock()
		s.n++
		id := fmt.Sprintf("call-%d", s.n)
		s.mu.Unlock()
		name, arg, _ := strings.Cut(tool, " ")
		in, _ := json.Marshal(map[string]string{"command": arg})
		s.log.Append(agent.Event{Kind: agent.EventToolUse, Tool: &agent.ToolCall{ID: id, Name: name, Input: in}})
		<-ctx.Done()
		if s.isCrashed() {
			return
		}
		s.log.Append(agent.Event{Kind: agent.EventToolResult, Tool: &agent.ToolCall{ID: id, Output: "interrupted", IsError: true}})
	} else if text == "quiet" {
		// A turn that makes no progress until it is interrupted.
		<-ctx.Done()
		if s.isCrashed() {
			return
		}
	} else if strings.Contains(text, "background task") {
		s.mu.Lock()
		if ctx.Err() != nil { // interrupted before the task started: it never runs
			s.mu.Unlock()
			s.endTurn(true, "echo: "+text)
			return
		}
		s.n++
		t := agent.Task{ID: fmt.Sprintf("task-%d", s.n), ToolUseID: fmt.Sprintf("call-%d", s.n), Agent: "general-purpose",
			Description: text, Background: true, Status: agent.TaskRunning}
		s.tasks = append(s.tasks, t)
		s.mu.Unlock()
		s.log.Append(agent.Event{Kind: agent.EventToolUse, Tool: &agent.ToolCall{ID: t.ToolUseID, Name: "Agent"}})
		s.log.Append(agent.Event{Kind: agent.EventTask, Task: &t})
		s.log.Append(agent.Event{Kind: agent.EventToolResult, Tool: &agent.ToolCall{ID: t.ToolUseID, Output: "started " + t.ID}})
		s.log.Append(agent.Event{Kind: agent.EventText, Text: "echo: " + text})
	} else {
		s.log.Append(agent.Event{Kind: agent.EventText, Text: "echo: " + text})
	}
	s.endTurn(ctx.Err() != nil, "echo: "+text)
}

// endTurn logs a turn end; the session stays busy while turns or tasks run.
func (s *Session) endTurn(isErr bool, text string) {
	s.mu.Lock()
	model, cost := s.model, s.cost
	s.spent += cost
	s.mu.Unlock()
	s.log.Append(agent.Event{Kind: agent.EventTurnEnd, Turn: &agent.TurnResult{IsError: isErr, Text: text, Model: model, CostUSD: cost}})
	s.mu.Lock()
	s.running--
	s.settle()
	s.mu.Unlock()
}

// settle makes a busy session live once no turn and no task runs. Callers
// hold mu.
func (s *Session) settle() {
	if s.state == agent.StateBusy && s.running == 0 && len(s.tasks) == 0 {
		s.state = agent.StateLive
	}
}

// Tasks lists the background tasks running now.
func (s *Session) Tasks() []agent.Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tasks)
}

// StopTask stops a task; the agent then takes a turn of its own.
func (s *Session) StopTask(_ context.Context, id string) error {
	s.endTask(id, "stopped", "", true)
	return nil
}

// FinishTask ends a task as completed with summary as its last words; the
// agent then takes a turn of its own.
func (s *Session) FinishTask(id, summary string) {
	s.endTask(id, "completed", summary, true)
}

// endTask ends a running task: an EventTask with status, then, with ownTurn,
// a turn of the agent's own.
func (s *Session) endTask(id, status, summary string, ownTurn bool) {
	s.mu.Lock()
	i := slices.IndexFunc(s.tasks, func(t agent.Task) bool { return t.ID == id })
	if i < 0 {
		s.mu.Unlock()
		return
	}
	t := s.tasks[i]
	s.tasks = slices.Delete(s.tasks, i, i+1)
	if ownTurn {
		s.running++ // the turn below; keeps the session busy until it ends
	}
	s.mu.Unlock()
	t.Status, t.Summary = status, summary
	s.log.Append(agent.Event{Kind: agent.EventTask, Task: &t})
	if ownTurn {
		s.log.Append(agent.Event{Kind: agent.EventText, Text: "task " + t.ID + " " + status})
		s.endTurn(false, "task "+t.ID+" "+status)
		return
	}
	s.mu.Lock()
	s.settle()
	s.mu.Unlock()
}

// Interrupt stops the running turn and every background task.
func (s *Session) Interrupt(context.Context) error {
	s.mu.Lock()
	// Cancel under mu: a turn registers its task under mu after checking its
	// context, so it either sees the cancel or its task is in the list below.
	if s.cancel != nil {
		s.cancel()
	}
	s.turnCtx, s.cancel = nil, nil
	var ids []string
	for _, t := range s.tasks {
		ids = append(ids, t.ID)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.endTask(id, "stopped", "", false)
	}
	return nil
}

func (s *Session) SpentUSD() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spent
}

// SetTurnCost makes every turn report this cost.
func (s *Session) SetTurnCost(usd float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cost = usd
}

// Modes are the permission modes the fake accepts.
var Modes = []string{"acceptEdits", "auto", "bypassPermissions", "default", "dontAsk", "plan"}

func (s *Session) SetModel(_ context.Context, model string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.model = model
	return nil
}

func (s *Session) SetPermissionMode(_ context.Context, mode string) error {
	if !slices.Contains(Modes, mode) {
		return fmt.Errorf("hosttest: unknown permission mode %q", mode)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode = mode
	return nil
}

// Mode is the permission mode last set.
func (s *Session) Mode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode
}

func (s *Session) Compact(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.start(); err != nil {
		return err
	}
	s.log.Append(agent.Event{Kind: agent.EventOther, Text: "compacted"})
	return nil
}

func (s *Session) Approve(_ context.Context, id string, d agent.Decision) error {
	return s.approvals.Answer(id, d)
}

// stop ends a running turn and the fake process. No turn starts meanwhile,
// so the wait for the running ones ends.
func (s *Session) stop(why string, next agent.State) {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	_ = s.Interrupt(context.Background())
	s.turns.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopping = false
	if s.state == agent.StateLive || s.state == agent.StateBusy {
		s.log.Append(agent.Event{Kind: agent.EventStopped, Text: why})
		s.log.Append(agent.Event{Kind: agent.EventExited})
	}
	s.state = next
}

func (s *Session) Stop(context.Context) error {
	s.mu.Lock()
	live := s.state == agent.StateLive || s.state == agent.StateBusy
	s.mu.Unlock()
	if live {
		s.stop("stop", agent.StateIdle)
	}
	return nil
}

func (s *Session) Release(context.Context) error {
	s.stop("release", agent.StateReleased)
	return nil
}

func (s *Session) Reacquire(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == agent.StateHeld || s.state == agent.StateReleased {
		s.state = agent.StateIdle
	}
	return s.start()
}

func (s *Session) Close() error {
	if s.State() == agent.StateClosed {
		return nil
	}
	s.stop("close", agent.StateClosed)
	s.log.Close()
	return nil
}

var (
	_ agent.Session = (*Session)(nil)
	_ agent.Goals   = (*Session)(nil)
)

func (s *Session) isCrashed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.crashed
}

// Crash kills the fake process as a crash would: running turns end with no
// turn end (an approval it waited on is cancelled), and EventExited carries
// err. Its background tasks die with it.
func (s *Session) Crash(err string) {
	s.mu.Lock()
	s.crashed = true
	if s.cancel != nil {
		s.cancel()
	}
	s.turnCtx, s.cancel = nil, nil
	s.mu.Unlock()
	s.turns.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.crashed = false
	s.running, s.tasks = 0, nil
	s.log.Append(agent.Event{Kind: agent.EventExited, Err: err})
	s.state = agent.StateIdle
}
