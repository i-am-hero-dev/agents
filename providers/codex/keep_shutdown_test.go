package codex

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// A reply that came after its caller gave up leaves no subscription: the daemon refused the
// attach, or agreed to unsubscribe. Stop and Close then ask it for nothing.
func TestKeep_ShutdownAfterALateReply(t *testing.T) {
	for name, tc := range map[string]struct {
		thread, late string
		unsubscribes int
	}{
		"a refused resume":   {thread: "thread", late: "thread/resume"},
		"a refused start":    {late: "thread/start"},
		"a late unsubscribe": {thread: "thread", late: "thread/unsubscribe", unsubscribes: 1},
	} {
		for how, shut := range map[string]func(context.Context, *Session) error{
			"Stop":  func(ctx context.Context, s *Session) error { return s.Stop(ctx) },
			"Close": func(_ context.Context, s *Session) error { return s.Close() },
		} {
			t.Run(name+", then "+how, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				d := startKeepDaemon(t, func(d *keepDaemon) {
					d.idle, d.late, d.refuse = true, tc.late, tc.unsubscribes == 0
				})
				s, err := Open(Config{ID: "test", Cwd: t.TempDir(), Socket: d.socket, ThreadID: tc.thread,
					Keep: func(context.Context, agent.Event) error { return nil }})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				brief, stop := context.WithTimeout(ctx, 200*time.Millisecond)
				defer stop()
				if tc.unsubscribes == 0 {
					err = s.Attach(brief)
				} else if err = s.Attach(ctx); err == nil {
					err = s.Stop(brief)
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("the call that is given up = %v", err)
				}
				d.release <- struct{}{}
				if err := shut(ctx, s); err != nil {
					t.Fatalf("%s = %v", how, err)
				}
				if n := len(d.unsubscribed); n != tc.unsubscribes || s.rpc != nil {
					t.Fatalf("%d unsubscribes, connection kept %v", n, s.rpc != nil)
				}
			})
		}
	}
}
