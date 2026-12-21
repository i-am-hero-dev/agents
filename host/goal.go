package host

import (
	"context"
	"fmt"

	"github.com/i-am-hero-dev/agents/agent"
)

// goals is the session's goal interface, nil when it takes no goal.
func goals(s Session) agent.Goals {
	c := s.Capabilities()
	if g, ok := s.(agent.Goals); ok && (c.GoalAtLaunch || c.GoalLive) {
		return g
	}
	return nil
}

// goalOf is the goal to record for s; kept is what the Spec has, for a
// session that takes none.
func goalOf(s Session, kept *agent.GoalState) *agent.GoalState {
	g := goals(s)
	if g == nil {
		return kept
	}
	if st := g.Goal(); st != (agent.GoalState{}) {
		return &st
	}
	return nil
}

// adoptGoal gives a session just opened the desired goal of its Spec, for an
// Opener that did not pass it on.
func adoptGoal(s Session, spec Spec) error {
	if spec.Goal == nil || spec.Goal.Desired == (agent.Goal{}) {
		return nil
	}
	g := goals(s)
	if g == nil {
		return fmt.Errorf("host: the session takes no goal: %w", agent.ErrUnsupported)
	}
	return g.SetGoal(context.Background(), spec.Goal.Desired)
}

// SetGoal sets what a session works toward and saves it (see agent.Goals):
// no agent and no turn is started for it. Info.Spec.Goal and EventGoal say
// when the agent has it. A provider that cannot returns agent.ErrUnsupported.
// If the save fails, so does SetGoal; the same call again is a retry.
func (h *Host) SetGoal(ctx context.Context, id string, goal agent.Goal) error {
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	g := goals(e.s)
	if g == nil {
		return agent.ErrUnsupported
	}
	if err := g.SetGoal(ctx, goal); err != nil {
		return err
	}
	if err := h.save(e); err != nil {
		return fmt.Errorf("host: save the goal of %s: %w", id, err)
	}
	return nil
}
