package claudehost

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/providers/claude/client"
)

// subHost is a host whose agent starts a background sub-agent that runs
// command (see subagent), and one session of it in a fresh work dir.
func subHost(t *testing.T, command string, cfg host.Config) (*host.Host, agent.Session, string) {
	t.Helper()
	cfg.Open = claudeOpenerWith(t, func(r fakeapi.Request) fakeapi.Reply {
		if reply, ok := subagent(r, command); ok {
			return reply
		}
		return fakeapi.Text("OK")
	})
	h := claudeHost(t, cfg)
	work := t.TempDir()
	s, err := h.Create(host.Spec{ID: client.NewSessionID(), WorkDir: work, Model: "haiku"})
	if err != nil {
		t.Fatal(err)
	}
	return h, s, work
}

// collector follows a session's events, allows every approval, and keeps
// what it saw.
type collector struct {
	mu  sync.Mutex
	evs []agent.Event
}

func collect(t *testing.T, s agent.Session) *collector {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	c := &collector{}
	go func() {
		for e := range ch {
			if e.Kind == agent.EventApproval {
				_ = s.Approve(ctx, e.Approval.ID, agent.Decision{Allow: true})
			}
			c.mu.Lock()
			c.evs = append(c.evs, e)
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *collector) all() []agent.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]agent.Event(nil), c.evs...)
}

// find returns the first event that match says yes to.
func (c *collector) find(match func(agent.Event) bool) *agent.Event {
	for _, e := range c.all() {
		if match(e) {
			return &e
		}
	}
	return nil
}

// wait waits up to a minute for an event that match says yes to.
func (c *collector) wait(t *testing.T, what string, match func(agent.Event) bool) agent.Event {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		if e := c.find(match); e != nil {
			return *e
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
	return agent.Event{}
}

func taskEnded(e agent.Event) bool {
	return e.Kind == agent.EventTask && e.Task.Status != agent.TaskRunning
}

func subTool(e agent.Event) bool {
	return e.Kind == agent.EventToolUse && e.Agent != nil && e.Tool.Name == "Bash"
}

// TestHost_SubagentEvents: the main turn ends while its sub-agent works.
// The session stays busy and is not stopped for idleness; the sub-agent's
// events and its approval name it; task events report it started and
// completed. Real claude, fake API.
func TestHost_SubagentEvents(t *testing.T) {
	const idle = 300 * time.Millisecond
	h, s, work := subHost(t, "sleep 3 && echo done > sub.txt", host.Config{IdleAfter: idle})
	got := collect(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := h.Send(ctx, s.ID(), "start a background task"); err != nil {
		t.Fatal(err)
	}
	started := got.wait(t, "task started", func(e agent.Event) bool { return e.Kind == agent.EventTask }).Task
	got.wait(t, "main turn end", func(e agent.Event) bool { return e.Kind == agent.EventTurnEnd })
	got.wait(t, "the sub-agent's command", subTool)

	// The command sleeps 3s: ten idle periods with no event at all.
	time.Sleep(5 * idle)
	if st := s.State(); st != agent.StateBusy {
		t.Fatalf("state while the sub-agent works = %s", st)
	}
	if info := h.List()[0]; len(info.Tasks) != 1 || info.Tasks[0].ID != started.ID {
		t.Fatalf("Info.Tasks = %+v", info.Tasks)
	}
	if e := got.find(func(e agent.Event) bool { return e.Kind == agent.EventStopped }); e != nil {
		t.Fatalf("stopped while a sub-agent ran: %+v", e)
	}

	end := got.wait(t, "task end", func(e agent.Event) bool { return taskEnded(e) && e.Task.ID == started.ID }).Task
	// The sub-agent's own command is reported as a task too, under it.
	bash := got.find(func(e agent.Event) bool { return e.Kind == agent.EventTask && e.Task.ParentID == started.ID })
	if bash == nil || bash.Task.ToolUseID != subToolID(got) {
		t.Fatalf("the sub-agent's command as a task: %+v", bash)
	}
	if end.Status != "completed" || end.Summary == "" {
		t.Fatalf("task end = %+v", end)
	}
	if _, err := os.Stat(filepath.Join(work, "sub.txt")); err != nil {
		t.Fatal("the sub-agent's command did not run")
	}
	if started.Agent != "general-purpose" || !started.Background || started.ToolUseID == "" {
		t.Fatalf("task started = %+v", started)
	}
	call := got.find(subTool)
	if call.Agent.ID != started.ID || call.Agent.ToolUseID != started.ToolUseID {
		t.Fatalf("sub-agent tool call from %+v, task %+v", call.Agent, started)
	}
	a := got.find(func(e agent.Event) bool { return e.Kind == agent.EventApproval && e.Approval.Tool == "Bash" })
	if a == nil || a.Approval.AgentID != started.ID {
		t.Fatalf("approval of the sub-agent's command: %+v", a)
	}
	words := got.find(func(e agent.Event) bool { return e.Kind == agent.EventText && e.Text == "SUB-DONE" })
	if words == nil || words.Agent == nil || words.Agent.ID != started.ID {
		t.Fatalf("the sub-agent's words: %+v", words)
	}
	for _, e := range got.all() {
		if e.Kind == agent.EventText && e.Agent == nil && e.Text == "SUB-DONE" {
			t.Fatal("sub-agent text reported as the main agent's")
		}
	}
	// Once the task is over (and the turn the agent takes after it), idle
	// eviction works again.
	got.wait(t, "idle stop", func(e agent.Event) bool { return e.Kind == agent.EventStopped })
}

// TestHost_StopWithSubagentRunning: Stop does not wait for a sub-agent
// whose command takes 30s; the sub-agent is stopped and the command never
// finishes.
func TestHost_StopWithSubagentRunning(t *testing.T) {
	h, s, work := subHost(t, "sleep 30 && echo done > sub.txt", host.Config{})
	got := collect(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := h.Send(ctx, s.ID(), "start a background task"); err != nil {
		t.Fatal(err)
	}
	got.wait(t, "the sub-agent's command", subTool)
	t0 := time.Now()
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	took := time.Since(t0)
	if took > 5*time.Second {
		t.Fatalf("Stop took %v", took)
	}
	end := got.wait(t, "task end", taskEnded).Task
	if end.Status != "stopped" {
		t.Fatalf("task end = %+v", end)
	}
	if st := s.State(); st != agent.StateIdle {
		t.Fatalf("state after Stop = %s", st)
	}
	if _, err := os.Stat(filepath.Join(work, "sub.txt")); err == nil {
		t.Fatal("the command finished")
	}
	t.Logf("Stop returned in %v", took.Round(time.Millisecond))
}

// TestHost_StopTask stops one sub-agent; the session goes on.
func TestHost_StopTask(t *testing.T) {
	h, s, work := subHost(t, "sleep 30 && echo done > sub.txt", host.Config{})
	got := collect(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := h.Send(ctx, s.ID(), "start a background task"); err != nil {
		t.Fatal(err)
	}
	call := got.wait(t, "the sub-agent's command", subTool)
	if err := h.StopTask(ctx, s.ID(), call.Agent.ID); err != nil {
		t.Fatal(err)
	}
	end := got.wait(t, "task end", taskEnded).Task
	if end.ID != call.Agent.ID || end.Status != "stopped" {
		t.Fatalf("task end = %+v", end)
	}
	waitLive(t, s)
	if len(s.Tasks()) != 0 {
		t.Fatalf("tasks after StopTask: %+v", s.Tasks())
	}
	if text, _ := answer(t, h, s.ID(), "hello"); text != "OK" {
		t.Fatalf("after StopTask the agent said %q", text)
	}
	if _, err := os.Stat(filepath.Join(work, "sub.txt")); err == nil {
		t.Fatal("the stopped sub-agent's command finished")
	}
	if err := h.StopTask(ctx, "no-such-session", "x"); err == nil {
		t.Fatal("StopTask on an unknown session")
	}
}

func waitLive(t *testing.T, s agent.Session) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for s.State() != agent.StateLive {
		if time.Now().After(deadline) {
			t.Fatalf("state = %s", s.State())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func subToolID(c *collector) string {
	if e := c.find(subTool); e != nil {
		return e.Tool.ID
	}
	return ""
}
