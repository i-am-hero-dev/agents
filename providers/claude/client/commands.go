package client

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/keeper"
)

// An older command still has its authoritative delivery record in the
// keeper. Bound the additional echo evidence retained by this client.
const commandWindow = 1024

type commandInput struct {
	seq      int64
	uuid     string
	accepted bool
}

// KeeperID identifies the live process without starting one.
func (s *Session) KeeperID() string {
	c := s.cur.Load()
	if c == nil || isDone(c) {
		return ""
	}
	return c.keeperID
}

func (c *Client) commandOutcome(ctx context.Context, id string) (agent.Outcome, error) {
	out := agent.Outcome{Keeper: c.keeperID, State: agent.Uncertain}
	w, ok := c.stdin.(commandWriter)
	if !ok || c.keeperID == "" {
		return out, agent.ErrUnsupported
	}
	seq, err := w.LookupCommand(ctx, id)
	out.Seq = seq
	switch {
	case errors.Is(err, keeper.ErrUnsupported):
		return out, agent.ErrUnsupported
	case errors.Is(err, keeper.ErrPending):
		out.State = agent.PendingCommand
		return out, nil
	case errors.Is(err, keeper.ErrRecorded):
		out.State = agent.FailedCommand
		return out, err
	case err != nil:
		return out, err
	case seq == 0:
		out.State = agent.NotSeen
	default:
		out.State = agent.Delivered
		c.turnMu.Lock()
		for i := len(c.inputs) - 1; i >= 0; i-- {
			if c.inputs[i].seq == seq && c.inputs[i].accepted {
				out.State = agent.Accepted
				break
			}
		}
		c.turnMu.Unlock()
	}
	return out, nil
}

// CommandOutcome never starts or reattaches a process.
func (s *Session) CommandOutcome(ctx context.Context, id string) (agent.Outcome, error) {
	if id == "" {
		return agent.Outcome{}, agent.ErrInvalidCommand
	}
	if s.cfg.Keeper == nil {
		return agent.Outcome{}, agent.ErrUnsupported
	}
	c := s.cur.Load()
	if c == nil {
		return agent.Outcome{State: agent.Uncertain}, keeper.ErrExited
	}
	return c.commandOutcome(ctx, id)
}

// submit serializes the lookup and submission across both kinds of command.
// A lookup alone never takes the submission lock.
func (s *Session) submit(ctx context.Context, id, expected string, start bool, write func(*Client) error) (agent.Outcome, error) {
	if id == "" {
		return agent.Outcome{}, agent.ErrInvalidCommand
	}
	if s.cfg.Keeper == nil {
		return agent.Outcome{}, agent.ErrUnsupported
	}
	if !s.commandMu.TryLock() {
		return agent.Outcome{}, agent.ErrCommandBusy
	}
	defer s.commandMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cur.Load()
	if expected != "" && (c == nil || expected != c.keeperID) {
		return agent.Outcome{State: agent.Uncertain}, agent.ErrKeeperChanged
	}
	if start && expected == "" && c == nil {
		var err error
		c, err = s.ensure(ctx)
		if err != nil {
			return agent.Outcome{}, err
		}
	}
	if c == nil {
		return agent.Outcome{State: agent.Uncertain}, keeper.ErrExited
	}
	out, err := c.commandOutcome(ctx, id)
	if err != nil || out.State != agent.NotSeen {
		out.Duplicate = out.Seq != 0
		return out, err
	}
	if err = write(c); err != nil {
		switch {
		case errors.Is(err, keeper.ErrRecorded):
			out.State = agent.FailedCommand
		case errors.Is(err, keeper.ErrUncertain):
			out.State = agent.Uncertain
		}
		return out, err
	}
	s.lastActive.Store(time.Now().UnixNano())
	s.armIdleLocked()
	return c.commandOutcome(ctx, id)
}

// SendCommand writes one identified message. No replacement process is
// started after an ambiguous failure.
func (s *Session) SendCommand(ctx context.Context, id, expected, text string, parts []Part) (agent.Outcome, error) {
	var content any = text
	summary := text
	if parts != nil {
		if text != "" {
			return agent.Outcome{}, agent.ErrInvalidCommand
		}
		bs, desc, err := blocks(parts)
		if err != nil {
			return agent.Outcome{}, err
		}
		content, summary = bs, desc
	}
	return s.submit(ctx, id, expected, true, func(c *Client) error {
		return c.sendContent(ctx, content, summary, nil, id)
	})
}

// InterruptCommand reports delivery of the interrupt control request. It
// does not wait for the interrupted turn to end.
func (s *Session) InterruptCommand(ctx context.Context, id, expected string) (agent.Outcome, error) {
	return s.submit(ctx, id, expected, false, func(c *Client) error {
		req := controlRequest{Type: "control_request", RequestID: fmt.Sprintf("req-%d", c.reqCounter.Add(1)), Request: map[string]any{"subtype": "interrupt"}}
		return c.writeCommand(ctx, id, req, "")
	})
}
