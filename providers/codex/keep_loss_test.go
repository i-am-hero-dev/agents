package codex

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// failingKeep attaches a session whose hook refuses the events that bad picks.
func failingKeep(t *testing.T, ctx context.Context, d keepDaemon, bad func(agent.Event) bool) *Session {
	t.Helper()
	s, err := Open(Config{ID: "test", Cwd: t.TempDir(), Socket: d.socket, ThreadID: "thread", KeepPatience: 50 * time.Millisecond,
		Keep: func(_ context.Context, e agent.Event) error {
			if bad(e) {
				return errors.New("disk full")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestKeep_NoReplyAfterALoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.askAfterDelta = true })
	failingKeep(t, ctx, d, func(e agent.Event) bool { return strings.Contains(string(e.Raw), "item/tool/call") })
	d.delta <- struct{}{}
	select {
	case <-d.answered:
		t.Fatal("a request that nobody can see was answered")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestKeep_ARefusedSteerAfterALoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.endAfterRefusal = true })
	s := failingKeep(t, ctx, d, func(e agent.Event) bool { return e.Kind == agent.EventTurnEnd })
	// The refusal stands: no turn/start was tried, not even on the closing connection.
	var refused *rpcError
	if err := s.Send(ctx, "more"); !errors.Is(err, agent.ErrNotKept) || !errors.As(err, &refused) {
		t.Fatalf("Send = %v", err)
	}
	select {
	case <-d.started:
		t.Fatal("a turn was started after the loss")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestKeep_ARefusedSteerWaitsOutTheHook(t *testing.T) {
	was := steerWait
	steerWait = 100 * time.Millisecond
	t.Cleanup(func() { steerWait = was })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.endAfterRefusal, d.deltaBeforeEnd = true, true })
	s := slowKeep(t, ctx, d, func(e agent.Event) {
		if e.Kind == agent.EventText {
			time.Sleep(4 * steerWait)
		}
	})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "more"); err != nil {
		t.Fatal(err)
	}
	if len(d.started) != 1 {
		t.Fatalf("%d turns started", len(d.started))
	}
}

func TestKeep_ReservationFailsOnSent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t)
	var full atomic.Bool
	s, err := Open(Config{ID: "test", Cwd: t.TempDir(), Socket: d.socket, ThreadID: "thread", KeepPatience: 100 * time.Millisecond,
		Keep: func(context.Context, agent.Event) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.Log().Reserve(1, func(int64) error {
		if full.Load() {
			return errors.New("registry full")
		}
		return nil
	})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	full.Store(true)
	shown := s.Log().Last()
	if err := s.Send(ctx, "more"); !errors.Is(err, agent.ErrNotKept) {
		t.Fatalf("Send = %v", err)
	}
	if len(d.steered) != 0 || len(d.started) != 0 {
		t.Fatal("the message was dispatched")
	}
	events, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var seen int64
	for e := range events {
		seen = e.Seq
	}
	if seen != shown || !errors.Is(s.Log().Err(), agent.ErrNotKept) {
		t.Fatalf("history ends at %d of %d, %v", seen, shown, s.Log().Err())
	}
}

func TestKeep_OneLimitForACall(t *testing.T) {
	was := callLimit
	callLimit = 600 * time.Millisecond
	t.Cleanup(func() { callLimit = was })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.silent = "turn/steer" })
	s := slowKeep(t, ctx, d, func(agent.Event) {})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	brief, stop := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stop()
	if err := s.Send(brief, "more"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send = %v", err)
	}
	for s.State() != agent.StateIdle {
		time.Sleep(10 * time.Millisecond)
		if time.Since(start) > 950*time.Millisecond {
			t.Fatal("the call got a second limit")
		}
	}
}
