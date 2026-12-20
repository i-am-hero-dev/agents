package host

import (
	"context"
	"errors"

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

// Attach starts or reattaches a kept session without sending a user
// message. Persist the returned identity with the command before its first
// submission. Never replace the recorded identity when retrying.
func (h *Host) Attach(ctx context.Context, sessionID string) (string, error) {
	var id string
	e, err := h.entry(sessionID)
	if err != nil {
		return "", err
	}
	if _, ok := e.s.(agent.Commands); !ok || !e.s.Capabilities().DurableCommandIDs {
		return "", agent.ErrUnsupported
	}
	err = h.start(ctx, sessionID, func(s Session) error {
		c, ok := s.(agent.Commands)
		if !ok || !s.Capabilities().DurableCommandIDs {
			return agent.ErrUnsupported
		}
		if err := s.Reacquire(ctx); err != nil {
			return err
		}
		id = c.KeeperID()
		if id == "" {
			return agent.ErrKeeperChanged
		}
		return nil
	}, false)
	return id, err
}

// SendCommand sends text or rich parts once per ID within a keeper lifetime.
// For crash-safe delivery use Attach and set Command.Keeper on every attempt.
func (h *Host) SendCommand(ctx context.Context, sessionID string, cmd Command) (Outcome, error) {
	e, c, err := h.commands(sessionID, cmd.ID)
	if err != nil {
		return Outcome{}, err
	}
	var out Outcome
	e.touch()
	e.opMu.Lock()
	defer e.opMu.Unlock()
	// Reject a stale retry before makeRoom can evict a different session.
	if cmd.Keeper != "" && (cmd.Keeper != c.KeeperID() || !live(e.s.State())) {
		return Outcome{Keeper: c.KeeperID(), State: agent.Uncertain}, agent.ErrKeeperChanged
	}
	wasLive, err := h.startHeld(ctx, e, func(Session) error {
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
	if !e.opMu.TryLock() {
		return Outcome{}, agent.ErrCommandBusy
	}
	defer e.opMu.Unlock()
	if keeper != "" && keeper != c.KeeperID() {
		return Outcome{Keeper: c.KeeperID(), State: agent.Uncertain}, agent.ErrKeeperChanged
	}
	prior, err := c.CommandOutcome(ctx, id)
	if err != nil || prior.State != agent.NotSeen {
		prior.Duplicate = prior.Seq != 0
		return prior, err
	}
	if err := e.waitApplied(ctx, e.s.Log().Last()); err != nil {
		return Outcome{}, err
	}
	e.mu.Lock()
	turn, previous := e.rec.Turn, e.rec.UserStop
	e.rec.UserStop = e.rec.Active
	e.mu.Unlock()
	rollback := func() {
		e.mu.Lock()
		if e.rec.Turn == turn && e.rec.Active {
			e.rec.UserStop = previous
		}
		e.mu.Unlock()
		h.saved(e)
	}
	if err := h.save(e); err != nil {
		rollback()
		return Outcome{}, err
	}
	out, err := c.InterruptCommand(ctx, id, prior.Keeper)
	if out.State == agent.NotSeen || out.State == agent.FailedCommand || errors.Is(err, agent.ErrCommandBusy) || errors.Is(err, agent.ErrKeeperChanged) {
		rollback()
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
