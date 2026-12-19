package host

import "github.com/i-am-hero-dev/agents/agent"

// The provider-neutral session types live in package agent. These names
// keep code written against host compiling; new code uses agent directly.

type (
	// Deprecated: use agent.Session.
	Session = agent.Session
	// Deprecated: use agent.Capabilities.
	Capabilities = agent.Capabilities
	// Deprecated: use agent.State.
	State = agent.State
	// Deprecated: use agent.Decision.
	Decision = agent.Decision
	// Deprecated: use agent.UnsupportedError.
	UnsupportedError = agent.UnsupportedError
	// Deprecated: use agent.Event.
	Event = agent.Event
	// Deprecated: use agent.EventKind.
	EventKind = agent.EventKind
	// Deprecated: use agent.ToolCall.
	ToolCall = agent.ToolCall
	// Deprecated: use agent.Approval.
	Approval = agent.Approval
	// Deprecated: use agent.TurnResult.
	TurnResult = agent.TurnResult
	// Deprecated: use agent.AgentRef.
	AgentRef = agent.AgentRef
	// Deprecated: use agent.Task.
	Task = agent.Task
	// Deprecated: use agent.EventLog.
	EventLog = agent.EventLog
	// Deprecated: use agent.GapError.
	GapError = agent.GapError
	// Deprecated: use agent.Part.
	Part = agent.Part
	// Deprecated: use agent.Image.
	Image = agent.Image
	// Deprecated: use agent.InputError.
	InputError = agent.InputError
	// Deprecated: use agent.Approvals.
	Approvals = agent.Approvals
)

// Deprecated: use the constants of package agent.
const (
	StateIdle     = agent.StateIdle
	StateLive     = agent.StateLive
	StateBusy     = agent.StateBusy
	StateReleased = agent.StateReleased
	StateHeld     = agent.StateHeld
	StateFailed   = agent.StateFailed
	StateClosed   = agent.StateClosed

	EventSent         = agent.EventSent
	EventAccepted     = agent.EventAccepted
	EventText         = agent.EventText
	EventToolUse      = agent.EventToolUse
	EventToolResult   = agent.EventToolResult
	EventTurnEnd      = agent.EventTurnEnd
	EventApproval     = agent.EventApproval
	EventApprovalDone = agent.EventApprovalDone
	EventStarted      = agent.EventStarted
	EventStopped      = agent.EventStopped
	EventExited       = agent.EventExited
	EventTask         = agent.EventTask
	EventOther        = agent.EventOther

	TaskRunning = agent.TaskRunning
)

// Deprecated: use the errors of package agent (the same values).
var (
	ErrUnknownApproval = agent.ErrUnknownApproval
	ErrUnsupported     = agent.ErrUnsupported
	ErrHeld            = agent.ErrHeld
	ErrGap             = agent.ErrGap
	ErrLogClosed       = agent.ErrLogClosed
	ErrInvalidInput    = agent.ErrInvalidInput
)

// NewEventLog is agent.NewEventLog.
//
// Deprecated: use agent.NewEventLog.
func NewEventLog(maxCount, maxBytes int) *EventLog { return agent.NewEventLog(maxCount, maxBytes) }
