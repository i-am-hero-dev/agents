package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Goal is what a session works toward (the task, when it is done, the rules
// to keep), given to the agent as guidance from its operator, not as a user
// message. The caller numbers its versions: 1, 2, 3... An empty Text with a
// new version withdraws the goal.
type Goal struct {
	Version int64  `json:"version"`
	Text    string `json:"text,omitempty"`
}

// MaxGoalBytes bounds Goal.Text, so that every provider can hand it over
// whole (the claude CLI cuts guidance longer than 10,000 characters).
const MaxGoalBytes = 8 << 10

var (
	// ErrInvalidGoal: the version is below 1, the text is too long or holds
	// a NUL byte, or a known version came with another text.
	ErrInvalidGoal = errors.New("agent: invalid goal")
	// ErrStaleGoal: a newer version is already set.
	ErrStaleGoal = errors.New("agent: a newer goal is set")
)

// GoalMethod is how a goal reached the agent.
type GoalMethod string

const (
	// GoalBySystemPrompt: the agent process runs with it in its system
	// prompt (Capabilities.GoalAtLaunch).
	GoalBySystemPrompt GoalMethod = "system_prompt"
	// GoalByGuidance: handed to the running agent next to a message
	// (Capabilities.GoalLive).
	GoalByGuidance GoalMethod = "live_guidance"
)

// GoalApplied is the version an agent process is known to have, and how it
// came. A goal only written to the agent is not applied yet: it may refuse to
// start, or refuse the message. The zero value: none.
type GoalApplied struct {
	Version int64      `json:"version,omitempty"`
	Method  GoalMethod `json:"method,omitempty"`
}

// GoalState is the goal a session should have and the one its agent has.
// They differ from SetGoal until the agent got the new version.
type GoalState struct {
	Desired Goal        `json:"desired"`
	Applied GoalApplied `json:"applied"`
}

// Pending reports whether the agent still has to be given Desired.
func (s GoalState) Pending() bool { return s.Desired.Version > s.Applied.Version }

// Set makes g the desired goal. The same version with the same text again
// changes nothing (a retry); an older version is an ErrStaleGoal.
func (s *GoalState) Set(g Goal) error {
	cur := s.Desired
	switch {
	case g.Version < 1:
		return fmt.Errorf("%w: version %d", ErrInvalidGoal, g.Version)
	case len(g.Text) > MaxGoalBytes:
		return fmt.Errorf("%w: %d bytes of text, at most %d", ErrInvalidGoal, len(g.Text), MaxGoalBytes)
	case strings.ContainsRune(g.Text, 0):
		return fmt.Errorf("%w: a NUL byte in the text", ErrInvalidGoal)
	case g.Version < cur.Version:
		return fmt.Errorf("%w: version %d, got %d", ErrStaleGoal, cur.Version, g.Version)
	case g.Version == cur.Version && g.Text != cur.Text:
		return fmt.Errorf("%w: version %d is already set with another text", ErrInvalidGoal, g.Version)
	}
	s.Desired = g
	return nil
}

// Goals is implemented by sessions that take a goal (Capabilities.GoalAtLaunch
// or GoalLive).
type Goals interface {
	// SetGoal stores the desired goal and returns; it never starts the agent
	// or a turn. The agent gets the newest version (versions in between are
	// skipped) at its next start (GoalAtLaunch), or, while it runs, with the
	// next message that begins a turn (GoalLive): a running turn, also one
	// that waits for an approval, ends first. EventGoal reports it
	// once the agent has it; until then it stays pending and is given again.
	SetGoal(ctx context.Context, g Goal) error
	// Goal is the desired and the applied goal.
	Goal() GoalState
}
