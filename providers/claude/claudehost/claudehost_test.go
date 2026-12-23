package claudehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/transport"

	"github.com/i-am-hero-dev/agents/host/hosttest"
	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
	"github.com/i-am-hero-dev/agents/providers/claude/client"
)

// model plays the agent for the conformance suite: each "tool Bash" prompt
// gets one Bash call, anything else is echoed. It counts prompts and tool
// results over the whole conversation, because the CLI may merge a prompt
// and a tool result into one user message. "background task" starts a
// background sub-agent that runs a long command (see subagent).
func model(r fakeapi.Request) fakeapi.Reply {
	if reply, ok := subagent(r, "sleep 60"); ok {
		return reply
	}
	prompts, results := 0, 0
	for _, m := range r.Messages {
		if m.Role == "user" {
			prompts += strings.Count(m.Text, "tool Bash")
			results += len(m.ToolResults)
		}
	}
	switch {
	case results < prompts:
		return fakeapi.Tool("Bash", map[string]any{"command": "echo probe > out.txt"})
	case prompts > 0 && len(r.Last().ToolResults) > 0:
		return fakeapi.Text("tool step done")
	}
	return fakeapi.Text("echo: " + r.Last().Text)
}

// subagent plays the parts of the background-task scenario: a main agent
// asked for a "background task" starts a sub-agent with the Agent tool (in
// the background, the CLI's default), and the sub-agent runs command with
// Bash, then says SUB-DONE. ok is false for any other request.
func subagent(r fakeapi.Request, command string) (reply fakeapi.Reply, ok bool) {
	if strings.Contains(r.Messages[0].Text, "SUBTASK:") {
		if len(r.Last().ToolResults) == 0 {
			return fakeapi.Tool("Bash", map[string]any{"command": command, "description": "sub-agent work"}), true
		}
		return fakeapi.Text("SUB-DONE"), true
	}
	// The CLI may put a task notification into the same request as a
	// prompt: count prompts against launches over the conversation.
	asked, launched := 0, 0
	for _, m := range r.Messages {
		asked += strings.Count(m.Text, "start a background task")
		for _, tr := range m.ToolResults {
			if strings.Contains(tr, "agentId:") {
				launched++
			}
		}
	}
	if asked > launched {
		return fakeapi.Tool("Agent", map[string]any{"description": "long work", "prompt": "SUBTASK: run the command", "subagent_type": "general-purpose"}), true
	}
	return fakeapi.Reply{}, false
}

// realClaude runs the real claude binary against a fake Anthropic API in a
// fresh HOME: nothing leaves the machine. It skips when claude is absent.
func realClaude(t *testing.T) []string {
	t.Helper()
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := fakeapi.Start(t, model)
	t.Cleanup(func() {
		if len(srv.Requests()) == 0 {
			t.Error("claude never reached the fake API")
		}
	})
	return srv.Env(home)
}

// TestClaudeConforms runs the provider-neutral suite on a real claude.
func TestClaudeConforms(t *testing.T) {
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	hosttest.Run(t, func(t *testing.T) agent.Session {
		env := realClaude(t)
		s, err := Open(Config{SessionConfig: client.SessionConfig{
			LockDir: t.TempDir(),
			Config:  client.Config{Model: "haiku", MaxTurns: 4, WorkDir: t.TempDir(), Env: env},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

func TestOpenRejectsOwnCallbacks(t *testing.T) {
	_, err := Open(Config{SessionConfig: client.SessionConfig{Config: client.Config{
		CanUseTool: func(context.Context, string, json.RawMessage, client.PermissionContext) (client.PermissionResult, error) {
			return client.Allow(), nil
		},
	}}})
	if err == nil {
		t.Fatal("Open took a CanUseTool")
	}
	if _, err := Open(Config{SessionConfig: client.SessionConfig{ID: "not-a-uuid"}}); err == nil {
		t.Fatal("Open took a bad id")
	}
}

// A host tells a session that another process holds from one whose agent is
// gone by agent.ErrHeld, also when it takes the session over.
func TestTakeOver_Held(t *testing.T) {
	locks := t.TempDir()
	s, err := Open(Config{SessionConfig: client.SessionConfig{LockDir: locks, Keeper: &transport.Keeper{Dir: t.TempDir()}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l, err := client.LockSession(locks, s.ID(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	ok, err := s.TakeOver(context.Background())
	if ok || !errors.Is(err, agent.ErrHeld) || !errors.Is(err, client.ErrHeldElsewhere) {
		t.Fatalf("held: %v, %v", ok, err)
	}
	if err := l.Unlock(); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.TakeOver(context.Background()); ok || err != nil {
		t.Fatalf("free, no agent: %v, %v", ok, err)
	}
}

func TestStates(t *testing.T) {
	dir := t.TempDir()
	var seen int
	s, err := Open(Config{SessionConfig: client.SessionConfig{
		LockDir: dir,
		Config: client.Config{
			Binary: filepath.Join(dir, "no-such-claude"), StderrFunc: func(string) {},
			OnEvent: func(client.Event) { seen++ },
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if s.State() != agent.StateIdle || s.Client() == nil || s.ID() == "" {
		t.Fatal("fresh session")
	}
	if err := s.Send(ctx, "hi"); err == nil || s.State() != agent.StateFailed {
		t.Fatalf("missing binary: %v, %s", err, s.State())
	}
	l, err := client.LockSession(dir, s.ID(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	// Compact starts the agent too: its result sets the state like Send's.
	if err := s.Compact(ctx); !errors.Is(err, agent.ErrHeld) || s.State() != agent.StateHeld {
		t.Fatalf("compact while held: %v, %s", err, s.State())
	}
	err = s.Reacquire(ctx)
	if !errors.Is(err, agent.ErrHeld) || !errors.Is(err, client.ErrHeldElsewhere) || s.State() != agent.StateHeld {
		t.Fatalf("held: %v, %s", err, s.State())
	}
	_ = l.Unlock()
	if err := s.Release(ctx); err != nil || s.State() != agent.StateHeld {
		t.Fatalf("release: %v %s", err, s.State())
	}
	if err := s.Interrupt(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil || s.State() != agent.StateClosed {
		t.Fatalf("close: %v %s", err, s.State())
	}
	if _, err := s.Events(ctx, 0); !errors.Is(err, agent.ErrLogClosed) {
		t.Fatal(err)
	}
}

func TestCanUseToolAnswers(t *testing.T) {
	s, err := Open(Config{})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(d agent.Decision) (client.PermissionResult, error) {
		ch, _ := s.Events(context.Background(), s.Log().Last())
		go func() {
			e := <-ch
			_ = s.Approve(context.Background(), e.Approval.ID, d)
		}()
		return s.canUseTool(context.Background(), "Bash", json.RawMessage(`{"command":"ls"}`), client.PermissionContext{RequestID: "r1"})
	}
	for _, d := range []agent.Decision{{Allow: true}, {Allow: true, Input: json.RawMessage(`{"command":"pwd"}`)}, {}, {Message: "why"}} {
		if _, err := ask(d); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.canUseTool(ctx, "Bash", nil, client.PermissionContext{RequestID: "r2"}); err == nil {
		t.Fatal("timeout answered without an error")
	}
	if len(s.Pending()) != 0 {
		t.Fatal("pending left over")
	}
}

func stream(line string) *claudecli.StreamEvent { return claudecli.ParseStreamLine([]byte(line)) }

func TestConvert(t *testing.T) {
	now := time.Now()
	cases := []struct {
		e    client.Event
		want string
	}{
		{client.Event{Kind: client.EventSent, Text: "a", Steer: true}, "sent:a!"},
		{client.Event{Kind: client.EventAccepted, Text: "a", Stream: stream(`{"type":"user","isReplay":true}`)}, "accepted:a"},
		{client.Event{Kind: client.EventStarted, Resumed: true}, "started:R"},
		{client.Event{Kind: client.EventStopped, Text: "idle"}, "stopped:idle"},
		{client.Event{Kind: client.EventExited, Err: errors.New("exit 3")}, "exited:exit 3"},
		{client.Event{Kind: client.EventExited}, "exited:"},
		{client.Event{Kind: client.EventPermission, Permission: &client.PermissionEvent{RequestID: "r"}}, ""},
		{client.Event{Kind: client.EventPermissionDone, Permission: &client.PermissionEvent{RequestID: "r", ToolName: "Bash", Outcome: "timeout"}}, "approval_done:r:timeout"},
		{client.Event{Kind: client.EventStream, Stream: stream(`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"x"},{"type":"text","text":"hi"},{"type":"text","text":" "},{"type":"tool_use","id":"t1","name":"Bash","input":{}}]}}`)}, "text:hi tool_use:t1:Bash"},
		{client.Event{Kind: client.EventStream, Stream: stream(`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"x"}]}}`)}, "other"},
		{client.Event{Kind: client.EventStream, Stream: stream(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"out","is_error":true},{"type":"tool_result","tool_use_id":"t2","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}}`)}, "tool_result:t1:out:E tool_result:t2:a\nb"},
		{client.Event{Kind: client.EventStream, Stream: stream(`{"type":"user","message":{"content":"plain"}}`)}, ""},
		{client.Event{Kind: client.EventStream, Stream: stream(`{"type":"user","message":{"content":[{"type":"text","text":"x"}]}}`)}, ""},
		{client.Event{Kind: client.EventStream, Stream: stream(`{"type":"assistant","message":"bad"}`)}, "other"},
		{client.Event{Kind: client.EventStream, Stream: stream(`{"type":"result","is_error":true,"total_cost_usd":0.25,"result":"R"}`)}, "turn_end:R:0.25:E"},
		{client.Event{Kind: client.EventStream, Stream: stream(`{"type":"system","subtype":"init"}`)}, "other"},
		{client.Event{Kind: "unknown"}, ""},
	}
	for _, c := range cases {
		c.e.Time = now
		var got []string
		for _, he := range Convert(c.e) {
			if !he.Time.Equal(now) {
				t.Errorf("%s: time not kept", c.want)
			}
			got = append(got, describe(he))
		}
		if g := strings.Join(got, " "); g != c.want {
			t.Errorf("Convert(%s) = %q, want %q", c.e.Kind, g, c.want)
		}
	}
	if raw(nil) != nil {
		t.Error("raw(nil)")
	}
}

func describe(e agent.Event) string {
	s := string(e.Kind)
	switch e.Kind {
	case agent.EventSent, agent.EventAccepted, agent.EventText, agent.EventStopped:
		s += ":" + e.Text
	case agent.EventStarted:
		if e.Resumed {
			s += ":R"
		}
	case agent.EventExited:
		s += ":" + e.Err
	case agent.EventApprovalDone:
		s += ":" + e.Approval.ID + ":" + e.Approval.Outcome
	case agent.EventToolUse:
		s += ":" + e.Tool.ID + ":" + e.Tool.Name
	case agent.EventToolResult:
		s += ":" + e.Tool.ID + ":" + e.Tool.Output
		if e.Tool.IsError {
			s += ":E"
		}
	case agent.EventTurnEnd:
		s += ":" + e.Turn.Text + ":" + strings.TrimRight(strings.TrimRight(jsonNum(e.Turn.CostUSD), "0"), ".")
		if e.Turn.IsError {
			s += ":E"
		}
	}
	if e.Steer {
		s += "!"
	}
	return s
}

func jsonNum(f float64) string { b, _ := json.Marshal(f); return string(b) }

func TestOpenChecksCapabilities(t *testing.T) {
	ws := t.TempDir()
	_, err := Open(Config{SessionConfig: client.SessionConfig{Config: client.Config{WorkDir: ws, Transport: transport.DockerRun{Image: "x"}}}})
	if !errors.Is(err, agent.ErrUnsupported) || !strings.Contains(err.Error(), "transport.DockerRun cannot resume") {
		t.Fatalf("DockerRun: %v", err)
	}
	s, err := Open(Config{AllowNoResume: true, SessionConfig: client.SessionConfig{Config: client.Config{WorkDir: ws, Transport: transport.DockerRun{Image: "x"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if c := s.Capabilities(); c.Resume || c.Release {
		t.Fatalf("no-resume session claims %+v", c)
	}
	if err := s.Release(context.Background()); !errors.Is(err, agent.ErrUnsupported) {
		t.Fatalf("Release without resume: %v", err)
	}
	_ = s.Close()
	home := t.TempDir()
	c := Capabilities(client.Config{WorkDir: ws, Env: []string{"HOME=" + home}})
	if c.TranscriptDir != transport.LocalTranscriptDir(home, ws) {
		t.Fatalf("HOME from Env not used: %+v", c)
	}
	if c := Capabilities(client.Config{WorkDir: ws, Transport: transport.SSH{}, Env: []string{"HOME=" + home}}); c.TranscriptDir != "" {
		t.Fatalf("remote HOME taken as local: %+v", c)
	}
}

// The last result of a process that ended can arrive after its successor
// started: each process's total_cost_usd counts against its own.
func TestCostPerProcess(t *testing.T) {
	s := &Session{log: agent.NewEventLog(0, 0)}
	result := func(total float64) *claudecli.StreamEvent {
		return claudecli.ParseStreamLine(fmt.Appendf(nil, `{"type":"result","subtype":"success","total_cost_usd":%g}`, total))
	}
	s.emit(client.Event{Kind: client.EventStarted, Proc: 1})
	s.emit(client.Event{Kind: client.EventStarted, Proc: 2})
	s.emit(client.Event{Kind: client.EventStream, Proc: 1, Stream: result(0.5)})
	s.emit(client.Event{Kind: client.EventExited, Proc: 1})
	s.emit(client.Event{Kind: client.EventStream, Proc: 2, Stream: result(0.2)})
	s.emit(client.Event{Kind: client.EventStream, Proc: 2, Stream: result(0.25)})
	if got := s.SpentUSD(); math.Abs(got-0.75) > 1e-9 {
		t.Fatalf("spent = %g, want 0.75", got)
	}
	select {
	case <-s.procNum(1).exited:
	default:
		t.Fatal("process 1 is not marked exited")
	}
}

// A goal event comes from the journal line of the text that proved it: the two
// have different Sources, or a consumer would drop the goal as a repeat.
func TestKeptGoalHasItsOwnSource(t *testing.T) {
	s := &Session{kept: true, log: agent.NewEventLog(0, 0)}
	line := claudecli.ParseStreamLine([]byte(`{"type":"assistant","message":{"model":"m","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}`))
	for _, seq := range []int64{7, 9} {
		s.emit(client.Event{Kind: client.EventStream, Seq: seq, Keeper: "k", Stream: line})
		s.emit(client.Event{Kind: client.EventGoal, Seq: seq, Keeper: "k", Goal: &agent.GoalApplied{Version: 2, Method: agent.GoalByGuidance}})
	}
	evs, _ := s.log.Since(0)
	seen := map[agent.Source]bool{}
	for _, e := range evs {
		if e.Source == nil || seen[*e.Source] {
			t.Fatalf("%s shares its source %+v", e.Kind, e.Source)
		}
		seen[*e.Source] = true
	}
	if last := evs[len(evs)-1]; last.Kind != agent.EventGoal || last.Source.Seq != 9 || last.Source.Part == 0 {
		t.Fatalf("the last event: %s %+v", last.Kind, last.Source)
	}
}

// A kept session's approval read from the journal as settled history is
// published but cannot be answered; a pending one can.
func TestKeptSettledApprovalNotAnswerable(t *testing.T) {
	s := &Session{kept: true, log: agent.NewEventLog(0, 0)}
	s.emit(client.Event{Kind: client.EventPermission, Seq: 1, Keeper: "k", Settled: true,
		Permission: &client.PermissionEvent{RequestID: "A", ToolName: "Bash"}})
	s.emit(client.Event{Kind: client.EventPermission, Seq: 4, Keeper: "k",
		Permission: &client.PermissionEvent{RequestID: "B", ToolName: "Bash"}})
	if err := s.Approve(context.Background(), "A", agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
		t.Fatalf("answering settled history: %v", err)
	}
	if err := s.Approve(context.Background(), "B", agent.Decision{Allow: true}); err != nil {
		t.Fatal(err)
	}
	n := 0
	evs, _ := s.log.Since(0)
	for _, e := range evs {
		if e.Kind == agent.EventApproval {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d approval events, want 2", n)
	}
}
