package agent

import "context"

// Capabilities is what a session's provider (and the transport it runs on)
// can do. Orchestration decides by these flags, never by a provider's name:
// a UI offers a model switch only for a session with SetModel, a scheduler
// picks a provider with Tasks for work that fans out to sub-agents.
//
// A false flag means the matching Session call returns an error wrapping
// ErrUnsupported (or, for Images/FileRefs, an *InputError). The zero value
// claims nothing.
type Capabilities struct {
	// Resume: a later process continues the conversation, so Stop, idle
	// eviction and a host restart keep it.
	Resume bool `json:"resume"`
	// Images: SendParts takes Image parts. FileRefs: SendParts takes File
	// parts (the provider reads the file itself).
	Images   bool `json:"images"`
	FileRefs bool `json:"file_refs"`
	// Steer: a message sent while a turn runs is folded into that turn
	// (EventAccepted with Steer) instead of waiting for it to end.
	Steer bool `json:"steer"`
	// SetModel, SetPermissionMode, Compact: the calls of the same name work.
	SetModel          bool `json:"set_model"`
	SetPermissionMode bool `json:"set_permission_mode"`
	Compact           bool `json:"compact"`
	// Approvals: the agent can ask before using a tool (EventApproval) and
	// waits for Approve. Whether it asks depends on the permission mode.
	Approvals bool `json:"approvals"`
	// Tasks: the agent runs background tasks (sub-agents) that Tasks lists
	// and StopTask stops.
	Tasks bool `json:"tasks"`
	// Release: Release/Reacquire hand the session to another holder (e.g.
	// a terminal) and back, the conversation kept. Needs Resume.
	Release bool `json:"release"`
	// Cost: TurnResult.CostUSD and SpentUSD are filled in.
	Cost bool `json:"cost"`
	// Keep: the agent runs behind a keeper and outlives its host. The
	// session implements Keeper; a host detaches it at Shutdown instead of
	// stopping it, and takes it over when it starts again. Its events carry
	// a Source.
	Keep bool `json:"keep"`
	// DurableCommandIDs: Commands deduplicates IDs for the lifetime of
	// the named keeper, including across host restarts.
	DurableCommandIDs bool `json:"durable_command_ids,omitempty"`
	// GoalAtLaunch: every start of the agent, also one that resumes the
	// conversation, has the session's goal in its system prompt. GoalLive: a
	// running agent gets a new goal next to the next message that begins a
	// turn. With either, the session implements Goals.
	GoalAtLaunch bool `json:"goal_at_launch,omitempty"`
	GoalLive     bool `json:"goal_live,omitempty"`
}

// Keeper is implemented by sessions whose agent outlives the host
// (Capabilities.Keep).
type Keeper interface {
	// TakeOver attaches to the agent an earlier host left running, if
	// any, and reports whether one runs now. It never starts one. The error
	// matches ErrHeld when someone else holds the session.
	TakeOver(ctx context.Context) (bool, error)
	// Detach lets go of the agent and leaves it running.
	Detach(ctx context.Context) error
}
