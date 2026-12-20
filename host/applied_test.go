package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// keeperFake is a kept session: its agent outlives the host; take runs at
// TakeOver (it may append the journal tail to the log).
type keeperFake struct {
	*logOnly
	take func(*logOnly) (bool, error)
}

func (k *keeperFake) Capabilities() Capabilities { return Capabilities{Keep: true} }
func (k *keeperFake) TakeOver(context.Context) (bool, error) {
	if k.take == nil {
		return true, nil
	}
	return k.take(k.logOnly)
}
func (k *keeperFake) Detach(context.Context) error { return nil }

func testReg(t *testing.T) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	reg, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	return reg, dir
}

func copyRegistry(t *testing.T, dir string) *Registry {
	t.Helper()
	reg, to := testReg(t)
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func loadRec(t *testing.T, reg *Registry, id string) Record {
	t.Helper()
	recs, _ := reg.Load()
	for _, r := range recs {
		if r.Spec.ID == id {
			return r
		}
	}
	t.Fatalf("no record for %s", id)
	return Record{}
}

func waitRec(t *testing.T, reg *Registry, id string, ok func(Record) bool) Record {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		recs, _ := reg.Load()
		for _, r := range recs {
			if r.Spec.ID == id && ok(r) {
				return r
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("record never matched")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// hasKind: an event of kind after seq `after` is in s's log.
func hasKind(s Session, after int64, kind EventKind) bool {
	evs, _ := s.Log().Since(after)
	for _, e := range evs {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

// Commit does not save a cursor before the watcher applied its event: a
// crash then still has the in-flight call in the record.
func TestCommitWaitsForWatcher(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	testBeforeObserve = func(ev Event) {
		if ev.Kind == EventToolUse {
			entered <- struct{}{}
			<-gate
		}
	}
	defer func() { testBeforeObserve = nil }()
	reg, _ := testReg(t)
	h, err := New(Config{Registry: reg, Open: func(s Spec) (Session, error) { return newLogOnly(s.ID), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	s, _ := h.Create(Spec{ID: "a"})
	s.Log().Append(Event{Kind: EventAccepted, Text: "go"})
	ev := s.Log().Append(Event{Kind: EventToolUse, Tool: &agent.ToolCall{ID: "t1", Name: "Bash"}, Source: &agent.Source{Keeper: "k", Seq: 4}})
	<-entered
	done := make(chan error, 1)
	go func() { done <- h.Commit("a", ev.Seq) }()
	select {
	case err := <-done:
		t.Fatalf("Commit returned before the watcher applied the event: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if r := loadRec(t, reg, "a"); r.Spec.Committed != nil {
		t.Fatalf("cursor saved before the event was applied: %+v", r.Spec.Committed)
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r := loadRec(t, reg, "a")
	if r.Spec.Committed == nil || r.Recovery == nil || r.Recovery.InFlight == nil || r.Recovery.InFlight.ID != "t1" {
		t.Fatalf("cursor and recovery not saved together: %+v / %+v", r.Spec.Committed, r.Recovery)
	}
}

// CommitContext gives up with the context's error and saves nothing.
func TestCommitContextTimeout(t *testing.T) {
	gate := make(chan struct{})
	testBeforeObserve = func(ev Event) {
		if ev.Kind == EventText {
			<-gate
		}
	}
	defer func() { testBeforeObserve = nil }()
	reg, _ := testReg(t)
	h, _ := New(Config{Registry: reg, Open: func(s Spec) (Session, error) { return newLogOnly(s.ID), nil }})
	defer h.Shutdown(context.Background())
	defer close(gate)
	s, _ := h.Create(Spec{ID: "a"})
	ev := s.Log().Append(Event{Kind: EventText, Text: "x", Source: &agent.Source{Keeper: "k", Seq: 1}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := h.CommitContext(ctx, "a", ev.Seq); err == nil {
		t.Fatal("no error though the watcher is behind")
	}
	if r := loadRec(t, reg, "a"); r.Spec.Committed != nil {
		t.Fatalf("saved after a timeout: %+v", r.Spec.Committed)
	}
}

// After Shutdown no watcher runs: Commit saves at once.
func TestCommitAfterShutdown(t *testing.T) {
	reg, _ := testReg(t)
	h, _ := New(Config{Registry: reg, Open: func(s Spec) (Session, error) { return newLogOnly(s.ID), nil }})
	s, _ := h.Create(Spec{ID: "a"})
	ev := s.Log().Append(Event{Kind: EventText, Text: "x", Source: &agent.Source{Keeper: "k", Seq: 1}})
	h.Shutdown(context.Background())
	if err := h.Commit("a", ev.Seq); err != nil {
		t.Fatal(err)
	}
	// An event the stopped watcher never applied is not certified.
	late := s.Log().Append(Event{Kind: EventText, Text: "y", Source: &agent.Source{Keeper: "k", Seq: 2}})
	if err := h.Commit("a", late.Seq); err == nil {
		t.Fatal("committed an event the watcher never applied")
	}
	if r := loadRec(t, reg, "a"); r.Spec.Committed == nil || r.Spec.Committed.Seq != 1 {
		t.Fatalf("cursor moved past an unapplied event: %+v", r.Spec.Committed)
	}
}

// A runtime re-attach that finds the agent gone waits for the replay the
// take-over appended: a turn that ended there gets no self-check.
func TestReattachWaitsForReplay(t *testing.T) {
	reg, _ := testReg(t)
	var fk *keeperFake
	h, err := New(Config{Registry: reg, Open: func(s Spec) (Session, error) {
		fk = &keeperFake{logOnly: newLogOnly(s.ID), take: func(l *logOnly) (bool, error) {
			l.log.Append(Event{Kind: EventTurnEnd})
			return false, nil
		}}
		return fk, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	s, _ := h.Create(Spec{ID: "a"})
	s.Log().Append(Event{Kind: EventAccepted, Text: "go"})
	waitRec(t, reg, "a", func(r Record) bool { return r.Recovery != nil && r.Recovery.Active })
	defer slowObserve(60 * time.Millisecond)()
	s.Log().Append(Event{Kind: EventExited, Detached: true})
	time.Sleep(400 * time.Millisecond)
	if hasKind(fk, 0, agent.EventRecovered) || hasKind(fk, 0, agent.EventIntervention) {
		t.Fatal("a turn that ended in the replay was recovered")
	}
}

// At startup a watcher that cannot apply the replay in time defers: the
// saved self-check stays, nothing is recovered, the event says why.
func TestStartupDefersWhenReplayNotApplied(t *testing.T) {
	reg, dir := testReg(t)
	h1, err := New(Config{Registry: reg, RecoveryMessage: func(agent.Recovery) string { return "check it" },
		Open: func(s Spec) (Session, error) { return &keeperFake{logOnly: newLogOnly(s.ID)}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := h1.Create(Spec{ID: "a"})
	s.Log().Append(Event{Kind: EventAccepted, Text: "go"})
	s.Log().Append(Event{Kind: EventExited, Err: "killed"})
	waitRec(t, reg, "a", func(r Record) bool { return r.Recovery != nil && r.Recovery.SelfCheck != "" })

	gate := make(chan struct{})
	testBeforeObserve = func(ev Event) {
		if ev.Kind == EventTurnEnd {
			<-gate
		}
	}
	old := settleWait
	settleWait = 50 * time.Millisecond
	defer func() { testBeforeObserve, settleWait = nil, old }()
	var fk *keeperFake
	reg2 := copyRegistry(t, dir)
	after := loadRec(t, reg2, "a").NextSeq - 1
	h2, err := New(Config{Registry: reg2, Open: func(s Spec) (Session, error) {
		fk = &keeperFake{logOnly: newLogOnly(s.ID), take: func(l *logOnly) (bool, error) {
			l.log.Append(Event{Kind: EventTurnEnd})
			return false, nil
		}}
		return fk, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Shutdown(context.Background())
	defer close(gate)
	if got := h2.sessions["a"].recovery().SelfCheck; got != "check it" {
		t.Fatalf("self-check cleared before the replay was applied: %q", got)
	}
	time.Sleep(100 * time.Millisecond)
	if hasKind(fk, after, agent.EventRecovered) || hasKind(fk, after, agent.EventIntervention) {
		t.Fatal("recovered on a half-applied replay")
	}
	evs, err := fk.Log().Since(after)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		found = found || ev.Kind == EventOther && strings.HasPrefix(ev.Text, "recovery deferred")
	}
	if !found {
		t.Fatal("no deferred event")
	}
	if len(h2.LoadErrors()) == 0 {
		t.Fatal("no load error")
	}
}

// slowObserve makes the watcher lag behind the log.
func slowObserve(d time.Duration) func() {
	testBeforeObserve = func(Event) { time.Sleep(d) }
	return func() { testBeforeObserve = nil }
}

// kept record of a session mid-turn, from a first host.
func keptMidTurn(t *testing.T) string {
	t.Helper()
	reg, dir := testReg(t)
	h, err := New(Config{Registry: reg, Open: func(s Spec) (Session, error) {
		return &keeperFake{logOnly: newLogOnly(s.ID)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := h.Create(Spec{ID: "a"})
	s.Log().Append(Event{Kind: EventAccepted, Text: "go"})
	waitRec(t, reg, "a", func(r Record) bool { return r.Kept && r.Recovery != nil && r.Recovery.Active })
	return dir
}

// The journal tail that ends the turn is applied before New decides: a
// gone keeper whose turn ended gets no self-check.
func TestTakeOverTailAppliedBeforeDecision(t *testing.T) {
	dir := keptMidTurn(t)
	defer slowObserve(40 * time.Millisecond)()
	var fk *keeperFake
	reg := copyRegistry(t, dir)
	after := loadRec(t, reg, "a").NextSeq - 1
	h, err := New(Config{Registry: reg, Open: func(s Spec) (Session, error) {
		fk = &keeperFake{logOnly: newLogOnly(s.ID), take: func(l *logOnly) (bool, error) {
			l.log.Append(Event{Kind: EventAccepted, Text: "again"})
			l.log.Append(Event{Kind: EventText, Text: "done"})
			l.log.Append(Event{Kind: EventTurnEnd})
			return false, nil
		}}
		return fk, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	time.Sleep(100 * time.Millisecond)
	if hasKind(fk, after, agent.EventRecovered) || hasKind(fk, after, agent.EventIntervention) {
		t.Fatal("an ended turn was recovered")
	}
}

// An approval open in the tail, then the exit: a person decides.
func TestTakeOverTailApprovalIsIntervention(t *testing.T) {
	dir := keptMidTurn(t)
	defer slowObserve(40 * time.Millisecond)()
	var fk *keeperFake
	reg := copyRegistry(t, dir)
	after := loadRec(t, reg, "a").NextSeq - 1
	h, err := New(Config{Registry: reg, Open: func(s Spec) (Session, error) {
		fk = &keeperFake{logOnly: newLogOnly(s.ID), take: func(l *logOnly) (bool, error) {
			l.log.Append(Event{Kind: EventApproval, Approval: &Approval{ID: "ap1", Tool: "Bash"}})
			l.log.Append(Event{Kind: EventExited, Err: "gone"})
			return false, nil
		}}
		return fk, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	deadline := time.Now().Add(3 * time.Second)
	for !hasKind(fk, after, agent.EventIntervention) {
		if time.Now().After(deadline) {
			t.Fatal("no intervention")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if hasKind(fk, after, agent.EventRecovered) {
		t.Fatal("resumed past an open approval")
	}
}

// The self-check is saved with its attempt; a second host that sees it
// accepted continues the turn instead of counting a new one.
func TestSelfCheckPersistedAcrossHosts(t *testing.T) {
	reg, dir := testReg(t)
	var mu sync.Mutex
	var s1 *keeperFake
	h1, err := New(Config{Registry: reg, RecoveryMessage: func(agent.Recovery) string { return "check it" },
		Open: func(s Spec) (Session, error) {
			mu.Lock()
			defer mu.Unlock()
			s1 = &keeperFake{logOnly: newLogOnly(s.ID)}
			return s1, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := h1.Create(Spec{ID: "a"})
	s.Log().Append(Event{Kind: EventAccepted, Text: "go"})
	s.Log().Append(Event{Kind: EventExited, Err: "killed"})
	r := waitRec(t, reg, "a", func(r Record) bool { return r.Recovery != nil && r.Recovery.SelfCheck != "" })
	if r.Recovery.Attempts != 1 || r.Recovery.SelfCheck != "check it" || r.Recovery.Turn != 1 {
		t.Fatalf("decision not saved with its self-check: %+v", r.Recovery)
	}
	h2, err := New(Config{Registry: copyRegistry(t, dir), Open: func(s Spec) (Session, error) {
		return &keeperFake{logOnly: newLogOnly(s.ID), take: func(l *logOnly) (bool, error) {
			l.log.Append(Event{Kind: EventAccepted, Text: "check it"})
			return true, nil
		}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Shutdown(context.Background())
	got := h2.sessions["a"].recovery()
	if got.Attempts != 1 || got.Turn != 1 || got.SelfCheck != "" {
		t.Fatalf("the accepted self-check was taken as a person's turn: %+v", got)
	}
}
