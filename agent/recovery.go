package agent

import "encoding/json"

// Recovery events and state. A host keeps a Recovery per session, saved
// before it resumes anything, so the decision survives a host restart.
const (
	// EventRecovered: the agent's process was lost during a turn and the
	// host resumed the conversation with a self-check message (Text).
	EventRecovered EventKind = "recovered"
	// EventIntervention: the process was lost while the turn waited on a
	// person (an approval, a question, a user stop); nothing was resumed.
	// Text is the reason. A Send or Host.Retry continues.
	EventIntervention EventKind = "intervention"
	// EventStalled: a turn made no meaningful progress (model output, a tool
	// start or end) for the host's StallAfter. One per episode.
	EventStalled EventKind = "stalled"
)

// StateIntervention: the turn is stopped until a person acts (see
// EventIntervention).
const StateIntervention State = "intervention"

// Recovery is what a host knows about a session's current turn, to decide
// what to do when its process is lost. It round-trips through JSON.
type Recovery struct {
	// Turn counts the turns a user message began.
	Turn int64 `json:"turn"`
	// Active: a turn runs (a message was taken, its turn did not end).
	Active bool `json:"active,omitempty"`
	// UserStop: a person stopped (interrupted) the running turn.
	UserStop bool `json:"user_stop,omitempty"`
	// Blockers are the approvals and questions the turn waits on, in the
	// order they opened: the turn waits on a person while any is open. Only
	// an EventApproval adds one; a provider reports a question as an
	// approval (claudehost does for AskUserQuestion). There is no event for
	// a wait on a secret: a provider that waits on a secret must report it
	// as an approval to be treated as person-blocked. A settled approval
	// leaves the list; a cancelled one stays until the turn ends, except a
	// sub-agent's (AgentID set), which leaves at once.
	Blockers []Approval `json:"blockers,omitempty"`
	// InFlight is the main agent's tool call that started and has no
	// result (no receipt) yet.
	InFlight *ToolCall `json:"in_flight,omitempty"`
	// Attempts is how many times this turn was recovered.
	Attempts int `json:"attempts,omitempty"`
	// SelfCheck is the self-check message sent for the latest attempt and
	// not yet seen accepted: its acceptance continues the turn (Attempts
	// stays); any other accepted message starts a turn of its own. Saved
	// with the Attempts it belongs to, so a restart treats it the same way.
	SelfCheck string `json:"self_check,omitempty"`
	// Intervention is the reason the turn waits for a person; Failed the
	// reason it was given up. At most one is set.
	Intervention string `json:"intervention,omitempty"`
	Failed       string `json:"failed,omitempty"`
	// Incomplete: the host skipped events of this turn (its watcher fell
	// behind the event log), so the state above may be stale. Such a turn
	// is never resumed on its own, a lost one goes to a person. Cleared when
	// the next turn starts.
	Incomplete bool `json:"incomplete,omitempty"`
}

// RecoveryMessage is the default self-check message sent when a turn's
// process was lost: what was going on, and what to do.
func RecoveryMessage(r Recovery) string {
	msg := "Your previous process ended unexpectedly in the middle of this task."
	if t := r.InFlight; t != nil {
		in := string(t.Input)
		if len(in) > 2000 {
			in = in[:2000] + "…"
		}
		if in == "" {
			in = "{}"
		}
		msg += " It was running the tool " + t.Name + " with input " + in + "; whether that call took effect is unknown."
	}
	return msg + " Check what actually took effect, fix or finish anything left half-done, then continue."
}

// Clone returns a deep copy (the pointers are not shared).
func (r Recovery) Clone() Recovery {
	r.Blockers = append([]Approval(nil), r.Blockers...)
	if len(r.Blockers) == 0 {
		r.Blockers = nil
	}
	if r.InFlight != nil {
		t := *r.InFlight
		t.Input = append(json.RawMessage(nil), t.Input...)
		r.InFlight = &t
	}
	return r
}

// IsZero reports whether r holds nothing (a session that never ran a turn).
func (r Recovery) IsZero() bool {
	return r.Turn == 0 && !r.Active && !r.UserStop && len(r.Blockers) == 0 && r.InFlight == nil &&
		r.Attempts == 0 && r.SelfCheck == "" && r.Intervention == "" && r.Failed == ""
}
