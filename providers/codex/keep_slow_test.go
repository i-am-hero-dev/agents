package codex

import (
	"context"
	"errors"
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

// The replies wait behind a hook that takes longer than a call may; the caller stays.
func TestKeep_ASlowHookKeepsTheConnection(t *testing.T) {
	for name, kind := range map[string]agent.EventKind{"the attach": agent.EventStarted, "a message": agent.EventAccepted} {
		t.Run(name, func(t *testing.T) {
			shortCallLimit(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			d := startKeepDaemon(t)
			s := slowKeep(t, ctx, d, func(e agent.Event) {
				if e.Kind == kind {
					time.Sleep(4 * callLimit)
				}
			})
			if err := s.Attach(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.Send(ctx, "more"); err != nil {
				t.Fatal(err)
			}
			nextText(t, ctx, s, d)
		})
	}
}

func TestKeep_AnAttachThatIsGivenUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t)
	kept := make(chan struct{})
	s := slowKeep(t, ctx, d, func(e agent.Event) {
		if e.Kind == agent.EventStarted {
			<-kept
		}
	})
	brief, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if err := s.Attach(brief); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Attach = %v", err)
	}
	close(kept)
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	nextText(t, ctx, s, d)
	if s.State() != agent.StateBusy {
		t.Fatalf("state %s", s.State())
	}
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

// Output that arrives while Sent is being kept stays on the connection until it is kept.
func TestKeep_NothingIsReadWhileSentIsKept(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t)
	var s *Session
	var taken int64
	s = slowKeep(t, ctx, d, func(e agent.Event) {
		if e.Kind == agent.EventSent {
			before := s.rpc.taken.Load()
			d.delta <- struct{}{}
			time.Sleep(100 * time.Millisecond)
			taken = s.rpc.taken.Load() - before
		}
	})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "more"); err != nil {
		t.Fatal(err)
	}
	if taken != 0 {
		t.Fatalf("%d messages were taken while Sent was kept", taken)
	}
}

// The turn ends before the steer reaches the daemon: the message then starts a turn.
func TestKeep_ARefusedSteerStartsATurn(t *testing.T) {
	for name, order := range map[string]func(*keepDaemon){
		"the end before the refusal": func(d *keepDaemon) { d.endBeforeSteer = true },
		"the end after the refusal":  func(d *keepDaemon) { d.endAfterRefusal = true },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			d := startKeepDaemon(t, order)
			s := slowKeep(t, ctx, d, func(agent.Event) {})
			if err := s.Attach(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.Send(ctx, "more"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-d.started:
			default:
				t.Fatal("the message did not start a turn")
			}
		})
	}
}

// A daemon that never answers a call that was given up still loses the connection.
func TestKeep_AGivenUpCallKeepsItsLimit(t *testing.T) {
	shortCallLimit(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := startKeepDaemon(t, func(d *keepDaemon) { d.silent = "turn/steer" })
	s := slowKeep(t, ctx, d, func(agent.Event) {})
	if err := s.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	brief, stop := context.WithTimeout(ctx, callLimit/4)
	defer stop()
	if err := s.Send(brief, "more"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send = %v", err)
	}
	for s.State() != agent.StateIdle {
		select {
		case <-ctx.Done():
			t.Fatalf("still attached, state %s", s.State())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// The log gives up while Interrupt or Stop waits for its reply.
func TestKeep_ALossWhileStoppingIsNamed(t *testing.T) {
	for name, stop := range map[string]func(context.Context, *Session) error{
		"Interrupt": func(ctx context.Context, s *Session) error { return s.Interrupt(ctx) },
		"Stop":      func(ctx context.Context, s *Session) error { return s.Stop(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			d := startKeepDaemon(t, func(d *keepDaemon) { d.silent, d.deltaOnSilent = "turn/interrupt", true })
			s, err := Open(Config{ID: "test", Cwd: t.TempDir(), Socket: d.socket, ThreadID: "thread", KeepPatience: 50 * time.Millisecond,
				Keep: func(_ context.Context, e agent.Event) error {
					if e.Kind == agent.EventText {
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
			if err := stop(ctx, s); !errors.Is(err, agent.ErrNotKept) {
				t.Fatalf("%s = %v", name, err)
			}
		})
	}
}
