package codex

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

func TestKeep_ALateUnsubscribe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.idle, d.late = true, "thread/unsubscribe" })
	s := slowKeep(t, ctx, d, func(agent.Event) {})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	brief, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if err := s.Stop(brief); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop = %v", err)
	}
	d.release <- struct{}{}
	for !s.Log().Seen(agent.EventStopped) {
		select {
		case <-ctx.Done():
			t.Fatal("the late reply was not applied")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := s.Send(ctx, "more"); err != nil {
		t.Fatal(err)
	}
	if len(d.started) != 1 || s.rpc == nil {
		t.Fatal("the message did not start a turn on a new connection")
	}
	nextText(t, ctx, s, d) // the log shows only what the hook kept
}

func TestKeep_ALateRefusedAttach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.late, d.refuse = "thread/resume", true })
	s := slowKeep(t, ctx, d, func(agent.Event) {})
	brief, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if err := s.Attach(brief); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Attach = %v", err)
	}
	d.release <- struct{}{}
	if err := s.Attach(ctx); err != nil || s.State() != agent.StateBusy {
		t.Fatalf("Attach after a refusal = %v, state %s", err, s.State())
	}
	nextText(t, ctx, s, d)
}

// The daemon agreed to unsubscribe and Close's time ends while that is being kept.
func TestKeep_CloseWaitsForTheLastEvents(t *testing.T) {
	was := closeLimit
	closeLimit = 100 * time.Millisecond
	t.Cleanup(func() { closeLimit = was })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.idle = true })
	s := slowKeep(t, ctx, d, func(e agent.Event) {
		if e.Kind == agent.EventStopped {
			time.Sleep(3 * closeLimit)
		}
	})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil || !s.Log().Seen(agent.EventExited) {
		t.Fatalf("Close = %v, exit kept %v", err, s.Log().Seen(agent.EventExited))
	}
}

// The reply is already off the connection when Detach or Close takes it away.
func TestKeep_AReplyOfARevokedConnection(t *testing.T) {
	for name, state := range map[string]agent.State{"detached": agent.StateIdle, "closed": agent.StateClosed} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			d := startKeepDaemon(t, func(d *keepDaemon) { d.idle, d.late = true, "turn/start" })
			s := slowKeep(t, ctx, d, func(agent.Event) {})
			if err := s.Attach(ctx); err != nil {
				t.Fatal(err)
			}
			brief, stop := context.WithTimeout(ctx, 200*time.Millisecond)
			defer stop()
			if err := s.Send(brief, "more"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Send = %v", err)
			}
			c := s.rpc
			s.mu.Lock()
			before := c.taken.Load()
			d.release <- struct{}{}
			for c.taken.Load() == before {
				time.Sleep(time.Millisecond)
			}
			s.rpc = nil // what Detach and Close do first
			s.clearConnection(state)
			s.mu.Unlock()
			_ = c.s.Close()
			<-c.done
			if s.Log().Seen(agent.EventAccepted) || s.State() != state {
				t.Fatalf("state %s, accepted %v", s.State(), s.Log().Seen(agent.EventAccepted))
			}
		})
	}
}
