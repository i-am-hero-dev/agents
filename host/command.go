package host

import (
	"context"

	"github.com/i-am-hero-dev/agents/agent"
)

type Command = agent.Command
type Outcome = agent.Outcome

func (h *Host) commands(sessionID, id string) (*entry, agent.Commands, error) {
	if id == "" {
		return nil, nil, agent.ErrInvalidCommand
	}
	e, err := h.entry(sessionID)
	if err != nil {
		return nil, nil, err
	}
	commands, ok := e.s.(agent.Commands)
	if !ok || !e.s.Capabilities().DurableCommandIDs {
		return nil, nil, agent.ErrUnsupported
	}
	return e, commands, nil
}

// SendCommand sends text or rich parts once per ID within a keeper lifetime.
// Persist Outcome.Keeper with the command and supply Command.Keeper on retry.
func (h *Host) SendCommand(ctx context.Context, sessionID string, cmd Command) (Outcome, error) {
	e, c, err := h.commands(sessionID, cmd.ID)
	if err != nil {
		return Outcome{}, err
	}
	var out Outcome
	e.touch()
	wasLive, err := h.startLocked(ctx, e, func(Session) error {
		// A retry is a read of an old outcome. Only a new message can lift
		// the recovery hold on this session.
		var sendErr error
		out, sendErr = c.SendCommand(ctx, cmd)
		if sendErr == nil && !out.Duplicate && (out.State == agent.Delivered || out.State == agent.Accepted) {
			e.mu.Lock()
			e.rec.Intervention, e.rec.Failed = "", ""
			e.mu.Unlock()
		}
		return sendErr
	}, true)
	if err == nil && wasLive {
		h.wantTrim()
	}
	return out, err
}

// InterruptCommand accepts an optional expected keeper ID to fence retries.
func (h *Host) InterruptCommand(ctx context.Context, sessionID, id string, expected ...string) (Outcome, error) {
	e, c, err := h.commands(sessionID, id)
	if err != nil {
		return Outcome{}, err
	}
	var keeper string
	if len(expected) > 1 {
		return Outcome{}, agent.ErrInvalidCommand
	}
	if len(expected) == 1 {
		keeper = expected[0]
	}
	out, err := c.InterruptCommand(ctx, id, keeper)
	if !out.Duplicate && out.State == agent.Delivered {
		e.mu.Lock()
		e.rec.UserStop = e.rec.Active
		e.mu.Unlock()
		h.saved(e)
	}
	return out, err
}

// CommandOutcome reads the attached keeper without executing the command.
func (h *Host) CommandOutcome(ctx context.Context, sessionID, id string) (Outcome, error) {
	_, c, err := h.commands(sessionID, id)
	if err != nil {
		return Outcome{}, err
	}
	return c.CommandOutcome(ctx, id)
}
