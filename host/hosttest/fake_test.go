package hosttest

import (
	"context"
	"errors"
	"testing"

	"github.com/i-am-hero-dev/agents/agent"
)

// plain is a provider that claims nothing and says so when asked.
type plain struct{ *Session }

func (plain) Capabilities() agent.Capabilities { return agent.Capabilities{} }

func (plain) refuse(what string) error {
	return &agent.UnsupportedError{Transport: "plain", What: what}
}
func (p plain) SetModel(context.Context, string) error          { return p.refuse("set the model") }
func (p plain) SetPermissionMode(context.Context, string) error { return p.refuse("set the mode") }
func (p plain) Compact(context.Context) error                   { return p.refuse("compact") }
func (p plain) Release(context.Context) error                   { return p.refuse("release") }
func (p plain) SetGoal(context.Context, agent.Goal) error       { return p.refuse("take a goal") }

// The suite takes a provider with no optional capability: it checks that each
// one is refused with ErrUnsupported and skips the rest.
func TestPlainProviderConforms(t *testing.T) {
	Run(t, func(*testing.T) agent.Session { return plain{New("plain")} })
}

func started(t *testing.T, text string) (*Session, <-chan agent.Event) {
	t.Helper()
	s := New("fake")
	t.Cleanup(func() { _ = s.Close() })
	ch := follow(context.Background(), t, s, 0)
	must(t, s.Send(context.Background(), text))
	return s, ch
}

func TestFakeCostAndMode(t *testing.T) {
	s, ch := started(t, "hello")
	until(t, ch, agent.EventTurnEnd)
	s.SetTurnCost(0.25)
	ctx := context.Background()
	must(t, s.SetPermissionMode(ctx, "plan"))
	for range 2 {
		must(t, s.Send(ctx, "again"))
		evs := until(t, ch, agent.EventTurnEnd)
		if c := evs[len(evs)-1].Turn.CostUSD; c != 0.25 {
			t.Fatalf("turn cost %v", c)
		}
	}
	if s.ID() != "fake" || s.Mode() != "plan" || s.SpentUSD() != 0.5 {
		t.Fatalf("id %s, mode %s, spent %v", s.ID(), s.Mode(), s.SpentUSD())
	}
}

// A task that ends by itself carries its last words, and the agent takes a
// turn of its own.
func TestFakeFinishTask(t *testing.T) {
	s, ch := started(t, "start a background task")
	until(t, ch, agent.EventTurnEnd)
	s.FinishTask(s.Tasks()[0].ID, "all done")
	evs := until(t, ch, agent.EventTurnEnd)
	if e := evs[0]; e.Kind != agent.EventTask || e.Task.Status != "completed" || e.Task.Summary != "all done" {
		t.Fatalf("task end: %+v", e.Task)
	}
	waitState(t, s, agent.StateLive)
}

// Turns that make no progress end when they are interrupted.
func TestFakeInterruptStuckTurns(t *testing.T) {
	s, ch := started(t, "hang Bash sleep 100")
	evs := until(t, ch, agent.EventToolUse)
	if c := evs[len(evs)-1].Tool; c.Name != "Bash" || string(c.Input) != `{"command":"sleep 100"}` {
		t.Fatalf("tool call %+v", c)
	}
	must(t, s.Interrupt(context.Background()))
	evs = until(t, ch, agent.EventTurnEnd)
	if e := evs[0]; e.Kind != agent.EventToolResult || !e.Tool.IsError {
		t.Fatalf("hung tool: %+v", e)
	}
	must(t, s.Send(context.Background(), "quiet"))
	until(t, ch, agent.EventAccepted)
	must(t, s.Interrupt(context.Background()))
	if evs = until(t, ch, agent.EventTurnEnd); !evs[len(evs)-1].Turn.IsError {
		t.Fatal("an interrupted turn is no error")
	}
}

// A crash ends whatever ran with no turn end, and the session can go on.
func TestFakeCrash(t *testing.T) {
	for text, at := range map[string]agent.EventKind{
		"tool Bash":               agent.EventApproval,
		"hang Bash":               agent.EventToolUse,
		"quiet":                   agent.EventAccepted,
		"start a background task": agent.EventTurnEnd,
	} {
		t.Run(text, func(t *testing.T) {
			s, ch := started(t, text)
			until(t, ch, at)
			s.Crash("signal: killed")
			evs := until(t, ch, agent.EventExited)
			for _, e := range evs {
				if e.Kind == agent.EventTurnEnd {
					t.Fatalf("a crashed turn ended: %s", describeAll(evs))
				}
			}
			if e := evs[len(evs)-1]; e.Err != "signal: killed" || len(s.Tasks()) != 0 || len(s.Pending()) != 0 {
				t.Fatalf("after the crash: %+v, tasks %v", e, s.Tasks())
			}
			waitState(t, s, agent.StateIdle)
			must(t, s.Send(context.Background(), "hello"))
			until(t, ch, agent.EventTurnEnd)
		})
	}
}

func TestFakeRefusesBadInput(t *testing.T) {
	s := New("fake")
	defer s.Close()
	ctx := context.Background()
	for _, p := range []agent.Part{{}, {Image: &agent.Image{}}, {Image: &agent.Image{Data: make([]byte, MaxImageBytes+1)}}} {
		if err := s.SendParts(ctx, []agent.Part{p}); !errors.Is(err, agent.ErrInvalidInput) {
			t.Fatalf("a bad part: %v", err)
		}
	}
	ch := follow(ctx, t, s, 0)
	must(t, s.SendParts(ctx, []agent.Part{{Text: "see"}, {File: "a.txt"}}))
	evs := until(t, ch, agent.EventSent)
	if e := evs[len(evs)-1]; e.Text != "see @a.txt" {
		t.Fatalf("sent %q", e.Text)
	}
	s.HoldBy("terminal")
	if err := s.Compact(ctx); err != nil && !errors.Is(err, agent.ErrHeld) {
		t.Fatal(err)
	}
}

func TestDescribeAll(t *testing.T) {
	evs := []agent.Event{
		{Kind: agent.EventStarted},
		{Kind: agent.EventText, Text: "hi"},
		{Kind: agent.EventToolUse, Tool: &agent.ToolCall{Name: "Bash"}},
		{Kind: agent.EventApprovalDone, Approval: &agent.Approval{Outcome: "deny", Message: "no"}},
	}
	if got := kinds(evs); got != "started text tool_use approval_done" {
		t.Fatalf("kinds %q", got)
	}
	got := describeAll(evs)
	if want := "started text(hi) tool_use(Bash) approval_done(deny no)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
