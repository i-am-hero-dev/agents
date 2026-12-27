package client

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/transport"
)

// slowDetach is a kept process whose connection stays open for a moment after
// Detach is called, so anything written in that moment reaches the agent.
type slowDetach struct{ *fakeKept }

func (s slowDetach) Detach() error {
	time.Sleep(100 * time.Millisecond)
	return s.fakeKept.Detach()
}

// Detach leaves a request that nobody answered open for the next client,
// whatever the cancelled callback returns.
func TestDetachLeavesAPendingRequestOpen(t *testing.T) {
	for name, onCancel := range map[string]func(context.Context) (PermissionResult, error){
		"error": func(ctx context.Context) (PermissionResult, error) { return PermissionResult{}, ctx.Err() },
		"deny":  func(context.Context) (PermissionResult, error) { return Deny("cancelled"), nil },
		"panic": func(context.Context) (PermissionResult, error) { panic("cancelled") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 1, Pending: []keeper.Pending{{RequestID: "A", Seq: 1}}},
				[]transport.Line{out(1, askA)})
			asked := make(chan struct{})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c, err := New(ctx, Config{Process: slowDetach{f},
				CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
					close(asked)
					<-ctx.Done()
					return onCancel(ctx)
				}})
			if err != nil {
				t.Fatal(err)
			}
			<-asked
			if err := c.Detach(); err != nil {
				t.Fatal(err)
			}
			if got := f.written(); len(got) != 0 {
				t.Fatalf("the agent got an answer nobody gave: %q", got)
			}
		})
	}
}
