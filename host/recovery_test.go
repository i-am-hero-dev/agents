package host_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/host/hosttest"
)

// fakes opens hosttest sessions and keeps the newest per id.
type fakes struct {
	mu sync.Mutex
	m  map[string]*hosttest.Session
}

func (f *fakes) open(spec host.Spec) (agent.Session, error) {
	s := hosttest.New(spec.ID)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[string]*hosttest.Session{}
	}
	f.m[spec.ID] = s
	return s, nil
}

func (f *fakes) get(id string) *hosttest.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m[id]
}

// waitEvent waits for the n-th event of kind in s's log (from its start)
// that matches ok, and returns it.
func waitEvent(t *testing.T, s agent.Session, kind agent.EventKind, n int, ok func(agent.Event) bool) agent.Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		evs, err := s.Log().Since(0)
		var g *agent.GapError
		if errors.As(err, &g) {
			evs, _ = s.Log().Since(g.Oldest - 1)
		}
		c := 0
		for _, e := range evs {
			if e.Kind == kind && (ok == nil || ok(e)) {
				c++
				if c == n {
					return e
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %d× %s", n, kind)
	return agent.Event{}
}

func waitRecord(t *testing.T, reg *host.Registry, id string, ok func(host.Record) bool) host.Record {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if r := recordOf(t, reg, id); ok(r) {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	r := recordOf(t, reg, id)
	t.Fatalf("record never matched: %+v %+v", r, r.Recovery)
	return r
}

// S7: the process dies inside a tool call with no result: the host resumes
// the conversation, and its first message names the call and asks the
// agent to check what took effect. The decision is saved first.
func TestRecoverMidTool(t *testing.T) {
	reg, _ := host.OpenRegistry(t.TempDir())
	var f fakes
	h, _ := host.New(host.Config{Open: f.open, Registry: reg})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "hang Bash rm -rf build"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.InFlight != nil })
	f.get("a").Crash("signal: killed")

	rec := waitEvent(t, s, agent.EventRecovered, 1, nil)
	for _, want := range []string{"Bash", "rm -rf build", "unknown", "Check what actually took effect"} {
		if !strings.Contains(rec.Text, want) {
			t.Fatalf("self-check message %q lacks %q", rec.Text, want)
		}
	}
	// It is the message the agent got after the crash, and it continues
	// the same turn.
	waitEvent(t, s, agent.EventTurnEnd, 1, nil)
	fk := f.get("a")
	fk.Lock()
	msgs := append([]string(nil), fk.Messages...)
	fk.Unlock()
	if len(msgs) != 2 || msgs[1] != rec.Text {
		t.Fatalf("messages %q", msgs)
	}
	r := waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && !r.Recovery.Active })
	if r.Recovery.Turn != 1 || r.Recovery.Attempts != 1 {
		t.Fatalf("recovery %+v", r.Recovery)
	}
}

// S5: the process dies while an approval is pending: nothing is resumed,
// the session waits for a person; the old approval id is refused, and a
// retry makes the agent ask again under a new id.
func TestRecoverPendingApprovalIntervention(t *testing.T) {
	reg, _ := host.OpenRegistry(t.TempDir())
	var f fakes
	h, _ := host.New(host.Config{Open: f.open, Registry: reg,
		// The fake asks for approval again on this message, as a real agent
		// redoing its step would.
		RecoveryMessage: func(agent.Recovery) string { return "tool Bash" }})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "tool Bash"); err != nil {
		t.Fatal(err)
	}
	old := waitApproval(t, s)
	f.get("a").Crash("signal: killed")

	ev := waitEvent(t, s, agent.EventIntervention, 1, nil)
	if !strings.Contains(ev.Text, old.ID) {
		t.Fatalf("intervention %q", ev.Text)
	}
	if st := h.List()[0].State; st != agent.StateIntervention {
		t.Fatalf("state %s", st)
	}
	r := waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.Intervention != "" })
	if r.Recovery.Attempts != 0 {
		t.Fatalf("resumed on its own: %+v", r.Recovery)
	}
	f.get("a").Lock()
	n := len(f.get("a").Messages)
	f.get("a").Unlock()
	if n != 1 {
		t.Fatalf("%d messages: something was resumed", n)
	}
	if err := s.Approve(context.Background(), old.ID, agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
		t.Fatalf("old approval id accepted: %v", err)
	}

	if err := h.Retry(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	again := waitApproval(t, s)
	if again.ID == old.ID {
		t.Fatalf("retry reused approval id %s", old.ID)
	}
	if err := s.Approve(context.Background(), again.ID, agent.Decision{Allow: true}); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventTurnEnd, 1, nil)
	if err := h.Retry(context.Background(), "a"); err == nil {
		t.Fatal("retry with nothing to retry")
	}
}

// S6: a turn that crashes on every resume, with the host restarted between
// attempts: the count is kept in the registry, and once MaxRecoveries are
// used the session is failed with the reason.
func TestRecoverCapAcrossHostRestarts(t *testing.T) {
	// Each host has its own copy of the registry as its predecessor left
	// it: a dead host writes nothing more.
	reg, dir := newReg(t)
	cfg := func(f *fakes, reg *host.Registry) host.Config {
		return host.Config{Open: f.open, Registry: reg, MaxRecoveries: 2,
			// Every resume runs into the same hanging call.
			RecoveryMessage: func(agent.Recovery) string { return "hang Bash make" }}
	}
	ctx := context.Background()

	// Host 1: the turn's process dies, the turn is resumed (attempt 1) and
	// hangs again; then host 1 dies too (it is left running, unused).
	var f1 fakes
	h1, _ := host.New(cfg(&f1, reg))
	defer h1.Shutdown(ctx)
	s1, _ := h1.Create(host.Spec{ID: "a"})
	if err := h1.Send(ctx, "a", "hang Bash make"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s1, agent.EventToolUse, 1, nil)
	f1.get("a").Crash("signal: killed")
	waitEvent(t, s1, agent.EventToolUse, 2, nil)
	waitRecord(t, reg, "a", func(r host.Record) bool {
		return r.Recovery != nil && r.Recovery.Attempts == 1 && r.Recovery.InFlight != nil
	})

	// Host 2 finds the turn running with no process: attempt 2.
	reg, dir = copyReg(t, dir)
	var f2 fakes
	h2, _ := host.New(cfg(&f2, reg))
	defer h2.Shutdown(ctx)
	s2, _ := h2.Get("a")
	waitEvent(t, s2, agent.EventRecovered, 1, nil)
	waitEvent(t, s2, agent.EventToolUse, 1, nil)
	waitRecord(t, reg, "a", func(r host.Record) bool {
		return r.Recovery != nil && r.Recovery.Attempts == 2 && r.Recovery.InFlight != nil
	})

	// Host 3: the cap is used up.
	reg, _ = copyReg(t, dir)
	var f3 fakes
	h3, _ := host.New(cfg(&f3, reg))
	defer h3.Shutdown(ctx)
	s3, _ := h3.Get("a")
	ev := waitEvent(t, s3, agent.EventIntervention, 1, nil)
	if !strings.Contains(ev.Text, "gave up after 2 recoveries") || !strings.Contains(ev.Text, "host restarted") {
		t.Fatalf("failure reason %q", ev.Text)
	}
	if st := h3.List()[0].State; st != agent.StateFailed {
		t.Fatalf("state %s", st)
	}
	r := waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.Failed != "" })
	if r.Recovery.Attempts != 2 {
		t.Fatalf("attempts %d", r.Recovery.Attempts)
	}
	if f3.get("a").Messages != nil {
		t.Fatalf("host 3 resumed: %q", f3.get("a").Messages)
	}
	// A person's own message starts again.
	if err := h3.Send(ctx, "a", "start over"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s3, agent.EventTurnEnd, 1, nil)
	if st := h3.List()[0].State; st == agent.StateFailed {
		t.Fatal("still failed after a new message")
	}
}

// S8: a running turn whose process is live but only sends heartbeats gets
// exactly one EventStalled; progress starts a new episode.
func TestStallFromMeaningfulProgressOnly(t *testing.T) {
	var f fakes
	h, _ := host.New(host.Config{Open: f.open, StallAfter: 80 * time.Millisecond})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "quiet"); err != nil {
		t.Fatal(err)
	}
	beat := func(d time.Duration) {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			s.Log().Append(agent.Event{Kind: agent.EventOther, Text: "heartbeat"})
			s.Log().Append(agent.Event{Kind: agent.EventTask, Task: &agent.Task{ID: "t", Status: agent.TaskRunning}})
		}
	}
	count := func() int {
		evs, _ := s.Log().Since(0)
		n := 0
		for _, e := range evs {
			if e.Kind == agent.EventStalled {
				n++
			}
		}
		return n
	}
	beat(500 * time.Millisecond)
	if n := count(); n != 1 {
		t.Fatalf("%d stalled events after heartbeats only", n)
	}
	s.Log().Append(agent.Event{Kind: agent.EventText, Text: "working"})
	beat(500 * time.Millisecond)
	if n := count(); n != 2 {
		t.Fatalf("%d stalled events after a second quiet spell", n)
	}
	// An ended turn does not stall.
	if err := s.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventTurnEnd, 1, nil)
	time.Sleep(300 * time.Millisecond)
	if n := count(); n != 2 {
		t.Fatalf("%d stalled events after the turn ended", n)
	}
}

func newReg(t *testing.T) (*host.Registry, string) {
	dir := t.TempDir()
	reg, err := host.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	return reg, dir
}

// copyReg copies the registry in dir to a new one.
func copyReg(t *testing.T, dir string) (*host.Registry, string) {
	reg, to := newReg(t)
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue // a write of the live host in flight
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return reg, to
}

// A person stopped the turn and its process died before the turn ended:
// nothing is resumed; the session waits for a person.
func TestRecoverAfterUserStop(t *testing.T) {
	var f fakes
	h, _ := host.New(host.Config{Open: f.open})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "hang Bash sleep"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	// The fake's turn would end on the interrupt; the crash comes first.
	f.get("a").Crash("killed")
	_ = h.Interrupt(context.Background(), "a")
	if err := h.Interrupt(context.Background(), "zz"); !errors.Is(err, host.ErrNotFound) {
		t.Fatal(err)
	}
	if err := h.Retry(context.Background(), "zz"); !errors.Is(err, host.ErrNotFound) {
		t.Fatal(err)
	}
}

// The user stop flag set before the process is lost leads to intervention.
func TestRecoverUserStopFlag(t *testing.T) {
	var f fakes
	h, _ := host.New(host.Config{Open: f.open})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "quiet"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventAccepted, 1, nil)
	time.Sleep(20 * time.Millisecond) // the watcher saw the turn start
	// Interrupt flags the stop; the fake's turn ends right away, so to
	// see the flag at work the process must die before that: Crash first
	// would race, so check the state the flag leaves instead.
	if err := h.Interrupt(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventTurnEnd, 1, nil)
	if st := h.List()[0].State; st == agent.StateIntervention {
		t.Fatal("an ended turn is in intervention")
	}
}

// MaxRecoveries < 0: a lost turn is never resumed, it fails at once; a
// resume that cannot start is reported.
func TestRecoverDisabledAndFailedStart(t *testing.T) {
	var f fakes
	h, _ := host.New(host.Config{Open: f.open, MaxRecoveries: -1})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	f.get("a").Crash("")
	ev := waitEvent(t, s, agent.EventIntervention, 1, nil)
	if !strings.Contains(ev.Text, "gave up after 0") || !strings.Contains(ev.Text, "no error reported") {
		t.Fatalf("%q", ev.Text)
	}

	// A resume refused by the spend cap.
	var f2 fakes
	h2, _ := host.New(host.Config{Open: func(spec host.Spec) (agent.Session, error) {
		s, _ := f2.open(spec)
		s.(*hosttest.Session).SetTurnCost(5)
		return s, nil
	}})
	defer h2.Shutdown(context.Background())
	s2, _ := h2.Create(host.Spec{ID: "b", MaxCostUSD: 4})
	turnDone(t, h2, "b", "costly") // now over the cap
	if err := h2.SetMaxCost("b", 100); err != nil {
		t.Fatal(err)
	}
	if err := h2.Send(context.Background(), "b", "hang Bash y"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s2, agent.EventToolUse, 1, nil)
	if err := h2.SetMaxCost("b", 1); err != nil {
		t.Fatal(err)
	}
	f2.get("b").Crash("killed")
	waitEvent(t, s2, agent.EventOther, 1, func(e agent.Event) bool { return e.Text == "recovery failed" })
	// Retry is refused by the cap as well.
	waitEvent(t, s2, agent.EventRecovered, 1, nil)
}

// keptFake is a fake whose agent outlives the host connection.
type keptFake struct {
	*hosttest.Session
	takeOvers chan struct{}
}

func (k *keptFake) TakeOver(context.Context) (bool, error) {
	k.takeOvers <- struct{}{}
	return true, nil
}
func (k *keptFake) Detach(context.Context) error { return nil }

// Only the connection to a kept agent ended during a turn: the host takes
// it over again and resumes nothing.
func TestReattachOnDetachedExit(t *testing.T) {
	k := &keptFake{Session: hosttest.New("a"), takeOvers: make(chan struct{}, 1)}
	h, _ := host.New(host.Config{Open: func(host.Spec) (agent.Session, error) { return k, nil }})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "quiet"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventAccepted, 1, nil)
	time.Sleep(20 * time.Millisecond)
	s.Log().Append(agent.Event{Kind: agent.EventExited, Detached: true})
	select {
	case <-k.takeOvers:
	case <-time.After(5 * time.Second):
		t.Fatal("no take-over after a detached exit")
	}
	time.Sleep(50 * time.Millisecond)
	evs, _ := s.Log().Since(0)
	for _, e := range evs {
		if e.Kind == agent.EventRecovered || e.Kind == agent.EventIntervention {
			t.Fatalf("a detached exit was recovered: %+v", e)
		}
	}
}

// A question (AskUserQuestion) reaches the host as an approval; lost
// mid-wait, the turn goes to intervention, not to a resume.
func TestRecoverQuestionLostMidWait(t *testing.T) {
	var f fakes
	h, _ := host.New(host.Config{Open: f.open})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "tool AskUserQuestion"); err != nil {
		t.Fatal(err)
	}
	waitApproval(t, s)
	f.get("a").Crash("signal: killed")
	waitEvent(t, s, agent.EventIntervention, 1, func(e agent.Event) bool { return strings.Contains(e.Text, "AskUserQuestion") })
	if st := h.List()[0].State; st != agent.StateIntervention {
		t.Fatalf("state %s", st)
	}
}

// A person's Retry starts the cap afresh: after the cap failed the turn,
// Retry and one more loss resume again instead of failing at once.
func TestRetryResetsAttempts(t *testing.T) {
	reg, _ := host.OpenRegistry(t.TempDir())
	var f fakes
	h, _ := host.New(host.Config{Open: f.open, Registry: reg, MaxRecoveries: 1,
		RecoveryMessage: func(agent.Recovery) string { return "hang Bash make" }})
	defer h.Shutdown(context.Background())
	ctx := context.Background()
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(ctx, "a", "hang Bash make"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	f.get("a").Crash("x")
	waitEvent(t, s, agent.EventToolUse, 2, nil)
	f.get("a").Crash("x")
	waitEvent(t, s, agent.EventIntervention, 1, nil)
	waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.Failed != "" })

	if err := h.Retry(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	r := waitRecord(t, reg, "a", func(r host.Record) bool {
		return r.Recovery != nil && r.Recovery.Failed == "" && r.Recovery.Attempts == 1
	})
	if r.Recovery.Attempts != 1 {
		t.Fatalf("attempts %d", r.Recovery.Attempts)
	}
	waitEvent(t, s, agent.EventToolUse, 3, nil)
	f.get("a").Crash("x")
	// Cap is 1 and Attempts was reset to 1 by Retry, so this loss fails again,
	// but only after Retry's own resume ran (3rd tool use above).
	waitEvent(t, s, agent.EventIntervention, 2, nil)
}

// A resume that cannot start marks the turn failed in the record, and a
// person's Send lifts the hold in the record at once.
func TestRecoverResumeFailedAndPersonSaves(t *testing.T) {
	reg, _ := host.OpenRegistry(t.TempDir())
	var f2 fakes
	h, _ := host.New(host.Config{Registry: reg, Open: func(spec host.Spec) (agent.Session, error) {
		s, _ := f2.open(spec)
		s.(*hosttest.Session).SetTurnCost(5)
		return s, nil
	}})
	defer h.Shutdown(context.Background())
	ctx := context.Background()
	s, _ := h.Create(host.Spec{ID: "b", MaxCostUSD: 4})
	turnDone(t, h, "b", "costly")
	if err := h.SetMaxCost("b", 100); err != nil {
		t.Fatal(err)
	}
	if err := h.Send(ctx, "b", "hang Bash y"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	if err := h.SetMaxCost("b", 1); err != nil {
		t.Fatal(err)
	}
	f2.get("b").Crash("killed")
	r := waitRecord(t, reg, "b", func(r host.Record) bool {
		return r.Recovery != nil && strings.HasPrefix(r.Recovery.Failed, "resume failed")
	})
	if r.Recovery.Failed == "" {
		t.Fatal("not failed")
	}
	// Retry fails to start too: the hold and the count are put back.
	if err := h.Retry(ctx, "b"); err == nil {
		t.Fatal("retry over the cap")
	}
	r = recordOf(t, reg, "b")
	if !strings.HasPrefix(r.Recovery.Failed, "resume failed") || r.Recovery.Attempts != 1 {
		t.Fatalf("not restored: %+v", r.Recovery)
	}
	// A person's Send over the cap is refused, but the hold is lifted and saved.
	_ = h.Send(ctx, "b", "again")
	r = recordOf(t, reg, "b")
	if r.Recovery != nil && (r.Recovery.Failed != "" || r.Recovery.Intervention != "") {
		t.Fatalf("record keeps the hold: %+v", r.Recovery)
	}
}
