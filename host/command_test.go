package host_test

import (
	"context"
	"errors"
	"testing"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/host/hosttest"
)

type commandSession struct{ *hosttest.Session }

func (s *commandSession) Capabilities() agent.Capabilities {
	caps := s.Session.Capabilities()
	caps.DurableCommandIDs = true
	return caps
}
func (s *commandSession) KeeperID() string { return s.ID() + "-keeper" }
func (s *commandSession) SendCommand(ctx context.Context, cmd agent.Command) (agent.Outcome, error) {
	return agent.Outcome{State: agent.Delivered}, s.Send(ctx, cmd.Text)
}
func (s *commandSession) CommandOutcome(_ context.Context, id string) (agent.Outcome, error) {
	return agent.Outcome{Keeper: s.KeeperID(), State: agent.NotSeen}, nil
}
func (s *commandSession) InterruptCommand(_ context.Context, id, expected string) (agent.Outcome, error) {
	if id == "fail" {
		return agent.Outcome{State: agent.FailedCommand}, errors.New("refused")
	}
	return agent.Outcome{State: agent.Uncertain}, errors.New("lost reply")
}

func TestPinnedCommandDoesNotEvict(t *testing.T) {
	ctx := context.Background()
	reg, err := host.OpenRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h, err := host.New(host.Config{MaxLive: 1, Registry: reg, Open: func(spec host.Spec) (agent.Session, error) {
		return &commandSession{hosttest.New(spec.ID)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(ctx)
	idle, err := h.Create(host.Spec{ID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Create(host.Spec{ID: "b"}); err != nil {
		t.Fatal(err)
	}
	pin, err := h.Attach(ctx, "a")
	if err != nil || pin != "a-keeper" {
		t.Fatalf("attach: %q %v", pin, err)
	}
	if _, err := h.SendCommand(ctx, "b", host.Command{ID: "retry", Keeper: "b-keeper", Text: "hello"}); !errors.Is(err, agent.ErrKeeperChanged) {
		t.Fatal(err)
	}
	if idle.State() != agent.StateLive {
		t.Fatal("stale retry evicted a live session")
	}
	if _, err := h.SendCommand(ctx, "a", host.Command{ID: "turn", Keeper: pin, Text: "quiet"}); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, idle, agent.EventAccepted, 1, nil)
	if _, err := h.CommandOutcome(ctx, "a", "stop"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"fail", "unknown"} {
		if _, err := h.InterruptCommand(ctx, "a", id, pin); err == nil {
			t.Fatal("expected interrupt error")
		}
		recs, errs := reg.Load()
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		found := false
		for _, rec := range recs {
			if rec.Spec.ID != "a" {
				continue
			}
			found = true
			if rec.Recovery == nil || rec.Recovery.UserStop != (id == "unknown") {
				t.Fatalf("%s: recovery %+v", id, rec.Recovery)
			}
		}
		if !found {
			t.Fatal("missing session")
		}
	}
}
