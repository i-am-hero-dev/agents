package client

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
)

// subagentModel plays a main agent that starts one sub-agent with the Agent
// tool (in the background unless foreground), and the sub-agent, which runs
// command with Bash and then says SUB-WORDS. The main agent says MAIN-WORDS.
func subagentModel(command string, foreground bool) fakeapi.Script {
	return func(r fakeapi.Request) fakeapi.Reply {
		first := r.Messages[0].Text
		results := 0
		for _, m := range r.Messages {
			results += len(m.ToolResults)
		}
		sub := strings.Contains(first, "SUBTASK") && !strings.Contains(first, "Start a sub-agent")
		switch {
		case sub && results == 0:
			return fakeapi.Tool("Bash", map[string]any{"command": command, "description": "sub-agent work"})
		case sub:
			return fakeapi.Text("SUB-WORDS")
		case results == 0:
			in := map[string]any{"description": "probe", "prompt": "SUBTASK: run the command", "subagent_type": "general-purpose"}
			if foreground {
				in["run_in_background"] = false
			}
			return fakeapi.Tool("Agent", in)
		default:
			return fakeapi.Text("MAIN-WORDS")
		}
	}
}

// eventLog collects events for assertions; safe for concurrent use.
type subEvents struct {
	mu  sync.Mutex
	evs []Event
}

func (l *subEvents) add(e Event) { l.mu.Lock(); l.evs = append(l.evs, e); l.mu.Unlock() }

func (l *subEvents) all() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Event(nil), l.evs...)
}

func allowAll(context.Context, string, json.RawMessage, PermissionContext) (PermissionResult, error) {
	return Allow(), nil
}

// TestSession_BackgroundSubagent: the main turn ends while its background
// sub-agent works; Tasks lists it, its lines carry its agent id, the turn's
// text is the main agent's only, and the turn the CLI then starts by itself
// counts as busy. Real claude, fake API.
func TestSession_BackgroundSubagent(t *testing.T) {
	env := fakeClaude(t, subagentModel("sleep 2 && echo done > sub.txt", false))
	wd := t.TempDir()
	var log subEvents
	s, err := OpenSession(SessionConfig{Config: Config{Model: "haiku", WorkDir: wd, Env: env, CanUseTool: allowAll, OnEvent: log.add}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	turn, err := s.Query(ctx, "Start a sub-agent for SUBTASK", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Text != "MAIN-WORDS" {
		t.Fatalf("turn text %q", turn.Text)
	}
	tasks := s.Tasks()
	if len(tasks) != 1 || !tasks[0].Background || tasks[0].SubagentType != "general-purpose" {
		t.Fatalf("tasks right after the turn: %+v", tasks)
	}
	if !s.Active() {
		t.Fatal("not active while a sub-agent runs")
	}
	id := tasks[0].TaskID

	// The CLI's own turn after the sub-agent: busy while it runs, then
	// nothing is left.
	var sawBusy bool
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if len(s.Tasks()) == 0 && !s.Busy() && results(log.all()) >= 2 {
			break
		}
		if len(s.Tasks()) == 0 && s.Busy() {
			sawBusy = true
		}
		time.Sleep(2 * time.Millisecond)
	}
	if len(s.Tasks()) != 0 || s.Active() || results(log.all()) < 2 {
		t.Fatalf("after the sub-agent: tasks %+v, active %v, results %d", s.Tasks(), s.Active(), results(log.all()))
	}
	if _, err := os.Stat(filepath.Join(wd, "sub.txt")); err != nil {
		t.Fatal("the sub-agent's command did not run")
	}

	var subLines, subText int
	var started, ended bool
	for _, e := range log.all() {
		if e.Kind != EventStream {
			continue
		}
		if e.Stream.IsSubagent() {
			subLines++
			if e.Stream.AgentID != id {
				t.Fatalf("sub-agent line with agent id %q, want %q", e.Stream.AgentID, id)
			}
			if strings.Contains(e.Stream.AssistantText(), "SUB-WORDS") {
				subText++
			}
		}
		if tk := e.Stream.Task(); tk != nil && tk.TaskID == id {
			started = started || tk.Kind == "started"
			ended = ended || tk.Ended()
		}
	}
	if subLines < 3 || subText != 1 || !started || !ended {
		t.Fatalf("sub-agent lines %d (with its words %d), started %v, ended %v", subLines, subText, started, ended)
	}
	t.Logf("sub-agent %s: %d lines, busy during the CLI's own turn: %v", id, subLines, sawBusy)
	if !sawBusy {
		t.Fatal("the CLI's own turn after the sub-agent never counted as busy")
	}
}

func results(evs []Event) int {
	n := 0
	for _, e := range evs {
		if e.Kind == EventStream && e.Stream.IsResult() {
			n++
		}
	}
	return n
}

// TestSession_StopWithSubagent: Stop does not wait for a long sub-agent;
// the sub-agent is killed and its command never finishes.
func TestSession_StopWithSubagent(t *testing.T) {
	env := fakeClaude(t, subagentModel("sleep 30 && echo done > sub.txt", false))
	wd := t.TempDir()
	var log subEvents
	s, err := OpenSession(SessionConfig{Config: Config{Model: "haiku", WorkDir: wd, Env: env, CanUseTool: allowAll, OnEvent: log.add}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := s.Query(ctx, "Start a sub-agent for SUBTASK", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the sub-agent runs its command", func() bool { return hasToolUse(log.all(), "Bash") })
	t0 := time.Now()
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("Stop took %v", d)
	}
	var killed bool
	for _, e := range log.all() {
		if e.Kind == EventStream {
			if tk := e.Stream.Task(); tk != nil && tk.Ended() && tk.Status != "completed" {
				killed = true
			}
		}
	}
	if !killed {
		t.Fatal("no task event says the sub-agent was stopped")
	}
	t.Logf("Stop returned in %v", time.Since(t0).Round(time.Millisecond))
}

// TestSession_StopTask stops one sub-agent; the session goes on.
func TestSession_StopTask(t *testing.T) {
	env := fakeClaude(t, subagentModel("sleep 30 && echo done > sub.txt", false))
	wd := t.TempDir()
	var log subEvents
	s, err := OpenSession(SessionConfig{Config: Config{Model: "haiku", WorkDir: wd, Env: env, CanUseTool: allowAll, OnEvent: log.add}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := s.Query(ctx, "Start a sub-agent for SUBTASK", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the sub-agent runs its command", func() bool { return hasToolUse(log.all(), "Bash") })
	id := s.Tasks()[0].TaskID
	if err := s.StopTask(ctx, id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the task ends", func() bool { return len(s.Tasks()) == 0 })
	waitFor(t, "the session is idle", func() bool { return !s.Active() })
	if turn, err := s.Query(ctx, "hello", nil); err != nil || turn.Text != "MAIN-WORDS" {
		t.Fatalf("after StopTask: %+v %v", turn, err)
	}
	if _, err := os.Stat(filepath.Join(wd, "sub.txt")); err == nil {
		t.Fatal("the stopped sub-agent's command finished")
	}
	if err := s.StopTask(ctx, "no-such-task"); err != nil {
		t.Fatalf("unknown task: %v", err)
	}
}

// TestSession_ForegroundSubagent: run_in_background:false keeps the
// sub-agent inside the turn: its lines come before the one result, and no
// task is left. Its last words are not a line of their own: they reach the
// main agent in the Agent tool's result (verified on 2.1.352).
func TestSession_ForegroundSubagent(t *testing.T) {
	env := fakeClaude(t, subagentModel("echo done > sub.txt", true))
	var log subEvents
	s, err := OpenSession(SessionConfig{Config: Config{Model: "haiku", WorkDir: t.TempDir(), Env: env, CanUseTool: allowAll, OnEvent: log.add}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	turn, err := s.Query(ctx, "Start a sub-agent for SUBTASK", nil)
	if err != nil || turn.Text != "MAIN-WORDS" {
		t.Fatalf("turn %+v %v", turn, err)
	}
	var subTool bool
	var started *claudecli.TaskEvent
	for _, e := range turn.Events {
		if e.IsSubagent() && e.IsAssistant() {
			if m := e.AssistantMessage(); m != nil && len(m.Content) > 0 && m.Content[0].Name == "Bash" {
				subTool = true
			}
		}
		if tk := e.Task(); tk != nil && tk.Kind == "started" {
			started = tk
		}
	}
	if !subTool || started == nil || started.Background || len(s.Tasks()) != 0 || s.Active() || results(log.all()) != 1 {
		t.Fatalf("sub-agent tool in the turn %v, started %+v, tasks %+v, results %d", subTool, started, s.Tasks(), results(log.all()))
	}
}

func hasToolUse(evs []Event, name string) bool {
	for _, e := range evs {
		if e.Kind == EventStream && e.Stream.IsAssistant() && e.Stream.IsSubagent() {
			if m := e.Stream.AssistantMessage(); m != nil {
				for _, b := range m.Content {
					if b.Type == "tool_use" && b.Name == name {
						return true
					}
				}
			}
		}
	}
	return false
}
