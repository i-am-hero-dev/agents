package hosttest

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// PNG is a 1x1 image for tests.
var PNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

// Run checks that a agent.Session behaves as the interface says, the same way
// for every provider. open returns a fresh, idle session whose agent answers
// a plain message with text, and answers "tool Bash ..." by asking to run
// Bash (the in-memory fake does; a real agent is given a model script that
// does). Run closes the session at the end.
func Run(t *testing.T, open func(t *testing.T) agent.Session) {
	t.Run("send and follow", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		if st := s.State(); st != agent.StateIdle {
			t.Fatalf("state before Send = %s", st)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		evs := until(t, ch, agent.EventTurnEnd)
		wantInOrder(t, evs, agent.EventStarted, agent.EventSent, agent.EventAccepted, agent.EventText, agent.EventTurnEnd)
		checkSeqs(t, evs)
		waitState(t, s, agent.StateLive)

		// Capabilities are stable, and what is not claimed says ErrUnsupported.
		c := s.Capabilities()
		if c != s.Capabilities() {
			t.Fatal("Capabilities changed between two calls")
		}
		if c.Release && !c.Resume {
			t.Fatal("Release claimed without Resume: a reacquired session would lose its conversation")
		}
		unsupported := func(name string, err error) {
			if !errors.Is(err, agent.ErrUnsupported) {
				t.Errorf("%s not claimed, error = %v, want ErrUnsupported", name, err)
			}
		}
		if !c.SetModel {
			unsupported("SetModel", s.SetModel(ctx, "x"))
		}
		if !c.SetPermissionMode {
			unsupported("SetPermissionMode", s.SetPermissionMode(ctx, "default"))
		}
		if !c.Compact {
			unsupported("Compact", s.Compact(ctx))
		}
		if !c.Release {
			unsupported("Release", s.Release(ctx))
		}
		if g, ok := s.(agent.Goals); !c.GoalAtLaunch && !c.GoalLive && ok {
			unsupported("SetGoal", g.SetGoal(ctx, agent.Goal{Version: 1, Text: "x"}))
		}

		// A UI that reconnects from the middle gets the rest, in order.
		mid := evs[len(evs)/2].Seq
		ch2, err := s.Events(ctx, mid)
		if err != nil {
			t.Fatal(err)
		}
		if e := next(t, ch2); e.Seq != mid+1 {
			t.Fatalf("reconnect from %d got %d", mid, e.Seq)
		}
	})

	t.Run("approval allow and deny", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		if !s.Capabilities().Approvals {
			t.Skip("session does not advertise the required capabilities")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Approve(ctx, "no-such-id", agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
			t.Fatalf("Approve(unknown) = %v", err)
		}
		for _, allow := range []bool{true, false} {
			if err := s.Send(ctx, "tool Bash echo hi"); err != nil {
				t.Fatal(err)
			}
			evs := until(t, ch, agent.EventApproval)
			a := evs[len(evs)-1].Approval
			if a == nil || a.ID == "" || a.Tool != "Bash" {
				t.Fatalf("approval = %+v", a)
			}
			if p := s.Pending(); len(p) != 1 || p[0].ID != a.ID {
				t.Fatalf("pending = %+v", p)
			}
			if st := s.State(); st != agent.StateBusy {
				t.Errorf("state while waiting = %s", st)
			}
			if err := s.Approve(ctx, a.ID, agent.Decision{Allow: allow, Message: "not now"}); err != nil {
				t.Fatal(err)
			}
			if err := s.Approve(ctx, a.ID, agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
				t.Fatalf("second Approve = %v", err)
			}
			evs = until(t, ch, agent.EventTurnEnd)
			var done *agent.Approval
			ran := false
			for _, e := range evs {
				if e.Kind == agent.EventApprovalDone {
					done = e.Approval
				}
				if e.Kind == agent.EventToolResult && !e.Tool.IsError {
					ran = true // a denied call may still get an error result
				}
			}
			want := map[bool]string{true: "allow", false: "deny"}[allow]
			if done == nil || done.ID != a.ID || done.Outcome != want {
				t.Fatalf("approval done = %+v, want %s", done, want)
			}
			if ran != allow {
				t.Fatalf("allow=%v but tool ran=%v", allow, ran)
			}
			if len(s.Pending()) != 0 {
				t.Fatal("still pending")
			}
			waitState(t, s, agent.StateLive)
		}
	})

	t.Run("rich input", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// Refusing a malformed message needs no capability.
		err := s.SendParts(ctx, []agent.Part{{Text: "a", File: "b"}})
		var ie *agent.InputError
		if !errors.Is(err, agent.ErrInvalidInput) || !errors.As(err, &ie) || ie.Part != 0 {
			t.Fatalf("a part with two fields: %v", err)
		}
		if err := s.SendParts(ctx, nil); !errors.Is(err, agent.ErrInvalidInput) {
			t.Fatalf("no parts: %v", err)
		}
		if s.Log().Last() != 0 {
			t.Fatal("a refused message left events")
		}
		if !s.Capabilities().Images {
			t.Skip("session does not take images")
		}
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SendParts(ctx, []agent.Part{{Text: "what is this"}, {Image: &agent.Image{MediaType: "image/png", Data: PNG}}}); err != nil {
			t.Fatal(err)
		}
		until(t, ch, agent.EventTurnEnd)
	})

	t.Run("model, mode, compact", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		if !s.Capabilities().SetModel || !s.Capabilities().SetPermissionMode || !s.Capabilities().Compact {
			t.Skip("session does not advertise the required capabilities")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		until(t, ch, agent.EventTurnEnd)
		if err := s.SetModel(ctx, "sonnet"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPermissionMode(ctx, "acceptEdits"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPermissionMode(ctx, "no-such-mode"); err == nil {
			t.Fatal("an unknown permission mode was accepted")
		}
		if err := s.Send(ctx, "after the change"); err != nil {
			t.Fatal(err)
		}
		evs := until(t, ch, agent.EventTurnEnd)
		if m := evs[len(evs)-1].Turn.Model; !strings.Contains(m, "sonnet") {
			t.Fatalf("turn model after SetModel(sonnet) = %q", m)
		}
		if err := s.Compact(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "after compact"); err != nil {
			t.Fatal(err)
		}
		until(t, ch, agent.EventTurnEnd)
	})

	t.Run("goal", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		c := s.Capabilities()
		if !c.GoalAtLaunch && !c.GoalLive {
			t.Skip("session does not advertise the required capabilities")
		}
		g, ok := s.(agent.Goals)
		if !ok {
			t.Fatal("a goal capability claimed, but the session does not implement agent.Goals")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		// quiet sets goals and checks that the session did nothing.
		quiet := func(state agent.State, vs ...int64) {
			t.Helper()
			last, applied := s.Log().Last(), g.Goal().Applied
			for _, v := range vs {
				if err := g.SetGoal(ctx, agent.Goal{Version: v, Text: "stay on the task"}); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(200 * time.Millisecond)
			st := g.Goal()
			if s.State() != state || s.Log().Last() != last || st.Applied != applied || !st.Pending() || st.Desired.Version != vs[len(vs)-1] {
				t.Fatalf("after SetGoal: state %s, %d new events, goal %+v", s.State(), s.Log().Last()-last, st)
			}
		}
		// turn runs one and checks what its agent was given.
		turn := func(want agent.GoalApplied) {
			t.Helper()
			if err := s.Send(ctx, "hello"); err != nil {
				t.Fatal(err)
			}
			var got []agent.GoalApplied
			for _, e := range until(t, ch, agent.EventTurnEnd) {
				if e.Kind == agent.EventGoal {
					got = append(got, *e.Goal)
				}
			}
			if len(got) != 1 || got[0] != want || g.Goal().Applied != want {
				t.Fatalf("goal events %+v, state %+v, want one %+v", got, g.Goal(), want)
			}
			waitState(t, s, agent.StateLive)
		}
		if c.GoalAtLaunch {
			quiet(agent.StateIdle, 1)
			turn(agent.GoalApplied{Version: 1, Method: agent.GoalBySystemPrompt})
		}
		if c.GoalLive {
			if !c.GoalAtLaunch {
				quiet(agent.StateIdle, 2, 3)
			} else {
				quiet(agent.StateLive, 2, 3) // only the newest is applied
			}
			turn(agent.GoalApplied{Version: 3, Method: agent.GoalByGuidance})
		}
		if c.GoalAtLaunch {
			quiet(agent.StateLive, 4)
			if err := s.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			until(t, ch, agent.EventExited)
			turn(agent.GoalApplied{Version: 4, Method: agent.GoalBySystemPrompt})
		}
		if err := g.SetGoal(ctx, agent.Goal{Version: 2, Text: "old"}); !errors.Is(err, agent.ErrStaleGoal) {
			t.Fatalf("an older version: %v", err)
		}
	})

	t.Run("stop keeps the session", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		if !s.Capabilities().Resume {
			t.Skip("session does not advertise the required capabilities")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		until(t, ch, agent.EventTurnEnd)
		if err := s.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		evs := until(t, ch, agent.EventExited)
		wantInOrder(t, evs, agent.EventStopped, agent.EventExited)
		waitState(t, s, agent.StateIdle)
		if err := s.Send(ctx, "again"); err != nil {
			t.Fatal(err)
		}
		evs = until(t, ch, agent.EventTurnEnd)
		wantInOrder(t, evs, agent.EventStarted, agent.EventSent, agent.EventText, agent.EventTurnEnd)
	})

	t.Run("background task", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		if !s.Capabilities().Tasks {
			t.Skip("session does not advertise the required capabilities")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.StopTask(ctx, "no-such-task"); err != nil {
			t.Fatalf("StopTask before start = %v", err)
		}
		// The agent starts a task that runs until it is stopped; the turn
		// ends while it runs, and the session stays busy.
		if err := s.Send(ctx, "start a background task"); err != nil {
			t.Fatal(err)
		}
		var started *agent.Task
		evs := allowUntil(t, s, ch, func(e agent.Event) bool {
			if e.Kind == agent.EventTask && started == nil {
				started = e.Task
			}
			return e.Kind == agent.EventTurnEnd
		})
		if started == nil {
			evs = append(evs, allowUntil(t, s, ch, func(e agent.Event) bool { return e.Kind == agent.EventTask })...)
			started = evs[len(evs)-1].Task
		}
		if started.ID == "" || started.Status != agent.TaskRunning || !started.Background {
			t.Fatalf("started task = %+v", started)
		}
		if ts := s.Tasks(); len(ts) != 1 || ts[0].ID != started.ID {
			t.Fatalf("Tasks after the turn = %+v\n%s", ts, describeAll(evs))
		}
		if st := s.State(); st != agent.StateBusy {
			t.Fatalf("state while a task runs = %s", st)
		}

		// StopTask ends it; the agent may then take a turn of its own.
		if err := s.StopTask(ctx, started.ID); err != nil {
			t.Fatal(err)
		}
		evs = allowUntil(t, s, ch, func(e agent.Event) bool {
			return e.Kind == agent.EventTask && e.Task.ID == started.ID && e.Task.Status != agent.TaskRunning
		})
		if st := evs[len(evs)-1].Task.Status; st != "stopped" {
			t.Fatalf("stopped task status = %q", st)
		}
		waitState(t, s, agent.StateLive)
		if ts := s.Tasks(); len(ts) != 0 {
			t.Fatalf("Tasks after StopTask = %+v", ts)
		}
		// Skip the agent's own turn, if it took one.
		if ch, err = s.Events(ctx, s.Log().Last()); err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		allowUntil(t, s, ch, func(e agent.Event) bool { return e.Kind == agent.EventTurnEnd })
		waitState(t, s, agent.StateLive)

		// Stop with a task running does not wait for it.
		if err := s.Send(ctx, "start a background task"); err != nil {
			t.Fatal(err)
		}
		allowUntil(t, s, ch, func(e agent.Event) bool { return e.Kind == agent.EventTurnEnd })
		waitFor(t, "a task runs", func() bool { return len(s.Tasks()) == 1 })
		t0 := time.Now()
		if err := s.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(t0); d > 10*time.Second {
			t.Fatalf("Stop with a task running took %v", d)
		}
		waitState(t, s, agent.StateIdle)
		if ts := s.Tasks(); len(ts) != 0 {
			t.Fatalf("Tasks after Stop = %+v", ts)
		}
	})

	t.Run("release reacquire close", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		if !s.Capabilities().Release {
			t.Skip("session does not advertise the required capabilities")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		until(t, ch, agent.EventTurnEnd)
		if err := s.Release(ctx); err != nil {
			t.Fatal(err)
		}
		evs := until(t, ch, agent.EventExited)
		wantInOrder(t, evs, agent.EventStopped, agent.EventExited)
		if st := s.State(); st != agent.StateReleased {
			t.Fatalf("state after Release = %s", st)
		}
		if err := s.Reacquire(ctx); err != nil {
			t.Fatal(err)
		}
		until(t, ch, agent.EventStarted)
		if st := s.State(); st != agent.StateLive {
			t.Fatalf("state after Reacquire = %s", st)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if st := s.State(); st != agent.StateClosed {
			t.Fatalf("state after Close = %s", st)
		}
		for range ch { // the follower ends once the log is closed
		}
	})
}

func next(t *testing.T, ch <-chan agent.Event) agent.Event {
	t.Helper()
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatal("event stream ended")
		}
		return e
	case <-time.After(time.Minute):
		t.Fatal("no event within a minute")
	}
	return agent.Event{}
}

// until reads events up to and including the first of kind.
func until(t *testing.T, ch <-chan agent.Event, kind agent.EventKind) []agent.Event {
	t.Helper()
	var evs []agent.Event
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("event stream ended waiting for %s; got: %s", kind, kinds(evs))
			}
			evs = append(evs, e)
			if e.Kind == kind {
				return evs
			}
		case <-time.After(time.Minute):
			t.Fatalf("no %s within a minute; got: %s", kind, describeAll(evs))
		}
	}
}

func describeAll(evs []agent.Event) string {
	var b []string
	for _, e := range evs {
		d := string(e.Kind)
		switch {
		case e.Text != "":
			d += "(" + e.Text + ")"
		case e.Tool != nil:
			d += "(" + e.Tool.Name + e.Tool.Output + ")"
		case e.Approval != nil:
			d += "(" + e.Approval.Outcome + " " + e.Approval.Message + ")"
		}
		b = append(b, d)
	}
	return strings.Join(b, " ")
}

func kinds(evs []agent.Event) string {
	var b []string
	for _, e := range evs {
		b = append(b, string(e.Kind))
	}
	return strings.Join(b, " ")
}

func wantInOrder(t *testing.T, evs []agent.Event, want ...agent.EventKind) {
	t.Helper()
	i := 0
	for _, e := range evs {
		if i < len(want) && e.Kind == want[i] {
			i++
		}
	}
	if i < len(want) {
		t.Fatalf("want %v in order, got: %s", want, kinds(evs))
	}
}

func checkSeqs(t *testing.T, evs []agent.Event) {
	t.Helper()
	for i, e := range evs {
		if e.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d: %s", i, e.Seq, kinds(evs))
		}
	}
}

func waitState(t *testing.T, s agent.Session, want agent.State) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for s.State() != want {
		if time.Now().After(deadline) {
			t.Fatalf("state = %s, want %s", s.State(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// allowUntil reads events, allowing every approval on the way, until done
// says so; it returns what it read.
func allowUntil(t *testing.T, s agent.Session, ch <-chan agent.Event, done func(agent.Event) bool) []agent.Event {
	t.Helper()
	var evs []agent.Event
	for {
		e := next(t, ch)
		evs = append(evs, e)
		if e.Kind == agent.EventApproval {
			if err := s.Approve(context.Background(), e.Approval.ID, agent.Decision{Allow: true}); err != nil {
				t.Fatal(err)
			}
		}
		if done(e) {
			return evs
		}
	}
}

// waitFor waits up to a minute for cond.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
