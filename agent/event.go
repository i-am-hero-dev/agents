// Package agent is the provider-neutral core: the Session interface every
// agent provider implements (providers/claude today), the Event it reports,
// the numbered EventLog a reconnecting UI resumes from, message Parts,
// Approvals, and the Capabilities a provider declares.
//
// Orchestration (host, flow) reads Capabilities, never a provider's name.
// Nothing here imports a provider.
//
// Other agents can plug in as providers. An ACP (agentclientprotocol.com)
// client provider would cover any ACP agent with one driver:
// session/update → Event, session/request_permission → Approval,
// session/cancel → Interrupt. Not built on purpose (2026-12): no agent in
// use needs it.
package agent

import (
	"encoding/json"
	"time"
)

// EventKind names what an Event reports. The set is stable: a UI may switch
// on it, and an unknown kind should be shown raw or skipped.
type EventKind string

const (
	// EventSent: a user message was written to the agent (Text).
	EventSent EventKind = "sent"
	// EventAccepted: the agent took a sent message into a turn (Text);
	// Steer is true when it joined the running turn.
	EventAccepted EventKind = "accepted"
	// EventText: assistant text (Text).
	EventText EventKind = "text"
	// EventToolUse / EventToolResult: a tool call and its result (Tool).
	EventToolUse    EventKind = "tool_use"
	EventToolResult EventKind = "tool_result"
	// EventTurnEnd: a turn ended (Turn).
	EventTurnEnd EventKind = "turn_end"
	// EventApproval: the agent waits for a decision (Approval); answer it
	// with Session.Approve and its Approval.ID.
	EventApproval EventKind = "approval"
	// EventApprovalDone: that request is settled (Approval.Outcome).
	EventApprovalDone EventKind = "approval_done"
	// EventStarted / EventStopped / EventExited: the agent process started
	// (Resumed), is being stopped on purpose (Text: idle, release, close),
	// or ended (Err).
	EventStarted EventKind = "started"
	EventStopped EventKind = "stopped"
	EventExited  EventKind = "exited"
	// EventTask: a background task of the agent (a sub-agent it started)
	// started, made progress or ended (Task). A turn can end while tasks
	// run; the session stays busy until they end.
	EventTask EventKind = "task"
	// EventGoal: the agent was given a version of the session's goal (Goal).
	EventGoal EventKind = "goal"
	// EventOther: a provider line with no neutral kind; see Raw.
	EventOther EventKind = "other"
)

// Event is one entry of a session's event stream. It round-trips through
// JSON, so it can be sent to a UI or written to disk as is.
type Event struct {
	// Seq is set by the EventLog: 1, 2, 3... per session, never reused.
	Seq      int64       `json:"seq"`
	Time     time.Time   `json:"time"`
	Kind     EventKind   `json:"kind"`
	Text     string      `json:"text,omitempty"`
	Steer    bool        `json:"steer,omitempty"`
	Resumed  bool        `json:"resumed,omitempty"`
	Tool     *ToolCall   `json:"tool,omitempty"`
	Approval *Approval   `json:"approval,omitempty"`
	Turn     *TurnResult `json:"turn,omitempty"`
	Task     *Task       `json:"task,omitempty"`
	// Goal is set on EventGoal: the version and how it was given.
	Goal *GoalApplied `json:"goal,omitempty"`
	// Agent is set on events that come from a sub-agent (text, tool calls):
	// which one. Nil for the main agent.
	Agent *AgentRef `json:"agent,omitempty"`
	Err   string    `json:"error,omitempty"`
	// Detached (EventExited): only the host's connection to the agent
	// ended (Capabilities.Keep); the agent may run on, and a take-over
	// reaches it again. Nothing is to be retried.
	Detached bool `json:"detached,omitempty"`
	// Raw is the provider's own record of the event (for Claude: the
	// stream-json line), for a UI that wants more than the neutral fields.
	Raw json.RawMessage `json:"raw,omitempty"`
	// Source names where the event came from when the agent runs behind a
	// keeper: the same Source is the same event, also when a later host
	// replays it. A consumer deduplicates by it and commits it (Host.Commit).
	Source *Source `json:"source,omitempty"`
}

// Source is an event's place in a keeper's journal: the keeper, the line's
// seq, and which of the events made from that line (Part, from 0).
type Source struct {
	Keeper string `json:"keeper"`
	Seq    int64  `json:"seq"`
	Part   int    `json:"part,omitempty"`
}

// ToolCall is a tool call (EventToolUse) or its result (EventToolResult).
type ToolCall struct {
	ID      string          `json:"id"`
	Name    string          `json:"name,omitempty"`
	Input   json.RawMessage `json:"input,omitempty"`
	Output  string          `json:"output,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

// Approval is a request for a decision: may a tool run, or an answer to a
// question the agent asked.
type Approval struct {
	ID   string `json:"id"` // what Session.Approve takes
	Tool string `json:"tool"`
	// AgentID names the sub-agent that asks (Task.ID); empty for the main
	// agent.
	AgentID     string          `json:"agent_id,omitempty"`
	Description string          `json:"description,omitempty"`
	Input       json.RawMessage `json:"input,omitempty"`
	// Outcome is set on EventApprovalDone: allow, deny, timeout, cancelled
	// or error. Never allow unless someone answered allow.
	Outcome string `json:"outcome,omitempty"`
	Message string `json:"message,omitempty"`
}

// TurnResult closes a turn.
type TurnResult struct {
	IsError bool `json:"is_error,omitempty"`
	// CostUSD is what this turn cost (not the process's running total).
	CostUSD float64 `json:"cost_usd,omitempty"`
	Model   string  `json:"model,omitempty"`
	Text    string  `json:"text,omitempty"`
	// Tokens of this turn, as the provider reports them.
	InputTokens      int `json:"input_tokens,omitempty"`
	OutputTokens     int `json:"output_tokens,omitempty"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// size is a rough byte count of an event, for the log's size bound.
func (e *Event) size() int {
	n := 64 + len(e.Text) + len(e.Err) + len(e.Raw)
	if e.Tool != nil {
		n += len(e.Tool.ID) + len(e.Tool.Name) + len(e.Tool.Input) + len(e.Tool.Output)
	}
	if e.Approval != nil {
		n += len(e.Approval.ID) + len(e.Approval.Tool) + len(e.Approval.AgentID) + len(e.Approval.Description) + len(e.Approval.Input) + len(e.Approval.Message)
	}
	if e.Task != nil {
		t := e.Task
		n += len(t.ID) + len(t.ToolUseID) + len(t.ParentID) + len(t.Agent) + len(t.Description) + len(t.Status) + len(t.Summary) + len(t.LastTool)
	}
	if e.Agent != nil {
		n += len(e.Agent.ID) + len(e.Agent.ToolUseID)
	}
	if e.Turn != nil {
		n += len(e.Turn.Model) + len(e.Turn.Text)
	}
	return n
}

// AgentRef names the sub-agent an event came from.
type AgentRef struct {
	ID string `json:"id"` // = Task.ID of the task that runs it
	// ToolUseID is the main agent's tool call that started it.
	ToolUseID string `json:"tool_use_id,omitempty"`
}

// Task is a background task of the agent: a sub-agent it started.
type Task struct {
	ID        string `json:"id"`
	ToolUseID string `json:"tool_use_id,omitempty"` // the call that started it
	// ParentID is set on a task a sub-agent runs (its shell command): that
	// sub-agent's Task.ID.
	ParentID string `json:"parent_id,omitempty"`
	// Agent is the sub-agent's type, Description what it was asked to do.
	Agent       string `json:"agent,omitempty"`
	Description string `json:"description,omitempty"`
	Background  bool   `json:"background,omitempty"`
	// Status: running, or how it ended: completed, stopped, failed.
	Status string `json:"status"`
	// Summary is its last words, on the event that ends it.
	Summary string `json:"summary,omitempty"`
	// Progress, on running events.
	LastTool string `json:"last_tool,omitempty"`
	Tokens   int    `json:"tokens,omitempty"`
	ToolUses int    `json:"tool_uses,omitempty"`
}

// TaskRunning is Task.Status while it runs.
const TaskRunning = "running"
