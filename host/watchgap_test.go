package host

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// A turn end that comes while the watcher recovers from a gap is still acted
// on: the cursor is taken before the snapshot, not after.
func TestWatcherSeesEventDuringGapRecovery(t *testing.T) {
	var gapOnce atomic.Bool
	var mu sync.Mutex
	var seen []Event
	testWatchGap = func() bool { return gapOnce.CompareAndSwap(false, true) }
	testAfterGapCursor = func(s Session) { // a turn ends meanwhile
		s.Log().Append(Event{Kind: EventTurnEnd, Text: "during recovery"})
	}
	testObserved = func(ev Event) {
		mu.Lock()
		seen = append(seen, ev)
		mu.Unlock()
	}
	defer func() { testWatchGap, testAfterGapCursor, testObserved = nil, nil, nil }()

	h, err := New(Config{Open: func(s Spec) (Session, error) { return newLogOnly(s.ID), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	if _, err := h.Create(Spec{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		got := false
		for _, ev := range seen {
			got = got || ev.Text == "during recovery"
		}
		mu.Unlock()
		if got {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn end during gap recovery was never observed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// logOnly is a Session with an event log and nothing else.
type logOnly struct {
	id  string
	log *EventLog
}

func newLogOnly(id string) *logOnly { return &logOnly{id: id, log: NewEventLog(0, 0)} }

func (s *logOnly) ID() string                              { return s.id }
func (s *logOnly) Capabilities() Capabilities              { return Capabilities{} }
func (s *logOnly) Send(context.Context, string) error      { return nil }
func (s *logOnly) SendParts(context.Context, []Part) error { return nil }
func (s *logOnly) Log() *EventLog                          { return s.log }
func (s *logOnly) Interrupt(context.Context) error         { return nil }
func (s *logOnly) SetModel(context.Context, string) error  { return nil }
func (s *logOnly) SetPermissionMode(context.Context, string) error {
	return nil
}
func (s *logOnly) Compact(context.Context) error                   { return nil }
func (s *logOnly) SpentUSD() float64                               { return 0 }
func (s *logOnly) Tasks() []Task                                   { return nil }
func (s *logOnly) StopTask(context.Context, string) error          { return nil }
func (s *logOnly) Approve(context.Context, string, Decision) error { return nil }
func (s *logOnly) Pending() []Approval                             { return nil }
func (s *logOnly) Stop(context.Context) error                      { return nil }
func (s *logOnly) Release(context.Context) error                   { return nil }
func (s *logOnly) Reacquire(context.Context) error                 { return nil }
func (s *logOnly) State() State                                    { return StateIdle }
func (s *logOnly) Close() error                                    { s.log.Close(); return nil }
func (s *logOnly) Events(ctx context.Context, after int64) (<-chan Event, error) {
	return s.log.Follow(ctx, after)
}

// A gap hides a TurnEnd from the watcher: the record says it is incomplete,
// a later commit does not hide that, and a crash goes to a person.
func TestGapMakesRecoveryIncomplete(t *testing.T) {
	release := make(chan struct{})
	var once atomic.Bool
	testWatchGap = func() bool {
		if once.CompareAndSwap(false, true) {
			<-release
			return true
		}
		return false
	}
	defer func() { testWatchGap = nil }()
	reg, _ := testReg(t)
	h, err := New(Config{Registry: reg, Open: func(s Spec) (Session, error) { return newLogOnly(s.ID), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	s, _ := h.Create(Spec{ID: "a"})
	e := h.sessions["a"]
	e.mu.Lock()
	e.rec.Active = true
	e.mu.Unlock()
	s.Log().Append(Event{Kind: EventToolUse, Tool: &agent.ToolCall{ID: "t1", Name: "Bash"}})
	s.Log().Append(Event{Kind: EventTurnEnd}) // hidden by the gap
	close(release)
	waitRec(t, reg, "a", func(r Record) bool { return r.Recovery != nil && r.Recovery.Incomplete })
	ev := s.Log().Append(Event{Kind: EventText, Text: "x", Source: &agent.Source{Keeper: "k", Seq: 9}})
	if err := h.Commit("a", ev.Seq); err != nil {
		t.Fatal(err)
	}
	if r := loadRec(t, reg, "a"); r.Recovery == nil || !r.Recovery.Incomplete {
		t.Fatalf("committed record is not marked incomplete: %+v", r.Recovery)
	}
	s.Log().Append(Event{Kind: EventExited, Err: "killed"})
	deadline := time.Now().Add(3 * time.Second)
	for !hasKind(s, 0, agent.EventIntervention) {
		if time.Now().After(deadline) {
			t.Fatal("no intervention")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if hasKind(s, 0, agent.EventRecovered) {
		t.Fatal("resumed on an incomplete state")
	}
	if r := e.recovery(); !strings.Contains(r.Intervention, "recovery state incomplete") {
		t.Fatalf("intervention: %q", r.Intervention)
	}
	// A new turn is observed from its start.
	s.Log().Append(Event{Kind: EventAccepted, Text: "next"})
	deadline = time.Now().Add(3 * time.Second)
	for e.recovery().Incomplete {
		if time.Now().After(deadline) {
			t.Fatal("Incomplete not cleared by a new turn")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// An incomplete lost turn goes to a person even when a self-check is
// pending.
func TestIncompleteBeatsPendingSelfCheck(t *testing.T) {
	h, err := New(Config{Open: func(s Spec) (Session, error) { return newLogOnly(s.ID), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	s, _ := h.Create(Spec{ID: "a"})
	e := h.sessions["a"]
	e.mu.Lock()
	e.rec.Active, e.rec.Incomplete, e.rec.SelfCheck = true, true, "check it"
	e.mu.Unlock()
	h.recover(e, "lost")
	r := e.recovery()
	if !strings.Contains(r.Intervention, "incomplete") || r.SelfCheck != "" {
		t.Fatalf("recovery: %+v", r)
	}
	if !hasKind(s, 0, agent.EventIntervention) || hasKind(s, 0, agent.EventRecovered) {
		t.Fatal("not an intervention")
	}
}

// A person's new turn drops what an earlier (gapped) turn left behind.
func TestNewTurnClearsStaleState(t *testing.T) {
	h, err := New(Config{Open: func(s Spec) (Session, error) { return newLogOnly(s.ID), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	s, _ := h.Create(Spec{ID: "a"})
	e := h.sessions["a"]
	e.mu.Lock()
	e.rec.Active, e.rec.Incomplete, e.rec.UserStop = true, true, true
	e.rec.Blockers = []Approval{{ID: "p1", Tool: "Bash"}}
	e.rec.InFlight = &agent.ToolCall{ID: "t1", Name: "Bash"}
	e.mu.Unlock()
	s.Log().Append(Event{Kind: EventAccepted, Text: "next"})
	deadline := time.Now().Add(3 * time.Second)
	for {
		r := e.recovery()
		if r.Turn == 1 {
			if len(r.Blockers) != 0 || r.InFlight != nil || r.Incomplete || r.UserStop {
				t.Fatalf("stale state kept: %+v", r)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("turn never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
