package host_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/budget"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/host/hosttest"
)

// gatedHost opens costly sessions (Send can be held at a gate).
func gatedHost(t *testing.T, cfg host.Config) (*host.Host, func(id string) *costly) {
	t.Helper()
	var mu sync.Mutex
	made := map[string]*costly{}
	cfg.Open = func(s host.Spec) (agent.Session, error) {
		c := &costly{Session: hosttest.New(s.ID)}
		mu.Lock()
		made[s.ID] = c
		mu.Unlock()
		return c, nil
	}
	h, err := host.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Shutdown(context.Background()) })
	return h, func(id string) *costly {
		mu.Lock()
		defer mu.Unlock()
		return made[id]
	}
}

// holdSend makes c's next Send wait until the returned func is called, and
// returns once a Send is waiting there.
func holdSend(t *testing.T, c *costly, send func() error) (release func() error) {
	t.Helper()
	gate := make(chan struct{})
	c.mu.Lock()
	c.sendGate = gate
	c.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- send() }()
	for {
		c.mu.Lock()
		in := c.inSend
		c.mu.Unlock()
		if in {
			break
		}
		time.Sleep(time.Millisecond)
	}
	return func() error {
		c.mu.Lock()
		c.sendGate = nil
		c.mu.Unlock()
		close(gate)
		return <-done
	}
}

// A Send that is starting the agent when Shutdown runs ends first, and the
// agent is stopped after it: none runs once Shutdown returned.
func TestShutdownWaitsForAStartingSend(t *testing.T) {
	h, get := gatedHost(t, host.Config{})
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a"})
	release := holdSend(t, get("a"), func() error { return h.Send(ctx, "a", "hi") })
	down := make(chan error, 1)
	go func() { down <- h.Shutdown(ctx) }()
	time.Sleep(30 * time.Millisecond) // Shutdown is waiting for the Send now
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := <-down; err != nil {
		t.Fatal(err)
	}
	if st := get("a").State(); st == agent.StateLive || st == agent.StateBusy {
		t.Fatalf("agent %s after Shutdown", st)
	}
	if err := h.Send(ctx, "a", "again"); !errors.Is(err, host.ErrShutdown) {
		t.Fatalf("Send after Shutdown: %v", err)
	}
}

// Remove waits for an operation running on the session: its late save
// cannot bring the record back, and the id stays taken until the session is
// gone.
func TestRemoveWaitsForAnOperation(t *testing.T) {
	reg, err := host.OpenRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h, get := gatedHost(t, host.Config{Registry: reg})
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a"})
	release := holdSend(t, get("a"), func() error { return h.Send(ctx, "a", "hi") })
	removed := make(chan error, 1)
	go func() { removed <- h.Remove("a") }()
	time.Sleep(30 * time.Millisecond) // Remove is waiting for the Send now
	if _, err := h.Create(host.Spec{ID: "a"}); !errors.Is(err, host.ErrExists) {
		t.Fatalf("Create during Remove: %v", err)
	}
	_ = release()
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if recs, _ := reg.Load(); len(recs) != 0 {
		t.Fatalf("records after Remove: %+v", recs)
	}
	if err := h.Remove("a"); !errors.Is(err, host.ErrNotFound) {
		t.Fatalf("second Remove: %v", err)
	}
	if _, err := h.Create(host.Spec{ID: "a"}); err != nil {
		t.Fatalf("Create after Remove: %v", err)
	}
}

// Events handed out after the last record write keep their seqs after a
// crash: the reopened session goes on past them.
func TestSeqsNotReusedAfterACrash(t *testing.T) {
	dir := t.TempDir()
	reg, _ := host.OpenRegistry(dir)
	h, get := gatedHost(t, host.Config{Registry: reg})
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a"})
	turnDone(t, h, "a", "hi")
	// Text the agent writes mid-turn: no record write follows it.
	last := get("a").Log().Append(agent.Event{Kind: agent.EventText, Text: "thinking"}).Seq

	// Crash: a second host loads the registry as it is now.
	reg2, _ := host.OpenRegistry(dir)
	h2, err := host.New(host.Config{Registry: reg2, Open: func(s host.Spec) (agent.Session, error) { return hosttest.New(s.ID), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Shutdown(ctx)
	s2, _ := h2.Get("a")
	if got := s2.Log().Append(agent.Event{Kind: agent.EventText}).Seq; got <= last {
		t.Fatalf("after the crash a new event got seq %d; %d was handed out before", got, last)
	}
}

// After a clean Shutdown a UI's cursor carries on with no gap.
func TestSeqsExactAfterShutdown(t *testing.T) {
	dir := t.TempDir()
	reg, _ := host.OpenRegistry(dir)
	h, _ := gatedHost(t, host.Config{Registry: reg})
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a"})
	turnDone(t, h, "a", "hi")
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	s, _ := h.Get("a")
	last := s.Log().Last()
	h2, _ := host.New(host.Config{Registry: reg, Open: func(s host.Spec) (agent.Session, error) { return hosttest.New(s.ID), nil }})
	defer h2.Shutdown(ctx)
	s2, _ := h2.Get("a")
	if _, err := s2.Log().Since(last); err != nil {
		t.Fatalf("cursor %d after a clean restart: %v", last, err)
	}
}

// liar reports live once, as a state read just before its agent died.
type liar struct {
	*hosttest.Session
	lie atomic.Bool
}

func (l *liar) State() agent.State {
	if l.lie.Swap(false) {
		return agent.StateLive
	}
	return l.Session.State()
}

// A Send that found the agent live, which then died and was started again
// by the Send, still keeps MaxLive: another idle session is stopped.
func TestRestartAfterDeathKeepsMaxLive(t *testing.T) {
	var b *liar
	h, err := host.New(host.Config{MaxLive: 1, Open: func(s host.Spec) (agent.Session, error) {
		if s.ID == "b" {
			b = &liar{Session: hosttest.New("b")}
			return b, nil
		}
		return hosttest.New(s.ID), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	_, _ = h.Create(host.Spec{ID: "a"})
	_, _ = h.Create(host.Spec{ID: "b"})
	turnDone(t, h, "a", "hi")
	b.lie.Store(true)
	if err := h.Send(context.Background(), "b", "hi"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second) // trimLoop works on its own
	for countLive(h) > 1 {
		if time.Now().After(deadline) {
			t.Fatalf("%d live with MaxLive 1: %s", countLive(h), states(h))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// silent accepts a Send without the agent taking it (it died first).
type silent struct {
	*hosttest.Session
	drop atomic.Bool
}

func (s *silent) Send(ctx context.Context, text string) error {
	if s.drop.Load() {
		return nil
	}
	return s.Session.Send(ctx, text)
}

// Existing is recorded once the agent took a message, not when it was
// written: a message the agent never read leaves nothing to resume.
func TestExistingOnlyOnceAccepted(t *testing.T) {
	reg, _ := host.OpenRegistry(t.TempDir())
	var a *silent
	h, _ := host.New(host.Config{Registry: reg, Open: func(s host.Spec) (agent.Session, error) {
		a = &silent{Session: hosttest.New(s.ID)}
		return a, nil
	}})
	defer h.Shutdown(context.Background())
	_, _ = h.Create(host.Spec{ID: "a"})
	a.drop.Store(true)
	if err := h.Send(context.Background(), "a", "lost"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if recordOf(t, reg, "a").Spec.Existing {
		t.Fatal("Existing recorded for a message the agent never took")
	}
	a.drop.Store(false)
	turnDone(t, h, "a", "hi")
	deadline := time.Now().Add(5 * time.Second)
	for !recordOf(t, reg, "a").Spec.Existing {
		if time.Now().After(deadline) {
			t.Fatal("Existing not recorded after the agent took a message")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// appendsOnSet is a provider that writes an event while it changes the
// model (as a real one may log the change): at a seq reservation.
type appendsOnSet struct{ *hosttest.Session }

func (a *appendsOnSet) SetModel(ctx context.Context, model string) error {
	a.Log().Append(agent.Event{Kind: agent.EventOther, Text: "model " + model})
	return a.Session.SetModel(ctx, model)
}

// A change does not hold the session's spec lock while the provider runs:
// an event it appends may reserve seqs, which must not wait for that lock.
func TestChangeDoesNotBlockSeqReservation(t *testing.T) {
	reg, _ := host.OpenRegistry(t.TempDir())
	h, _ := host.New(host.Config{Registry: reg, Open: func(s host.Spec) (agent.Session, error) {
		return &appendsOnSet{hosttest.New(s.ID)}, nil
	}})
	defer h.Shutdown(context.Background())
	_, _ = h.Create(host.Spec{ID: "a"})
	done := make(chan error, 1)
	go func() { done <- h.SetModel(context.Background(), "a", "sonnet") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SetModel deadlocked with the seq reservation")
	}
}

// The Budget's callbacks run after the cost is booked: a check made from
// one (a Send to the same session) sees the cost once, not twice.
func TestBudgetCallbackSeesCostOnce(t *testing.T) {
	var h *host.Host
	sendErr := make(chan error, 1)
	b := budget.New(10, budget.WithWarnFraction(0.5), budget.OnWarn(func(budget.Snapshot) {
		sendErr <- h.Send(context.Background(), "a", "again")
	}))
	var a *costly
	h, _ = host.New(host.Config{Budget: b, Open: func(s host.Spec) (agent.Session, error) {
		c := &costly{Session: hosttest.New(s.ID)}
		if s.ID == "a" {
			a = c
		}
		return c, nil
	}})
	defer h.Shutdown(context.Background())
	_, _ = h.Create(host.Spec{ID: "a"})
	a.mu.Lock()
	a.spent = 6 // $6 of $10: past the warning, under the cap
	a.mu.Unlock()
	turnDone(t, h, "a", "hi") // the watcher books it at the turn end
	select {
	case err := <-sendErr:
		if err != nil {
			t.Fatalf("Send from the warning callback: %v ($6 of $10 spent)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no warning")
	}
}

// Over the cap with every live session busy, the host gets back under it
// once one of them goes idle, with no new start to trigger it.
func TestOverCapRetriedWhenASessionIdles(t *testing.T) {
	var b *liar
	h, err := host.New(host.Config{MaxLive: 1, Open: func(s host.Spec) (agent.Session, error) {
		if s.ID == "b" {
			b = &liar{Session: hosttest.New("b")}
			return b, nil
		}
		return hosttest.New(s.ID), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a"})
	_, _ = h.Create(host.Spec{ID: "b"})
	if err := h.Send(ctx, "a", "tool Bash"); err != nil { // a stays busy: waits for approval
		t.Fatal(err)
	}
	a, _ := h.Get("a")
	waitApproval(t, a)
	b.lie.Store(true)
	if err := h.Send(ctx, "b", "tool Bash"); err != nil { // b busy too: over the cap, nothing idle
		t.Fatal(err)
	}
	waitApproval(t, b)
	time.Sleep(50 * time.Millisecond)
	if n := countLive(h); n != 2 {
		t.Fatalf("setup: %d live: %s", n, states(h))
	}
	if err := a.Approve(ctx, a.Pending()[0].ID, agent.Decision{Allow: true}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for countLive(h) > 1 {
		if time.Now().After(deadline) {
			t.Fatalf("still over the cap after a went idle: %s", states(h))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A start that waits for another one (the start lock) gives up with its own
// context.
func TestStartWaitEndsWithContext(t *testing.T) {
	h, get := gatedHost(t, host.Config{MaxLive: 2})
	_, _ = h.Create(host.Spec{ID: "a"})
	_, _ = h.Create(host.Spec{ID: "b"})
	release := holdSend(t, get("a"), func() error { return h.Send(context.Background(), "a", "hi") }) // a cold start, held
	var once sync.Once
	release0 := release
	release = func() error { var err error; once.Do(func() { err = release0() }); return err }
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	got := make(chan error, 1)
	go func() { got <- h.Send(ctx, "b", "hi") }()
	select {
	case err := <-got:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Send while another start runs: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = release() // let the waiting Send finish so the test can end
		<-got
		t.Fatal("Send waited past its context for another start")
	}
	if err := h.Send(ctx, "b", "late"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send with an ended context: %v", err)
	}
}

// slowStop's Stop ignores its context until released.
type slowStop struct {
	*hosttest.Session
	stopping chan struct{}
	release  chan struct{}
}

func (s *slowStop) Stop(ctx context.Context) error {
	select {
	case s.stopping <- struct{}{}:
	default:
	}
	<-s.release
	return s.Session.Stop(ctx)
}

// Shutdown keeps its deadline while the host's own trim is in a slow Stop.
func TestShutdownDeadlineWhileTrimStops(t *testing.T) {
	a := &slowStop{Session: hosttest.New("a"), stopping: make(chan struct{}, 1), release: make(chan struct{})}
	var b *alwaysLive
	h, err := host.New(host.Config{MaxLive: 1, Open: func(s host.Spec) (agent.Session, error) {
		if s.ID == "a" {
			return a, nil
		}
		b = &alwaysLive{Session: hosttest.New(s.ID)}
		return b, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { close(a.release) }) }
	defer release()
	_, _ = h.Create(host.Spec{ID: "a"})
	_, _ = h.Create(host.Spec{ID: "b"})
	turnDone(t, h, "a", "hi")
	b.lie.Store(true) // b's start skips making room (it looks live): trimLoop stops a
	if err := h.Send(context.Background(), "b", "hi"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.stopping:
	case <-time.After(5 * time.Second):
		t.Fatal("trim never stopped a")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	got := make(chan error, 1)
	go func() { got <- h.Shutdown(ctx) }()
	select {
	case err := <-got:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		release()
		<-got
		t.Fatal("Shutdown waited past its deadline for the trim loop")
	}
}

// alwaysLive reports live while lie is set, however often it is asked.
type alwaysLive struct {
	*hosttest.Session
	lie atomic.Bool
}

func (l *alwaysLive) State() agent.State {
	if l.lie.Load() {
		return agent.StateLive
	}
	return l.Session.State()
}
