package claudecli

import (
	"encoding/json"
	"errors"
	"fmt"
)

// What a UserPromptSubmit hook did to a message (PromptRefusal.Kind).
const (
	BlockedByHook = "blocked_by_hook" // decision "block", or a command hook's exit code 2
	StoppedByHook = "stopped_by_hook" // continue: false
)

// PromptRefusal says that a hook kept a user message from the model.
type PromptRefusal struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	// Kept: the message stays in the conversation, unanswered.
	Kept bool `json:"prompt_kept"`
}

// PromptRefusal reports whether this line says that a UserPromptSubmit hook
// refused a user message. The CLI writes it in place of the message's echo;
// it does not say which message it was. A message that would have started a
// turn is then ended by an empty result; a running turn just goes on
// (verified on 2.1.354).
func (e *StreamEvent) PromptRefusal() (PromptRefusal, bool) {
	if e.Type != "system" || e.Subtype != "informational" {
		return PromptRefusal{}, false
	}
	var l struct {
		Outcome PromptRefusal `json:"prompt_submit_outcome"`
	}
	if json.Unmarshal(e.Raw, &l) != nil || (l.Outcome.Kind != BlockedByHook && l.Outcome.Kind != StoppedByHook) {
		return PromptRefusal{}, false
	}
	return l.Outcome, true
}

// RefusedError is returned when a hook refused the message, so the model
// never answered it. The session can be used on.
type RefusedError struct {
	PromptRefusal
	SessionID string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("claude cli: a hook refused the message (%s): %s", e.Kind, e.Reason)
}

// IsRefusedError reports whether err is (or wraps) a RefusedError, and
// returns it.
func IsRefusedError(err error) (*RefusedError, bool) {
	var e *RefusedError
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
