//go:build integration

package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

func TestReconnectDuringTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		answer(w, "resp_turn", "reconnected turn")
	}))
	defer func() { unblock.Do(func() { close(release) }); server.Close() }()
	config := startAppServer(t, ctx, modelConfig(server.URL))
	stopHost, saved := runHostProcess(t, ctx, config, "test turn", false)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("Codex did not reach the test model")
	}
	stopHost()
	config.ThreadID = saved.ThreadID
	wrongWorkspace := config
	wrongWorkspace.Cwd = t.TempDir()
	wrong := openTestSession(t, wrongWorkspace)
	if err := wrong.Attach(ctx); err == nil || !strings.Contains(err.Error(), "workspace differs") {
		t.Fatalf("resuming from a different workspace: %v", err)
	}

	second := openTestSession(t, config)
	if err := second.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	if second.State() != agent.StateBusy {
		t.Fatalf("reattached state = %s", second.State())
	}
	events := followTestSession(t, ctx, second)
	for e := range events {
		if e.Err == ErrHistoryGap.Error() {
			break
		}
	}
	if ctx.Err() != nil {
		t.Fatal("missing history gap")
	}
	unblock.Do(func() { close(release) })
	if result := awaitEvent(t, events, agent.EventTurnEnd).Turn; result.IsError || result.Text != "reconnected turn" {
		t.Fatalf("reattached turn result = %+v", result)
	}
}

func TestReconnectDuringApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) == 1 {
			args, _ := json.Marshal(map[string]string{"cmd": "printf x >> approval-result", "sandbox_permissions": "require_escalated", "justification": "Allow the isolated acceptance test to mark one execution?"})
			modelResponse(w, "resp_tool", map[string]any{"type": "function_call", "id": "fc_test", "call_id": "call_test", "name": "exec_command", "arguments": string(args), "status": "completed"})
			return
		}
		answer(w, "resp_done", "approved once")
	}))
	defer server.Close()
	config := startAppServer(t, ctx, modelConfig(server.URL)+"\n[features]\nunified_exec = true\n")
	config.ApprovalPolicy = "on-request"
	stopHost, saved := runHostProcess(t, ctx, config, "run the acceptance test command", true)
	marker := filepath.Join(config.Cwd, "approval-result")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("command ran before approval: %v", err)
	}
	stopHost()
	config.ThreadID = saved.ThreadID
	second := openTestSession(t, config)
	events := followTestSession(t, ctx, second)
	if err := second.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	replayed := awaitEvent(t, events, agent.EventApproval).Approval
	if saved.ApprovalID != replayed.ID {
		t.Fatalf("replayed ID %s, wanted %s", replayed.ID, saved.ApprovalID)
	}
	if err := second.Approve(ctx, replayed.ID, agent.Decision{Allow: true}); err != nil {
		t.Fatal(err)
	}
	if err := second.Approve(ctx, replayed.ID, agent.Decision{Allow: true}); err != agent.ErrUnknownApproval {
		t.Fatalf("second answer = %v", err)
	}
	if result := awaitEvent(t, events, agent.EventTurnEnd).Turn; result.IsError || result.Text != "approved once" {
		t.Fatalf("approval turn result = %+v", result)
	}
	got, err := os.ReadFile(marker)
	if err != nil || string(got) != "x" {
		t.Fatalf("command execution marker = %q, %v", got, err)
	}
}

type hostState struct {
	ThreadID   string
	ApprovalID string
}

type hostProcessConfig struct {
	Config          Config
	Prompt          string
	WaitForApproval bool
	StatePath       string
}

func runHostProcess(t *testing.T, ctx context.Context, config Config, prompt string, waitApproval bool) (func(), hostState) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	args, err := json.Marshal(hostProcessConfig{Config: config, Prompt: prompt, WaitForApproval: waitApproval, StatePath: path})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHostProcess$")
	cmd.Env = append(cmd.Environ(), "CODEX_TEST_HOST_PROCESS="+string(args))
	log, err := os.Create(filepath.Join(t.TempDir(), "host.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		_ = log.Close()
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			_ = log.Close()
		})
	}
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			if b, err := os.ReadFile(log.Name()); err == nil {
				t.Logf("host process: %s", b)
			}
		}
	})
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if b, err := os.ReadFile(path); err == nil {
			var saved hostState
			if err := json.Unmarshal(b, &saved); err != nil {
				t.Fatal(err)
			}
			return stop, saved
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("host process did not save thread state")
		case <-tick.C:
		}
	}
}

func TestHostProcess(t *testing.T) {
	raw := os.Getenv("CODEX_TEST_HOST_PROCESS")
	if raw == "" {
		t.Skip("host process helper")
	}
	var args hostProcessConfig
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	s := openTestSession(t, args.Config)
	events := followTestSession(t, ctx, s)
	if err := s.Send(ctx, args.Prompt); err != nil {
		t.Fatal(err)
	}
	state := hostState{ThreadID: s.ThreadID()}
	if args.WaitForApproval {
		state.ApprovalID = awaitEvent(t, events, agent.EventApproval).Approval.ID
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	tmp := args.StatePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, args.StatePath); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	t.Fatal("host test process was not stopped")
}

func openTestSession(t *testing.T, config Config) *Session {
	t.Helper()
	s, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func followTestSession(t *testing.T, ctx context.Context, s *Session) <-chan agent.Event {
	t.Helper()
	events, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func awaitEvent(t *testing.T, events <-chan agent.Event, kind agent.EventKind) agent.Event {
	t.Helper()
	var seen []string
	for e := range events {
		if e.Kind == kind {
			return e
		}
		seen = append(seen, fmt.Sprintf("%s %s %s", e.Kind, e.Err, e.Raw))
		if e.Kind == agent.EventTurnEnd && kind == agent.EventApproval {
			break
		}
	}
	t.Fatalf("did not receive %s; events: %s", kind, strings.Join(seen, "\n"))
	return agent.Event{}
}

func modelConfig(url string) string {
	return fmt.Sprintf(`model = "gpt-5.4"
model_provider = "test"
web_search = "disabled"
[model_providers.test]
name = "test"
base_url = %q
wire_api = "responses"
requires_openai_auth = false
request_max_retries = 0
stream_max_retries = 0
`, url)
}

func answer(w http.ResponseWriter, id, text string) {
	modelResponse(w, id, map[string]any{"type": "message", "id": "msg_test", "role": "assistant", "status": "completed", "content": []any{
		map[string]any{"type": "output_text", "text": text, "annotations": []any{}},
	}})
}

func modelResponse(w http.ResponseWriter, id string, item map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	write := func(kind string, fields map[string]any) {
		fields["type"] = kind
		data, _ := json.Marshal(fields)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
	}
	write("response.created", map[string]any{"response": map[string]any{"id": id}})
	write("response.output_item.added", map[string]any{"output_index": 0, "item": item})
	write("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	write("response.completed", map[string]any{"response": map[string]any{"id": id, "output": []any{item}, "usage": map[string]int{"input_tokens": 12, "output_tokens": 3, "total_tokens": 15}}})
}

func TestSteerInterruptAndStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	entered := make(chan struct{}, 8)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	t.Cleanup(model.Close)
	config := startAppServer(t, ctx, modelConfig(model.URL))
	s := openTestSession(t, config)
	events := followTestSession(t, ctx, s)
	if err := s.Interrupt(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "start a turn"); err != nil {
		t.Fatal(err)
	}
	_ = awaitEvent(t, events, agent.EventAccepted)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("model did not receive the first turn")
	}
	if err := s.Send(ctx, "steer this turn"); err != nil {
		t.Fatal(err)
	}
	if e := awaitEvent(t, events, agent.EventAccepted); !e.Steer {
		t.Fatalf("accepted as new turn: %+v", e)
	}
	if err := s.Interrupt(ctx); err != nil {
		t.Fatal(err)
	}
	_ = awaitEvent(t, events, agent.EventTurnEnd)
	if err := s.Send(ctx, "restart the turn"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("model did not receive the second turn")
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	_ = awaitEvent(t, events, agent.EventExited)
	if s.State() != agent.StateIdle {
		t.Fatalf("state after Stop %s", s.State())
	}
}
