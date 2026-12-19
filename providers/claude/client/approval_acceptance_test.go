package client

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/internal/fakeapi"
)

const writeProbe = "Use the Bash tool to run exactly `echo probe-ran > out.txt` in the current directory, then reply with exactly the word FINISHED, or with the word BLOCKED followed by the reason if the tool was not allowed."

// approvalSession starts a client in a temp dir whose CanUseTool is cb and
// collects permission outcomes from the event stream.
// bashModel asks to run one Bash command, then reports what came back:
// FINISHED when the tool ran, BLOCKED and the tool_result text when not.
func bashModel(r fakeapi.Request) fakeapi.Reply {
	if res := r.Last().ToolResults; len(res) > 0 {
		if strings.Contains(res[0], "completed with no output") {
			return fakeapi.Text("FINISHED")
		}
		return fakeapi.Text("BLOCKED: " + res[0])
	}
	return fakeapi.Tool("Bash", map[string]any{"command": "echo probe-ran > out.txt", "description": "write the probe file"})
}

func approvalSession(t *testing.T, ctx context.Context, cfg Config) (*Client, string, func() []string) {
	t.Helper()
	env := fakeClaude(t, bashModel)
	dir := t.TempDir()
	var mu sync.Mutex
	var outcomes []string
	cfg.Model, cfg.MaxTurns, cfg.WorkDir = "haiku", 4, dir
	cfg.Env = env
	cfg.OnEvent = func(e Event) {
		if e.Kind == EventPermissionDone {
			mu.Lock()
			outcomes = append(outcomes, e.Permission.Outcome)
			mu.Unlock()
		}
	}
	c, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, dir, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), outcomes...)
	}
}

// TestApproval_LongWaitAndDenyOnTimeout (scenario S2): an approval may take
// longer than the old 60 s cap and still let the tool run; with a short
// ApprovalTimeout an unanswered approval denies the tool and the turn goes on.
func TestApproval_LongWaitAndDenyOnTimeout(t *testing.T) {
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH") // the parent, so that its PASS means the subtests ran
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	t.Run("allow after 90s", func(t *testing.T) {
		c, dir, outcomes := approvalSession(t, ctx, Config{
			ApprovalTimeout: NoTimeout,
			CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
				select {
				case <-time.After(90 * time.Second):
					return Allow(), nil
				case <-ctx.Done():
					return PermissionResult{}, ctx.Err()
				}
			},
		})
		start := time.Now()
		turn, err := c.Query(ctx, writeProbe, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "out.txt"))
		if err != nil || strings.TrimSpace(string(b)) != "probe-ran" {
			t.Fatalf("tool did not run after a %v wait: %v (reply %q)", time.Since(start), err, turn.Text)
		}
		if time.Since(start) < 90*time.Second {
			t.Errorf("turn took %v, the approval cannot have waited 90s", time.Since(start))
		}
		if got := outcomes(); len(got) == 0 || got[0] != "allow" {
			t.Errorf("outcomes = %v", got)
		}
	})

	t.Run("deny on 5s timeout", func(t *testing.T) {
		c, dir, outcomes := approvalSession(t, ctx, Config{
			ApprovalTimeout:        5 * time.Second,
			ApprovalTimeoutMessage: "nobody approved this in time (APPROVAL-TIMEOUT)",
			CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
				<-ctx.Done() // a person who never answers
				return Allow(), nil
			},
		})
		turn, err := c.Query(ctx, writeProbe, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "out.txt")); err == nil {
			t.Fatal("the tool ran although the approval timed out")
		}
		if turn.IsError || !strings.Contains(turn.Text, "BLOCKED") {
			t.Errorf("turn did not go on to a normal reply: %q (error %v)", turn.Text, turn.IsError)
		}
		if !toolResultSays(turn, "APPROVAL-TIMEOUT") {
			t.Error("the model never saw the deny message")
		}
		if got := outcomes(); len(got) == 0 || got[0] != "timeout" {
			t.Errorf("outcomes = %v", got)
		}
	})
}

// TestIntegrationInterruptWithdrawsApproval: Interrupt while an approval is
// pending makes the CLI send control_cancel_request; the callback's ctx is
// cancelled and the tool does not run.
func TestIntegrationInterruptWithdrawsApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	asked := make(chan struct{}, 1)
	cbErr := make(chan error, 1)
	c, dir, outcomes := approvalSession(t, ctx, Config{
		ApprovalTimeout: NoTimeout,
		CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
			asked <- struct{}{}
			<-ctx.Done()
			cbErr <- context.Cause(ctx)
			return Allow(), nil
		},
	})
	go func() {
		select {
		case <-asked:
			_ = c.Interrupt(ctx)
		case <-ctx.Done():
		}
	}()
	if _, err := c.Query(ctx, writeProbe, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-cbErr:
		if err != errWithdrawn {
			t.Errorf("callback ctx cause = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("callback ctx was not cancelled")
	}
	if _, err := os.Stat(filepath.Join(dir, "out.txt")); err == nil {
		t.Fatal("the tool ran after the approval was withdrawn")
	}
	if got := outcomes(); len(got) == 0 || got[0] != "cancelled" {
		t.Errorf("outcomes = %v", got)
	}
}

func toolResultSays(turn *Turn, s string) bool {
	for _, ev := range turn.Events {
		if ev.Type == "user" && strings.Contains(string(ev.Message), s) {
			return true
		}
	}
	return false
}
