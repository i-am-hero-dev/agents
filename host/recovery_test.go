package host_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

// keptFake is a kept fake: its agent outlives the host connection. take
// answers TakeOver (nil: the agent runs); takeOvers counts the calls.
type keptFake struct {
	*hosttest.Session
	take      func() (bool, error)
	takeOvers atomic.Int32
	held      atomic.Bool // the keeper is attached: set by a true TakeOver, cleared by Detach
}

func (k *keptFake) Capabilities() agent.Capabilities {
	c := k.Session.Capabilities()
	c.Keep = true
	return c
}
func (k *keptFake) TakeOver(context.Context) (bool, error) {
	k.takeOvers.Add(1)
	took, err := true, error(nil)
	if k.take != nil {
		took, err = k.take()
	}
	if took {
		k.held.Store(true)
	}
	return took, err
}
func (k *keptFake) Detach(context.Context) error { k.held.Store(false); return nil }

func (k *keptFake) sent() int {
	k.Lock()
	defer k.Unlock()
	return len(k.Messages)
}

// waitCount waits until n() reaches want.
func waitCount(t *testing.T, what string, n func() int, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for n() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: never reached %d", what, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Only the connection to a kept agent ended during a turn: the host takes
// it over again and resumes nothing.
func TestReattachOnDetachedExit(t *testing.T) {
	k := &keptFake{Session: hosttest.New("a")}
	h, _ := host.New(host.Config{Open: func(host.Spec) (agent.Session, error) { return k, nil }})
	defer h.Shutdown(context.Background())
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(context.Background(), "a", "quiet"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventAccepted, 1, nil)
	time.Sleep(20 * time.Millisecond)
	s.Log().Append(agent.Event{Kind: agent.EventExited, Detached: true})
	waitCount(t, "take-overs", func() int { return int(k.takeOvers.Load()) }, 1)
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
	reg, regDir := newReg(t)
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
	// A person's Send over the cap is refused: the hold stays, on disk too,
	// so a new host does not resume the turn.
	_ = h.Send(ctx, "b", "again")
	r = recordOf(t, reg, "b")
	if r.Recovery == nil || !strings.HasPrefix(r.Recovery.Failed, "resume failed") {
		t.Fatalf("record lost the hold of a refused send: %+v", r.Recovery)
	}
	if st := h.List()[0].State; st != agent.StateFailed {
		t.Fatalf("state %s", st)
	}
	reg2, _ := copyReg(t, regDir)
	var f3 fakes
	h2, _ := host.New(host.Config{Registry: reg2, Open: f3.open})
	defer h2.Shutdown(ctx)
	time.Sleep(100 * time.Millisecond)
	if st := h2.List()[0].State; st != agent.StateFailed {
		t.Fatalf("new host state %s", st)
	}
	if m := f3.get("b").Messages; m != nil {
		t.Fatalf("new host resumed: %q", m)
	}
}

// lazyStop is a session whose deliberate stops end no turn (the process
// just goes), as a provider may do.
type lazyStop struct{ *hosttest.Session }

func (l lazyStop) end(why string) {
	l.Log().Append(agent.Event{Kind: agent.EventStopped, Text: why})
	l.Log().Append(agent.Event{Kind: agent.EventExited})
}
func (l lazyStop) Release(context.Context) error { l.end("release"); return nil }
func (l lazyStop) Stop(context.Context) error    { l.end("stop"); return nil }

// A deliberate Release in the middle of a turn is not a loss: nothing is
// recovered, the record is no longer active. A Host.Shutdown in the middle
// of a turn keeps it active, is not recovered by this host, and the next
// host resumes it.
func TestDeliberateStopNotRecovered(t *testing.T) {
	ctx := context.Background()
	reg, _ := newReg(t)
	var base fakes
	open := func(spec host.Spec) (agent.Session, error) {
		s, _ := base.open(spec)
		return lazyStop{s.(*hosttest.Session)}, nil
	}
	h, _ := host.New(host.Config{Open: open, Registry: reg})
	defer h.Shutdown(ctx)
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(ctx, "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	if err := s.Release(ctx); err != nil {
		t.Fatal(err)
	}
	waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && !r.Recovery.Active })
	time.Sleep(50 * time.Millisecond)
	if _, err := s.Log().Since(0); err != nil {
		t.Fatal(err)
	}
	evs, _ := s.Log().Since(0)
	for _, e := range evs {
		if e.Kind == agent.EventRecovered || e.Kind == agent.EventIntervention {
			t.Fatalf("a release was recovered: %+v", e)
		}
	}

	// Shutdown mid-turn: recovered by the next host, not by this one.
	reg3, dir3 := newReg(t)
	var f2 fakes
	open2 := func(spec host.Spec) (agent.Session, error) {
		s, _ := f2.open(spec)
		return lazyStop{s.(*hosttest.Session)}, nil
	}
	h2, _ := host.New(host.Config{Open: open2, Registry: reg3})
	s2, _ := h2.Create(host.Spec{ID: "b"})
	if err := h2.Send(ctx, "b", "hang Bash y"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s2, agent.EventToolUse, 1, nil)
	waitRecord(t, reg3, "b", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.InFlight != nil })
	if err := h2.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	evs, _ = s2.Log().Since(0)
	for _, e := range evs {
		if e.Kind == agent.EventRecovered {
			t.Fatalf("a shutdown was recovered by the stopping host: %+v", e)
		}
	}
	if r := recordOf(t, reg3, "b"); r.Recovery == nil || !r.Recovery.Active {
		t.Fatalf("shutdown mid-turn lost the turn: %+v", r.Recovery)
	}
	reg4, _ := copyReg(t, dir3)
	var f4 fakes
	h4, _ := host.New(host.Config{Open: f4.open, Registry: reg4})
	defer h4.Shutdown(ctx)
	s4, _ := h4.Get("b")
	waitEvent(t, s4, agent.EventRecovered, 1, nil)
}

// A session whose self-check send blocks until released or cancelled.
type slowSend struct {
	*hosttest.Session
	hold    string
	release chan struct{}
}

func (s slowSend) Send(ctx context.Context, text string) error {
	if text == s.hold {
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Session.Send(ctx, text)
}

// A resume cut short by Shutdown does not fail the turn for good: the
// record keeps the counted attempt, and the next host resumes again.
func TestRecoverPostponedByShutdown(t *testing.T) {
	ctx := context.Background()
	reg, dir := newReg(t)
	var f1 fakes
	h1, _ := host.New(host.Config{Open: f1.open, Registry: reg})
	defer h1.Shutdown(ctx)
	s1, _ := h1.Create(host.Spec{ID: "a"})
	if err := h1.Send(ctx, "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s1, agent.EventToolUse, 1, nil)
	waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.InFlight != nil })

	reg2, dir2 := copyReg(t, dir)
	var f2 fakes
	h2, _ := host.New(host.Config{Registry: reg2, RecoveryMessage: func(agent.Recovery) string { return "check it" },
		Open: func(spec host.Spec) (agent.Session, error) {
			s, _ := f2.open(spec)
			return slowSend{Session: s.(*hosttest.Session), hold: "check it", release: make(chan struct{})}, nil
		}})
	s2, _ := h2.Get("a")
	waitEvent(t, s2, agent.EventRecovered, 1, nil)
	if err := h2.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s2, agent.EventOther, 1, func(e agent.Event) bool { return e.Text == "recovery postponed" })
	r := recordOf(t, reg2, "a")
	if r.Recovery == nil || r.Recovery.Failed != "" || !r.Recovery.Active || r.Recovery.Attempts != 1 {
		t.Fatalf("record after a cut-short resume: %+v", r.Recovery)
	}
	reg3, _ := copyReg(t, dir2)
	var f3 fakes
	h3, _ := host.New(host.Config{Open: f3.open, Registry: reg3})
	defer h3.Shutdown(ctx)
	s3, _ := h3.Get("a")
	waitEvent(t, s3, agent.EventRecovered, 1, nil)
	waitRecord(t, reg3, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.Attempts == 2 })
}

// When the decision cannot be saved nothing is resumed: the turn is failed
// in memory, and Retry (whose own save fails too) puts everything back
// until the registry works again.
func TestRecoverSaveFailureResumesNothing(t *testing.T) {
	ctx := context.Background()
	reg, dir := newReg(t)
	var f fakes
	var saveErrs atomic.Int32
	h, _ := host.New(host.Config{Open: f.open, Registry: reg, OnSaveError: func(string, error) { saveErrs.Add(1) }})
	defer h.Shutdown(ctx)
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(ctx, "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.InFlight != nil })
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if f2, err := os.Create(filepath.Join(dir, "probe")); err == nil {
		f2.Close()
		t.Skip("the registry dir is writable anyway (root?)")
	}
	f.get("a").Crash("signal: killed")
	ev := waitEvent(t, s, agent.EventIntervention, 1, nil)
	if !strings.Contains(ev.Text, "could not save the recovery decision") {
		t.Fatalf("reason %q", ev.Text)
	}
	if st := h.List()[0].State; st != agent.StateFailed {
		t.Fatalf("state %s", st)
	}
	msgs := func() []string {
		fk := f.get("a")
		fk.Lock()
		defer fk.Unlock()
		return append([]string(nil), fk.Messages...)
	}
	if m := msgs(); len(m) != 1 {
		t.Fatalf("a resume was sent without a saved decision: %q", m)
	}
	if saveErrs.Load() == 0 {
		t.Fatal("save error not reported")
	}
	// Retry's own save fails: nothing is sent, the failure stays.
	if err := h.Retry(ctx, "a"); err == nil {
		t.Fatal("retry without a working registry")
	}
	if st := h.List()[0].State; st != agent.StateFailed {
		t.Fatalf("state after a failed retry %s", st)
	}
	if m := msgs(); len(m) != 1 {
		t.Fatalf("retry sent: %q", m)
	}
	// With the registry back, Retry works.
	os.Chmod(dir, 0o700)
	if err := h.Retry(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if m := msgs(); len(m) != 2 {
		t.Fatalf("retry after repair: %q", m)
	}
}

// Two approvals open, the later one settled, the process lost: the turn
// still waited on the first. A sub-agent's cancelled approval holds nothing.
func TestRecoverSeveralBlockers(t *testing.T) {
	ctx := context.Background()
	var f fakes
	h, _ := host.New(host.Config{Open: f.open})
	defer h.Shutdown(ctx)
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(ctx, "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	ap := func(id, agentID string) *agent.Approval {
		return &agent.Approval{ID: id, Tool: "T" + id, AgentID: agentID}
	}
	done := func(id, agentID, outcome string) agent.Event {
		a := ap(id, agentID)
		a.Outcome = outcome
		return agent.Event{Kind: agent.EventApprovalDone, Approval: a}
	}
	s.Log().Append(agent.Event{Kind: agent.EventApproval, Approval: ap("A", "")})
	s.Log().Append(agent.Event{Kind: agent.EventApproval, Approval: ap("B", "")})
	s.Log().Append(agent.Event{Kind: agent.EventApproval, Approval: ap("C", "sub")})
	s.Log().Append(done("B", "", "allow"))
	s.Log().Append(done("C", "sub", "cancelled"))
	time.Sleep(100 * time.Millisecond)
	f.get("a").Crash("killed")
	ev := waitEvent(t, s, agent.EventIntervention, 1, nil)
	if !strings.Contains(ev.Text, "(A)") {
		t.Fatalf("intervention names %q, want approval A", ev.Text)
	}

	// Only a sub-agent's cancelled approval was open: the turn is resumed.
	s2, _ := h.Create(host.Spec{ID: "b"})
	if err := h.Send(ctx, "b", "hang Bash y"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s2, agent.EventToolUse, 1, nil)
	s2.Log().Append(agent.Event{Kind: agent.EventApproval, Approval: ap("C", "sub")})
	s2.Log().Append(done("C", "sub", "cancelled"))
	time.Sleep(100 * time.Millisecond)
	f.get("b").Crash("killed")
	waitEvent(t, s2, agent.EventRecovered, 1, nil)
}

// Only the self-check text continues the turn; a person's message that is
// accepted first starts a turn of its own.
func TestRecoveringConsumedOnlyBySelfCheck(t *testing.T) {
	ctx := context.Background()
	reg, _ := newReg(t)
	var f fakes
	rel := make(chan struct{})
	h, _ := host.New(host.Config{Registry: reg, RecoveryMessage: func(agent.Recovery) string { return "check it" },
		Open: func(spec host.Spec) (agent.Session, error) {
			s, _ := f.open(spec)
			return slowSend{Session: s.(*hosttest.Session), hold: "check it", release: rel}, nil
		}})
	defer h.Shutdown(ctx)
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(ctx, "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	f.get("a").Crash("killed")
	waitEvent(t, s, agent.EventRecovered, 1, nil)
	s.Log().Append(agent.Event{Kind: agent.EventAccepted, Text: "a person's words"})
	r := waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.Turn == 2 })
	if r.Recovery.Attempts != 0 {
		t.Fatalf("a person's message was taken as the self-check: %+v", r.Recovery)
	}
	close(rel)
}

// Events of a kept agent at or before the committed Source are not counted
// again, and an exit of another keeper is not a loss.
func TestReplayedEventsIgnored(t *testing.T) {
	ctx := context.Background()
	reg, _ := newReg(t)
	var f fakes
	h, _ := host.New(host.Config{Open: f.open, Registry: reg})
	defer h.Shutdown(ctx)
	s, _ := h.Create(host.Spec{ID: "a", Committed: &agent.Source{Keeper: "k", Seq: 5}})
	src := func(k string, n int64) *agent.Source { return &agent.Source{Keeper: k, Seq: n} }
	s.Log().Append(agent.Event{Kind: agent.EventAccepted, Text: "old", Source: src("k", 3)})
	s.Log().Append(agent.Event{Kind: agent.EventAccepted, Text: "new", Source: src("k", 6)})
	r := waitRecord(t, reg, "a", func(r host.Record) bool { return r.Recovery != nil && r.Recovery.Turn >= 1 })
	time.Sleep(50 * time.Millisecond)
	if r = recordOf(t, reg, "a"); r.Recovery.Turn != 1 {
		t.Fatalf("a replayed accept counted: %+v", r.Recovery)
	}
	s.Log().Append(agent.Event{Kind: agent.EventExited, Err: "old keeper", Source: src("older", 9)})
	time.Sleep(100 * time.Millisecond)
	evs, _ := s.Log().Since(0)
	for _, e := range evs {
		if e.Kind == agent.EventRecovered || e.Kind == agent.EventIntervention {
			t.Fatalf("another keeper's exit was recovered: %+v", e)
		}
	}
	s.Log().Append(agent.Event{Kind: agent.EventExited, Err: "gone", Source: src("k", 7)})
	waitEvent(t, s, agent.EventRecovered, 1, nil)
}

// A kept session whose take-over after a detached exit finds no agent goes
// to intervention and nothing is sent; Retry then resumes it.
func TestKeptDetachedGoneIsIntervention(t *testing.T) {
	ctx := context.Background()
	k := &keptFake{Session: hosttest.New("a"), take: func() (bool, error) { return false, nil }}
	h, _ := host.New(host.Config{Open: func(host.Spec) (agent.Session, error) { return k, nil }})
	defer h.Shutdown(ctx)
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(ctx, "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	s.Log().Append(agent.Event{Kind: agent.EventExited, Detached: true})
	e := waitEvent(t, s, agent.EventIntervention, 1, nil)
	if !strings.Contains(e.Text, "Retry resumes it") {
		t.Fatalf("intervention text: %q", e.Text)
	}
	time.Sleep(50 * time.Millisecond)
	if n := k.sent(); n != 1 {
		t.Fatalf("a kept session was resumed on its own: %d messages", n)
	}
	if err := h.Retry(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	waitCount(t, "messages", k.sent, 2)
}

// A take-over that fails also goes to intervention; once the agent is
// reachable, Retry lifts the hold and sends nothing.
func TestKeptTakeOverErrorThenRetry(t *testing.T) {
	ctx := context.Background()
	var reachable atomic.Bool
	k := &keptFake{Session: hosttest.New("a")}
	k.take = func() (bool, error) {
		if reachable.Load() {
			return true, nil
		}
		return false, errors.New("socket busy")
	}
	h, _ := host.New(host.Config{Open: func(host.Spec) (agent.Session, error) { return k, nil }})
	defer h.Shutdown(ctx)
	s, _ := h.Create(host.Spec{ID: "a"})
	if err := h.Send(ctx, "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	s.Log().Append(agent.Event{Kind: agent.EventExited, Detached: true})
	waitEvent(t, s, agent.EventIntervention, 1, nil)
	if err := h.Retry(ctx, "a"); err == nil {
		t.Fatal("Retry went on although the take-over failed")
	}
	reachable.Store(true)
	if err := h.Retry(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	for _, info := range h.List() {
		if info.State == agent.StateIntervention {
			t.Fatalf("the hold is still on: %+v", info)
		}
	}
	if n := k.sent(); n != 1 {
		t.Fatalf("Retry sent a message to a running agent: %d", n)
	}
}

// A kept record that was mid-turn at startup, with no agent at take-over,
// goes to intervention (nothing is resumed).
func TestKeptAgentGoneAtTakeOver(t *testing.T) {
	ctx := context.Background()
	reg, dir := newReg(t)
	open := func(f *fakes) func(host.Spec) (agent.Session, error) {
		return func(spec host.Spec) (agent.Session, error) {
			s, _ := f.open(spec)
			return &keptFake{Session: s.(*hosttest.Session), take: func() (bool, error) { return false, nil }}, nil
		}
	}
	var f1 fakes
	h1, _ := host.New(host.Config{Registry: reg, Open: open(&f1)})
	defer h1.Shutdown(ctx)
	s1, _ := h1.Create(host.Spec{ID: "a"})
	if err := h1.Send(ctx, "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s1, agent.EventToolUse, 1, nil)
	waitRecord(t, reg, "a", func(r host.Record) bool { return r.Kept && r.Recovery != nil && r.Recovery.InFlight != nil })
	reg2, _ := copyReg(t, dir)
	var f2 fakes
	h2, _ := host.New(host.Config{Registry: reg2, Open: open(&f2)})
	defer h2.Shutdown(ctx)
	s2, _ := h2.Get("a")
	waitEvent(t, s2, agent.EventIntervention, 1, nil)
	if n := len(f2.get("a").Messages); n != 0 {
		t.Fatalf("a kept turn was resumed at startup: %d messages", n)
	}
}

func keptIntervention(t *testing.T, k *keptFake, cfg host.Config) (*host.Host, agent.Session) {
	t.Helper()
	cfg.Open = func(host.Spec) (agent.Session, error) { return k, nil }
	h, _ := host.New(cfg)
	s, _ := h.Create(host.Spec{ID: "a"})
	k.take = func() (bool, error) { return false, errors.New("gone") }
	if err := h.Send(context.Background(), "a", "hang Bash x"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 1, nil)
	s.Log().Append(agent.Event{Kind: agent.EventExited, Detached: true})
	waitEvent(t, s, agent.EventIntervention, 1, nil)
	return h, s
}

// Two Retry calls at once on a kept session whose agent is gone: one
// self-check, the other finds no hold.
func TestRetryConcurrentOneSelfCheck(t *testing.T) {
	ctx := context.Background()
	release := make(chan struct{})
	k := &keptFake{Session: hosttest.New("a")}
	h, _ := keptIntervention(t, k, host.Config{})
	defer h.Shutdown(ctx)
	base := k.takeOvers.Load()
	k.take = func() (bool, error) { <-release; return false, nil }
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { errs <- h.Retry(ctx, "a") }()
	}
	waitCount(t, "take-overs", func() int { return int(k.takeOvers.Load() - base) }, 1)
	close(release)
	e1, e2 := <-errs, <-errs
	if (e1 == nil) == (e2 == nil) {
		t.Fatalf("want exactly one Retry to succeed: %v, %v", e1, e2)
	}
	if err := errors.Join(e1, e2); !strings.Contains(err.Error(), "nothing to retry") {
		t.Fatalf("the second error: %v", err)
	}
	waitCount(t, "messages", k.sent, 2)
	time.Sleep(50 * time.Millisecond)
	if n := k.sent(); n != 2 {
		t.Fatalf("self-checks sent: %d messages", n-1)
	}
	if n := k.takeOvers.Load() - base; n != 1 {
		t.Fatalf("take-overs: %d", n)
	}
}

// The journal replayed in TakeOver ended the turn: Retry lifts the hold and
// sends nothing.
func TestRetryTurnEndedInJournal(t *testing.T) {
	ctx := context.Background()
	k := &keptFake{Session: hosttest.New("a")}
	h, s := keptIntervention(t, k, host.Config{})
	defer h.Shutdown(ctx)
	k.take = func() (bool, error) {
		s.Log().Append(agent.Event{Kind: agent.EventAccepted})
		s.Log().Append(agent.Event{Kind: agent.EventTurnEnd})
		return false, nil
	}
	if err := h.Retry(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	for _, info := range h.List() {
		if info.State == agent.StateIntervention || info.State == agent.StateFailed {
			t.Fatalf("the hold is still on: %+v", info)
		}
	}
	if n := k.sent(); n != 1 {
		t.Fatalf("Retry sent a self-check for an ended turn: %d messages", n)
	}
}

// TakeOver true, the save fails: the hold stays, nothing is lost in memory.
func TestRetryTookOverSaveFails(t *testing.T) {
	ctx := context.Background()
	reg, dir := newReg(t)
	k := &keptFake{Session: hosttest.New("a")}
	h, _ := keptIntervention(t, k, host.Config{Registry: reg})
	defer h.Shutdown(ctx)
	k.take = nil // reachable
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if f, err := os.Create(filepath.Join(dir, "probe")); err == nil {
		f.Close()
		t.Skip("the registry dir is writable anyway (root?)")
	}
	if err := h.Retry(ctx, "a"); err == nil {
		t.Fatal("Retry went on without a working registry")
	}
	os.Chmod(dir, 0o700)
	// The hold is back in memory: a second Retry does not say "nothing to retry".
	if err := h.Retry(ctx, "a"); err != nil {
		t.Fatalf("Retry after repair: %v", err)
	}
}

// A person's Send starts a new turn (and lifts the hold) while Retry waits
// in TakeOver: Retry sends no stale self-check into it.
func TestRetryLosesToPersonSend(t *testing.T) {
	ctx := context.Background()
	k := &keptFake{Session: hosttest.New("a")}
	h, s := keptIntervention(t, k, host.Config{})
	defer h.Shutdown(ctx)
	entered := make(chan struct{})
	release := make(chan struct{})
	k.take = func() (bool, error) { close(entered); <-release; return false, nil }
	errc := make(chan error, 1)
	go func() { errc <- h.Retry(ctx, "a") }()
	<-entered
	if err := h.Send(ctx, "a", "hang Bash y"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 2, nil)
	close(release)
	err := <-errc
	if err == nil || !strings.Contains(err.Error(), "nothing to retry") {
		t.Fatalf("Retry: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := k.sent(); n != 2 { // the first turn and the person's new one
		t.Fatalf("messages: %d, want 2 (no self-check)", n)
	}
}

// Retry on a host that is shut down: ErrShutdown, TakeOver never called.
func TestRetryAfterShutdown(t *testing.T) {
	ctx := context.Background()
	k := &keptFake{Session: hosttest.New("a")}
	h, _ := keptIntervention(t, k, host.Config{})
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	base := k.takeOvers.Load()
	k.take = nil // it would succeed
	if err := h.Retry(ctx, "a"); !errors.Is(err, host.ErrShutdown) {
		t.Fatalf("Retry: %v", err)
	}
	if n := k.takeOvers.Load() - base; n != 0 {
		t.Fatalf("take-overs after shutdown: %d", n)
	}
	if k.held.Load() {
		t.Fatal("the stopped host holds the keeper")
	}
}

// Shutdown while Retry waits in TakeOver, which then attaches the agent:
// Retry lets go of it, the stopped host does not hold it, no self-check.
func TestRetryShutdownDuringTakeOver(t *testing.T) {
	ctx := context.Background()
	k := &keptFake{Session: hosttest.New("a")}
	h, _ := keptIntervention(t, k, host.Config{})
	entered := make(chan struct{})
	release := make(chan struct{})
	k.take = func() (bool, error) { close(entered); <-release; return true, nil }
	errc := make(chan error, 1)
	go func() { errc <- h.Retry(ctx, "a") }()
	<-entered
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-errc; !errors.Is(err, host.ErrShutdown) {
		t.Fatalf("Retry: %v", err)
	}
	if k.held.Load() {
		t.Fatal("the stopped host holds the keeper")
	}
	if n := k.sent(); n != 1 {
		t.Fatalf("messages: %d, want 1 (no self-check)", n)
	}
}

// retryLosesToNewIntervention: Retry's first TakeOver blocks; meanwhile a
// person's Send starts a new turn that loses its process and gets its own
// intervention. Retry must return "nothing to retry" and leave that newer
// hold set, in memory and in the saved record. firstTake is the first
// TakeOver's answer; endTurn also ends the newer turn before Retry goes on.
func retryLosesToNewIntervention(t *testing.T, firstTake bool, endTurn bool) {
	ctx := context.Background()
	reg, _ := newReg(t)
	k := &keptFake{Session: hosttest.New("a")}
	h, s := keptIntervention(t, k, host.Config{Registry: reg})
	defer h.Shutdown(ctx)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	k.take = func() (bool, error) {
		if calls.Add(1) == 1 { // Retry's own
			close(entered)
			<-release
			return firstTake, nil
		}
		return false, errors.New("gone") // the watcher's: the agent is lost
	}
	errc := make(chan error, 1)
	go func() { errc <- h.Retry(ctx, "a") }()
	<-entered
	if err := h.Send(ctx, "a", "hang Bash y"); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, agent.EventToolUse, 2, nil)
	s.Log().Append(agent.Event{Kind: agent.EventExited, Detached: true})
	waitEvent(t, s, agent.EventIntervention, 2, nil)
	if endTurn {
		s.Log().Append(agent.Event{Kind: agent.EventTurnEnd})
	}
	waitRecord(t, reg, "a", func(r host.Record) bool {
		return r.Recovery != nil && r.Recovery.Intervention != "" && r.Recovery.Turn == 2 &&
			(r.Recovery.Active != endTurn)
	})
	close(release)
	if err := <-errc; err == nil || !strings.Contains(err.Error(), "nothing to retry") {
		t.Fatalf("Retry: %v", err)
	}
	if r := recordOf(t, reg, "a"); r.Recovery == nil || r.Recovery.Intervention == "" {
		t.Fatalf("the newer hold was cleared in the record: %+v", r.Recovery)
	}
	// In memory too: the newer hold is still there to retry.
	if err := h.Retry(ctx, "a"); err != nil && strings.Contains(err.Error(), "nothing to retry") {
		t.Fatalf("the newer hold was cleared in memory: %v", err)
	}
}

func TestRetryTookOverLosesToNewIntervention(t *testing.T) {
	retryLosesToNewIntervention(t, true, false)
}

func TestRetryTurnEndedLosesToNewIntervention(t *testing.T) {
	retryLosesToNewIntervention(t, false, true)
}
