package codex

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// slowKeep opens a session on a running turn whose hook waits on hold for events of a kind.
func slowKeep(t *testing.T, ctx context.Context, d keepDaemon, hold func(agent.Event)) *Session {
	t.Helper()
	s, err := Open(Config{ID: "test", Cwd: t.TempDir(), Socket: d.socket, ThreadID: "thread",
		Keep: func(_ context.Context, e agent.Event) error { hold(e); return nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func shortCallLimit(t *testing.T) {
	t.Helper()
	was := callLimit
	callLimit = 100 * time.Millisecond
	t.Cleanup(func() { callLimit = was })
}

func nextText(t *testing.T, ctx context.Context, s *Session, d keepDaemon) {
	t.Helper()
	after := s.Log().Last()
	events, err := s.Events(ctx, after)
	if err != nil {
		t.Fatal(err)
	}
	d.delta <- struct{}{}
	for e := range events {
		if e.Kind == agent.EventText {
			return
		}
	}
	t.Fatalf("no later output, state %s", s.State())
}

// The reply to the attach waits behind a hook that takes longer than a call may.
func TestKeep_ASlowHookKeepsTheConnection(t *testing.T) {
	shortCallLimit(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t)
	s := slowKeep(t, ctx, d, func(e agent.Event) {
		if e.Kind == agent.EventStarted {
			time.Sleep(4 * callLimit)
		}
	})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	nextText(t, ctx, s, d)
}

func TestKeep_ACallerThatGivesUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t)
	accepted := make(chan struct{})
	s := slowKeep(t, ctx, d, func(e agent.Event) {
		if e.Kind == agent.EventAccepted {
			<-accepted
		}
	})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	brief, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if err := s.Send(brief, "more"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send = %v", err)
	}
	close(accepted)
	nextText(t, ctx, s, d)
	if !s.Log().Seen(agent.EventAccepted) || s.State() != agent.StateBusy {
		t.Fatalf("the late reply was not applied, state %s", s.State())
	}
	// Its time over before anything is written: the connection is left alone.
	if err := s.Send(brief, "too late"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send = %v", err)
	}
	nextText(t, ctx, s, d)
}

// The daemon ends the turn while the message is kept: nothing is read until it is, and the
// message then starts a turn.
func TestKeep_NothingIsReadWhileSentIsKept(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.endBeforeSteer = true })
	var mu sync.Mutex
	var kept []agent.EventKind
	s := slowKeep(t, ctx, d, func(e agent.Event) {
		if e.Kind == agent.EventSent {
			d.delta <- struct{}{}
			time.Sleep(200 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		kept = append(kept, e.Kind)
	})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "more"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	sent := slices.Index(kept, agent.EventSent)
	if sent < 0 || slices.Index(kept, agent.EventText) < sent || !slices.Contains(kept[sent:], agent.EventTurnEnd) {
		t.Fatalf("kept %v", kept)
	}
	select {
	case <-d.started:
	default:
		t.Fatal("the message did not start a turn")
	}
}
