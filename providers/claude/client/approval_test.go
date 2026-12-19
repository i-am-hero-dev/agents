package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func permReq(id string) incomingControlRequest {
	var r incomingControlRequest
	_ = json.Unmarshal([]byte(`{"type":"control_request","request_id":"`+id+`","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"},"tool_use_id":"tu1"}}`), &r)
	return r
}

func TestApprovalTimeoutDenies(t *testing.T) {
	c := &Client{cfg: Config{
		ApprovalTimeout:        30 * time.Millisecond,
		ApprovalTimeoutMessage: "nobody answered",
		CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
			<-ctx.Done()
			return Allow(), nil // too late: must not win
		},
	}}
	data, err := c.dispatchControl(permReq("p1"))
	if err != nil || data["behavior"] != "deny" || data["message"] != "nobody answered" {
		t.Fatalf("data = %v, err = %v", data, err)
	}
}

func TestApprovalTimeoutOverridesCallbackTimeout(t *testing.T) {
	c := &Client{cfg: Config{
		CallbackTimeout: 10 * time.Millisecond,
		ApprovalTimeout: NoTimeout,
		CanUseTool: func(context.Context, string, json.RawMessage, PermissionContext) (PermissionResult, error) {
			time.Sleep(100 * time.Millisecond)
			return Allow(), nil
		},
	}}
	data, err := c.dispatchControl(permReq("p1"))
	if err != nil || data["behavior"] != "allow" {
		t.Fatalf("data = %v, err = %v", data, err)
	}
}

func TestRunCallbackNoTimeoutAndSessionEnd(t *testing.T) {
	c := &Client{}
	c.baseCtx, c.baseCancel = context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); c.baseCancel() }()
	_, err := c.runCallback("x", NoTimeout, func(ctx context.Context) (map[string]any, error) {
		select {} // ignores ctx entirely
	})
	if err == nil || !strings.Contains(err.Error(), "session ended") {
		t.Fatalf("err = %v", err)
	}
}

func TestControlCancelWithdrawsApproval(t *testing.T) {
	c := &Client{cfg: Config{
		ApprovalTimeout: NoTimeout,
		CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
			<-ctx.Done()
			return PermissionResult{}, ctx.Err()
		},
	}}
	done := make(chan error, 1)
	go func() { _, err := c.dispatchControl(permReq("p9")); done <- err }()
	for {
		c.inflightMu.Lock()
		n := len(c.inflight)
		c.inflightMu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.handleControlCancel([]byte(`{"type":"control_cancel_request","request_id":"unknown"}`))
	c.handleControlCancel([]byte(`not json`))
	c.handleControlCancel([]byte(`{"type":"control_cancel_request","request_id":"p9"}`))
	select {
	case err := <-done:
		if !errors.Is(err, errWithdrawn) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callback not cancelled")
	}
}

// fakePerm asks for one permission per user line, then reports the
// control_response it got back as the result text. A line with CANCEL makes it
// withdraw the request instead and end the turn.
func fakePerm(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake binary uses /bin/sh")
	}
	path := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      rid=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '%s\n' "{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"$rid\"}}"
      continue ;;
    *control_response*)
      b=$(printf '%s' "$line" | sed -n 's/.*"behavior":"\([a-z]*\)".*/\1/p')
      printf '%s\n' "{\"type\":\"result\",\"subtype\":\"success\",\"result\":\"$b\"}"
      continue ;;
    *CANCEL*)
      printf '%s\n' '{"type":"control_request","request_id":"perm-c","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{}}}'
      printf '%s\n' '{"type":"control_cancel_request","request_id":"perm-c"}'
      printf '%s\n' '{"type":"result","subtype":"error_during_execution","result":"interrupted"}'
      continue ;;
  esac
  printf '%s\n' '{"type":"control_request","request_id":"perm-1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"},"tool_use_id":"tu1"}}'
done
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPermissionEventsAndTimeoutOverWire(t *testing.T) {
	var log eventLog
	c, err := New(context.Background(), Config{
		Binary:          fakePerm(t),
		OnEvent:         log.add,
		ApprovalTimeout: time.Second,
		CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
			<-ctx.Done()
			return Allow(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	turn, err := c.Query(context.Background(), "go", nil)
	if err != nil || turn.Text != "deny" {
		t.Fatalf("turn = %+v, err = %v", turn, err)
	}
	turn, err = c.Query(context.Background(), "CANCEL", nil)
	if err != nil || turn.Text != "interrupted" {
		t.Fatalf("turn = %+v, err = %v", turn, err)
	}
	log.wait(t, "permission permission_done")
	var outcomes []string
	deadline := time.Now().Add(5 * time.Second)
	for len(outcomes) < 2 && time.Now().Before(deadline) {
		outcomes = outcomes[:0]
		log.mu.Lock()
		for _, e := range log.evs {
			if e.Kind == EventPermissionDone {
				outcomes = append(outcomes, e.Permission.Outcome)
			}
			if e.Kind == EventPermission && e.Permission.ToolName != "Bash" {
				t.Errorf("permission event %+v", e.Permission)
			}
		}
		log.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if strings.Join(outcomes, ",") != "timeout,cancelled" {
		t.Errorf("outcomes = %v", outcomes)
	}
}
