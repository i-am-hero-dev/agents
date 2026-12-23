// Package claudehost adapts a client.Session (one Claude conversation kept
// open across processes) to agent.Session, the provider-neutral interface a
// session host drives. Events become host.Events in the session's
// agent.EventLog; tool approvals wait for agent.Session.Approve, addressed by
// the CLI's control request id.
package claudehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/transport"

	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
	"github.com/i-am-hero-dev/agents/providers/claude/client"
)

// Config opens a session. CanUseTool and OnAskUser must be nil: approvals go
// through Session.Approve (an AskUserQuestion arrives as an approval of that
// tool; answer it with Decision.Input = its input plus "answers"). OnEvent,
// if set, still gets every client.Event.
type Config struct {
	client.SessionConfig
	// LogEvents and LogBytes bound the event log (0 = host defaults).
	LogEvents, LogBytes int

	// Open refuses a transport that cannot resume a conversation in a later
	// process (transport.Capabilities.Resume), because a host restarts
	// agents with --resume. AllowNoResume opens it anyway: every restart
	// then starts the conversation over.
	AllowNoResume bool
	// Counted is, per keeper (KeeperID), the journal seq of the last turn
	// result whose cost an earlier host already counted (agent.Spec.Counted,
	// from SpentMark): a replayed result up to it is not counted again.
	Counted map[string]int64

	// With LockDir empty the session is locked next to its transcript
	// (Capabilities.TranscriptDir), when that is on this machine. NoLock
	// turns that off.
	NoLock bool
}

// Session is a Claude session behind agent.Session.
type Session struct {
	cs        *client.Session
	log       *agent.EventLog
	approvals agent.Approvals
	onEvent   func(client.Event)
	resume    bool   // the transport resumes a conversation in a later process
	kept      bool   // SessionConfig.Keeper: the agent outlives this host
	transport string // its type, for errors

	mu       sync.Mutex
	released bool  // Release was called and nothing took it back yet
	held     bool  // the last start found the session held elsewhere
	failed   error // the last start failed for another reason
	closed   bool

	// procs: per process of the session (client.Event.Proc), under mu. The
	// last events of a process that ended can come after its successor
	// started, so each counts its own cost. Kept after the exit (a few per
	// restart), so Stop can wait for any of them.
	procs map[int]*proc

	spentMu sync.Mutex
	spent   float64          // sum of turn costs
	counted map[string]int64 // per keeper: seq of the last result counted (from Config.Counted, then this host)
}

var (
	_ agent.Session = (*Session)(nil)
	_ agent.Goals   = (*Session)(nil)
)

type proc struct {
	model  string        // of its last assistant message, for TurnResult.Model
	cost   float64       // its total_cost_usd so far
	exited chan struct{} // closed once its EventExited went through emit
	// seq is the last journal line events were made from, parts how many: a
	// goal's event comes from the same line as the text that proved it, and
	// two events may not share a Source.
	seq   int64
	parts int
}

// Open creates the session; the claude process starts on the first Send or
// Reacquire. ApprovalTimeout 0 means no bound here (a person may answer
// hours later); set it to deny after a while instead.
func Open(cfg Config) (*Session, error) {
	sc := cfg.SessionConfig
	if sc.Keeper != nil && !transport.CanKeep(sc.Transport) {
		return nil, &agent.UnsupportedError{Transport: fmt.Sprintf("%T", sc.Transport), What: "keep a process across host restarts"}
	}
	if sc.CanUseTool != nil || sc.OnAskUser != nil {
		return nil, errors.New("claudehost: approvals go through Session.Approve; leave CanUseTool and OnAskUser nil")
	}
	caps := Capabilities(sc.Config)
	if !caps.Resume && !cfg.AllowNoResume {
		return nil, &agent.UnsupportedError{Transport: fmt.Sprintf("%T", sc.Transport), What: "resume a conversation in a later process (for a sandbox: add a transport.SessionMount)"}
	}
	if sc.LockDir == "" && !cfg.NoLock {
		sc.LockDir = caps.TranscriptDir
	}
	if sc.ApprovalTimeout == 0 {
		sc.ApprovalTimeout = client.NoTimeout
	}
	if sc.Goal == nil {
		sc.Goal = &agent.GoalState{}
	}
	counted := map[string]int64{}
	for k, v := range cfg.Counted {
		counted[k] = v
	}
	s := &Session{counted: counted, log: agent.NewEventLog(cfg.LogEvents, cfg.LogBytes), onEvent: sc.OnEvent, resume: caps.Resume, kept: sc.Keeper != nil, transport: fmt.Sprintf("%T", sc.Transport)}
	sc.CanUseTool = s.canUseTool
	sc.OnEvent = s.emit
	cs, err := client.OpenSession(sc)
	if err != nil {
		return nil, err
	}
	s.cs = cs
	return s, nil
}

// Client is the underlying client.Session, for what agent.Session does not
// cover (Query, History).
func (s *Session) Client() *client.Session { return s.cs }

func (s *Session) ID() string { return s.cs.ID() }

// Capabilities: the claude CLI does every call of agent.Session; Resume
// comes from the transport (false only when opened with AllowNoResume), and
// Release needs it: a later process must find the conversation.
func (s *Session) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		Resume: s.resume, Images: true, FileRefs: true, Steer: true,
		SetModel: true, SetPermissionMode: true, Compact: true,
		Approvals: true, Tasks: true, Release: s.resume, Cost: true,
		Keep: s.kept, DurableCommandIDs: s.kept,
		GoalAtLaunch: true, GoalLive: true,
	}
}
func (s *Session) Log() *agent.EventLog      { return s.log }
func (s *Session) Pending() []agent.Approval { return s.approvals.List() }

func (s *Session) Events(ctx context.Context, after int64) (<-chan agent.Event, error) {
	return s.log.Follow(ctx, after)
}

// started records how a start (Send, Reacquire) went.
func (s *Session) started(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held, s.failed = false, nil
	switch {
	case err == nil:
		s.released = false
	case errors.Is(err, client.ErrHeldElsewhere):
		s.held = true
		return errors.Join(err, agent.ErrHeld)
	case !s.cs.Running():
		s.failed = err
	}
	return err
}

func (s *Session) Send(ctx context.Context, text string) error {
	return s.started(s.cs.Send(ctx, text))
}

// Capabilities are the transport's (transport.CapabilitiesOf) for this
// config; for a local CLI the transcripts are where its Env puts them
// (HOME or CLAUDE_CONFIG_DIR, transport.LocalTranscripts).
func Capabilities(c client.Config) transport.Capabilities {
	caps := transport.CapabilitiesOf(c.Transport, c.WorkDir)
	if _, local := c.Transport.(transport.Local); c.Transport == nil || local {
		caps.TranscriptDir = transport.LocalTranscripts(c.Env, c.WorkDir)
	}
	return caps
}

func clientParts(parts []agent.Part) []client.Part {
	if parts == nil {
		return nil
	}
	cp := make([]client.Part, len(parts))
	for i, p := range parts {
		cp[i] = client.Part{Text: p.Text, File: p.File}
		if p.Image != nil {
			cp[i].Image = &client.Image{MediaType: p.Image.MediaType, Data: p.Image.Data}
		}
	}
	return cp
}

func (s *Session) SendParts(ctx context.Context, parts []agent.Part) error {
	err := s.cs.SendParts(ctx, clientParts(parts))
	if ie, ok := errors.AsType[*client.InputError](err); ok {
		return &agent.InputError{Part: ie.Part, Reason: ie.Reason}
	}
	return s.started(err)
}

func (s *Session) KeeperID() string { return s.cs.KeeperID() }

func (s *Session) SendCommand(ctx context.Context, cmd agent.Command) (agent.Outcome, error) {
	if !s.kept {
		return agent.Outcome{}, agent.ErrUnsupported
	}
	out, err := s.cs.SendCommand(ctx, cmd.ID, cmd.Keeper, cmd.Text, clientParts(cmd.Parts))
	if ie, ok := errors.AsType[*client.InputError](err); ok {
		return out, &agent.InputError{Part: ie.Part, Reason: ie.Reason}
	}
	if out.Duplicate || errors.Is(err, agent.ErrKeeperChanged) || errors.Is(err, agent.ErrCommandBusy) {
		return out, err
	}
	return out, s.started(err)
}

func (s *Session) InterruptCommand(ctx context.Context, id, expected string) (agent.Outcome, error) {
	return s.cs.InterruptCommand(ctx, id, expected)
}

func (s *Session) CommandOutcome(ctx context.Context, id string) (agent.Outcome, error) {
	return s.cs.CommandOutcome(ctx, id)
}

func (s *Session) Reacquire(ctx context.Context) error {
	return s.started(s.cs.Reacquire(ctx))
}

func (s *Session) Interrupt(ctx context.Context) error { return s.cs.Interrupt(ctx) }

// Tasks lists the sub-agents (and other background tasks) running now.
func (s *Session) Tasks() []agent.Task {
	var out []agent.Task
	for _, t := range s.cs.Tasks() {
		out = append(out, *task(&t))
	}
	return out
}

// StopTask stops one background task (control request stop_task). The CLI
// reports it stopped, then takes a turn of its own to tell the agent.
func (s *Session) StopTask(ctx context.Context, id string) error {
	return s.cs.StopTask(ctx, id)
}

// task maps a claudecli.TaskEvent to a agent.Task.
func task(t *claudecli.TaskEvent) *agent.Task {
	ht := &agent.Task{ID: t.TaskID, ToolUseID: t.ToolUseID, ParentID: t.ParentTaskID, Agent: t.SubagentType, Description: t.Description,
		Background: t.Background, Status: agent.TaskRunning, LastTool: t.LastToolName, Tokens: t.TotalTokens, ToolUses: t.ToolUses}
	if t.Ended() {
		ht.Status, ht.Summary = t.Status, t.Summary
		if ht.Status == "killed" {
			ht.Status = "stopped"
		}
	}
	return ht
}

func (s *Session) SetModel(ctx context.Context, model string) error {
	return s.cs.SetModel(ctx, model)
}

func (s *Session) SetPermissionMode(ctx context.Context, mode string) error {
	return s.cs.SetPermissionMode(ctx, mode)
}

// SetGoal and Goal: see agent.Goals and client.Session.SetGoal.
func (s *Session) SetGoal(ctx context.Context, g agent.Goal) error { return s.cs.SetGoal(ctx, g) }
func (s *Session) Goal() agent.GoalState                           { return s.cs.Goal() }

func (s *Session) Compact(ctx context.Context) error { return s.started(s.cs.Compact(ctx)) }

func (s *Session) SpentUSD() float64 {
	s.spentMu.Lock()
	defer s.spentMu.Unlock()
	return s.spent
}

func (s *Session) Approve(_ context.Context, id string, d agent.Decision) error {
	return s.approvals.Answer(id, d)
}

// Stop stops the agent and returns once the process's last events (the
// interrupted turn's result, with its cost) are in the log, or with ctx's
// error when ctx ends first. An OnEvent that calls Stop waits for ctx.
func (s *Session) Stop(ctx context.Context) error {
	n, err := s.cs.StopProc(ctx) // the process it ended, if any
	if n == 0 {
		return err
	}
	select {
	case <-s.procNum(n).exited:
		return err
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
}

func (s *Session) Release(ctx context.Context) error {
	if !s.resume { // the next holder could not find the conversation
		return &agent.UnsupportedError{Transport: s.transport, What: "hand over a conversation it cannot resume"}
	}
	err := s.cs.Release(ctx)
	s.mu.Lock()
	s.released = true
	s.mu.Unlock()
	return err
}

func (s *Session) Close() error {
	err := s.cs.Close()
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.log.Close()
	return err
}

func (s *Session) State() agent.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return agent.StateClosed
	case s.held:
		return agent.StateHeld
	case s.failed != nil:
		return agent.StateFailed
	case s.cs.Active():
		return agent.StateBusy // a turn, or a background task, runs
	case s.cs.Running():
		return agent.StateLive
	case s.released:
		return agent.StateReleased
	}
	return agent.StateIdle
}

// canUseTool waits for Approve. The approval is published from inside Wait,
// so Approve can never come before it is pending. A timeout or a withdrawn
// request returns an error, which the client turns into a deny.
func (s *Session) canUseTool(ctx context.Context, tool string, input json.RawMessage, pc client.PermissionContext) (client.PermissionResult, error) {
	a := agent.Approval{ID: pc.RequestID, Tool: tool, AgentID: pc.AgentID, Description: pc.Description, Input: input}
	opened := func() { s.log.Append(agent.Event{Kind: agent.EventApproval, Approval: &a}) }
	if s.kept {
		// The approval event comes from the journal (emit), with its
		// Source, and was registered there first; this only waits.
		opened = nil
	}
	d, err := s.approvals.Wait(ctx, a, opened)
	switch {
	case err != nil:
		return client.PermissionResult{}, err
	case !d.Allow:
		msg := d.Message
		if msg == "" {
			msg = "denied by the user"
		}
		return client.Deny(msg), nil
	case len(d.Input) > 0:
		return client.AllowWithInput(d.Input), nil
	}
	return client.Allow(), nil
}

// emit gets the client's events, one at a time (client.Session serializes
// them across processes too).
func (s *Session) emit(e client.Event) {
	p := s.proc(e)
	if e.PriorCost > p.cost {
		p.cost = e.PriorCost // a taken-over process: its earlier turns were counted by an earlier host
	}
	if e.Kind == client.EventStream && e.Stream.IsAssistant() && !e.Stream.IsSubagent() {
		if m := e.Stream.AssistantMessage(); m != nil && m.Model != "" {
			p.model = m.Model
		}
	}
	if s.kept {
		switch e.Kind {
		case client.EventPermission:
			// Registered before it is published: Approve works as soon
			// as a consumer sees it.
			pe := e.Permission
			a := agent.Approval{ID: pe.RequestID, Tool: pe.ToolName, AgentID: pe.AgentID, Description: pe.Description, Input: pe.Input}
			if !e.Settled {
				s.approvals.Open(a)
			}
			s.log.Append(agent.Event{Time: e.Time, Kind: agent.EventApproval, Approval: &a, Source: &agent.Source{Keeper: e.Keeper, Seq: e.Seq}})
		case client.EventPermissionDone:
			s.approvals.Drop(e.Permission.RequestID)
		case client.EventExited:
			s.approvals.DropOpened() // nobody is left to ask
		}
	}
	if e.Seq != p.seq {
		p.seq, p.parts = e.Seq, 0
	}
	for _, he := range Convert(e) {
		if e.Seq > 0 {
			he.Source = &agent.Source{Keeper: e.Keeper, Seq: e.Seq, Part: p.parts}
			p.parts++
		}
		if he.Kind == agent.EventTurnEnd && he.Turn != nil {
			he.Turn.Model = p.model // the model that wrote this turn's last reply
			// The CLI's total_cost_usd runs over the whole process: the
			// turn cost is what it grew by.
			total := he.Turn.CostUSD
			he.Turn.CostUSD = max(total-p.cost, 0)
			p.cost = total
			s.spentMu.Lock()
			if e.Seq == 0 || e.Seq > s.counted[e.Keeper] {
				s.spent += he.Turn.CostUSD
				if e.Seq > 0 {
					s.counted[e.Keeper] = e.Seq
				}
			}
			s.spentMu.Unlock()
		}
		s.log.Append(he)
	}
	if e.Kind == client.EventExited {
		close(p.exited)
	}
	if s.onEvent != nil {
		s.onEvent(e)
	}
}

// proc is the state of the process e came from.
func (s *Session) proc(e client.Event) *proc { return s.procNum(e.Proc) }

// procNum is process n's state, made by whoever asks first (its first
// event, or a Stop that waits for it).
func (s *Session) procNum(n int) *proc {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.procs == nil {
		s.procs = map[int]*proc{}
	}
	p := s.procs[n]
	if p == nil {
		p = &proc{exited: make(chan struct{})}
		s.procs[n] = p
	}
	return p
}

// Convert maps one client.Event to the host events it stands for (an
// assistant line with text and two tool calls is three). EventPermission
// maps to nothing: the session publishes the approval itself once Approve
// can answer it. TurnResult.CostUSD is the CLI's total_cost_usd, which runs
// over the whole process; Session turns it into the turn's own cost.
func Convert(e client.Event) []agent.Event {
	base := agent.Event{Time: e.Time}
	one := func(he agent.Event) []agent.Event {
		he.Time = e.Time
		return []agent.Event{he}
	}
	switch e.Kind {
	case client.EventSent:
		return one(agent.Event{Kind: agent.EventSent, Text: e.Text, Steer: e.Steer})
	case client.EventAccepted:
		return one(agent.Event{Kind: agent.EventAccepted, Text: e.Text, Steer: e.Steer, Raw: raw(e.Stream)})
	case client.EventStarted:
		return one(agent.Event{Kind: agent.EventStarted, Resumed: e.Resumed})
	case client.EventGoal:
		return one(agent.Event{Kind: agent.EventGoal, Goal: e.Goal})
	case client.EventStopped:
		return one(agent.Event{Kind: agent.EventStopped, Text: e.Text})
	case client.EventExited:
		he := agent.Event{Kind: agent.EventExited, Detached: e.Detached}
		if e.Err != nil {
			he.Err = e.Err.Error()
		}
		return one(he)
	case client.EventPermissionDone:
		p := e.Permission
		return one(agent.Event{Kind: agent.EventApprovalDone, Approval: &agent.Approval{
			ID: p.RequestID, Tool: p.ToolName, AgentID: p.AgentID, Description: p.Description, Input: p.Input,
			Outcome: p.Outcome, Message: p.Message,
		}})
	case client.EventStream:
		return convertStream(base, e.Stream)
	}
	return nil
}

func raw(ev *claudecli.StreamEvent) json.RawMessage {
	if ev == nil {
		return nil
	}
	return json.RawMessage(ev.Raw)
}

func convertStream(base agent.Event, ev *claudecli.StreamEvent) []agent.Event {
	base.Raw = raw(ev)
	if ev.IsSubagent() {
		base.Agent = &agent.AgentRef{ID: ev.AgentID, ToolUseID: ev.ParentToolUseID}
	}
	if t := ev.Task(); t != nil && t.Kind != "updated" {
		// task_updated repeats what task_notification says (with the
		// summary): it stays an EventOther, so one task ends once.
		he := base
		he.Kind, he.Task = agent.EventTask, task(t)
		return []agent.Event{he}
	}
	with := func(k agent.EventKind, f func(*agent.Event)) agent.Event {
		he := base
		he.Kind = k
		f(&he)
		return he
	}
	switch {
	case ev.IsResult():
		return []agent.Event{with(agent.EventTurnEnd, func(he *agent.Event) {
			he.Turn = &agent.TurnResult{IsError: ev.IsError, CostUSD: ev.Cost(), Text: ev.Result}
			var u struct {
				Usage *claudecli.MessageUsage `json:"usage"`
			}
			if json.Unmarshal(ev.Raw, &u) == nil && u.Usage != nil {
				he.Turn.InputTokens, he.Turn.OutputTokens = u.Usage.InputTokens, u.Usage.OutputTokens
				he.Turn.CacheReadTokens, he.Turn.CacheWriteTokens = u.Usage.CacheReadInputTokens, u.Usage.CacheCreationInputTokens
			}
		})}
	case ev.Type == "assistant" || ev.Type == "user":
		var m struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(ev.Message, &m) != nil {
			break
		}
		var blocks []claudecli.ContentBlock
		if json.Unmarshal(m.Content, &blocks) != nil && ev.Type == "user" {
			return nil // a plain string: a user message, reported as accepted
		}
		var out []agent.Event
		for _, b := range blocks {
			switch b.Type {
			case claudecli.BlockText:
				if ev.Type == "assistant" && strings.TrimSpace(b.Text) != "" {
					out = append(out, with(agent.EventText, func(he *agent.Event) { he.Text = b.Text }))
				}
			case claudecli.BlockToolUse:
				out = append(out, with(agent.EventToolUse, func(he *agent.Event) {
					he.Tool = &agent.ToolCall{ID: b.ID, Name: b.Name, Input: b.Input}
				}))
			case claudecli.BlockToolResult:
				out = append(out, with(agent.EventToolResult, func(he *agent.Event) {
					he.Tool = &agent.ToolCall{ID: b.ToolUseID, Output: resultText(b.Content), IsError: b.IsError}
				}))
			}
		}
		if out != nil {
			return out
		}
		if ev.Type == "user" {
			return nil // nothing a UI shows (an echo is EventAccepted)
		}
	}
	return []agent.Event{with(agent.EventOther, func(*agent.Event) {})}
}

// resultText is a tool_result's content: a string, or text blocks.
func resultText(c json.RawMessage) string {
	var s string
	if json.Unmarshal(c, &s) == nil {
		return s
	}
	var blocks []claudecli.ContentBlock
	_ = json.Unmarshal(c, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == claudecli.BlockText {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// TakeOver attaches to the agent an earlier host left running behind its
// keeper (agent.Keeper); false when there is none.
func (s *Session) TakeOver(ctx context.Context) (bool, error) {
	ok, err := s.cs.TakeOver(ctx)
	if ok {
		return ok, s.started(err)
	}
	if errors.Is(err, client.ErrHeldElsewhere) {
		err = errors.Join(err, agent.ErrHeld)
	}
	return ok, err
}

// Detach leaves a kept agent running for a later host (agent.Keeper).
func (s *Session) Detach(ctx context.Context) error { return s.cs.Detach(ctx) }

// CommittedFrom is SessionConfig.Committed for the Source a host committed
// (agent.Spec.Committed): the line before it, since only some of the events
// made from the committed line may have been handled; the consumer drops
// the repeated ones by Source.
func CommittedFrom(src *agent.Source) func() (keeperID string, seq int64) {
	return func() (string, int64) {
		if src == nil {
			return "", 0
		}
		return src.Keeper, src.Seq - 1
	}
}

// SpentMark is SpentUSD together with, per keeper, the seq of the last
// result it counts, read at once: a host saves both (agent.Spec.Counted) so
// a replayed result is never counted twice.
func (s *Session) SpentMark() (float64, map[string]int64) {
	s.spentMu.Lock()
	defer s.spentMu.Unlock()
	m := make(map[string]int64, len(s.counted))
	for k, v := range s.counted {
		m[k] = v
	}
	return s.spent, m
}
