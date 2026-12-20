package host_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/budget"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/host/hosttest"
)

func fakeHost(t *testing.T, cfg host.Config) (*host.Host, map[string]*hosttest.Session) {
	t.Helper()
	made := map[string]*hosttest.Session{}
	n := 0
	cfg.Open = func(spec host.Spec) (agent.Session, error) {
		if spec.ID == "" {
			n++
			spec.ID = fmt.Sprint("auto-", n)
		}
		if spec.ID == "bad" {
			return nil, errors.New("cannot open")
		}
		s := hosttest.New(spec.ID)
		made[spec.ID] = s
		return s, nil
	}
	h, err := host.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Shutdown(context.Background()) })
	return h, made
}

func waitState(t *testing.T, s agent.Session, want agent.State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.State() != want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: state %s, want %s", s.ID(), s.State(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func states(h *host.Host) string {
	var b []byte
	for _, i := range h.List() {
		b = fmt.Appendf(b, "%s=%s ", i.Spec.ID, i.State)
	}
	return string(b)
}

// TestHost_WithFakeSession (scenario S7): the host runs on the in-memory
// fake, with no Claude type anywhere: many sessions, lookup, the live cap,
// idle eviction, shutdown.
func TestHost_WithFakeSession(t *testing.T) {
	t.Run("create get list remove", func(t *testing.T) {
		h, _ := fakeHost(t, host.Config{})
		a, err := h.Create(host.Spec{ID: "a", WorkDir: "/w", Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Create(host.Spec{ID: "a"}); !errors.Is(err, host.ErrExists) {
			t.Fatal(err)
		}
		auto, err := h.Create(host.Spec{})
		if err != nil || auto.ID() != "auto-1" {
			t.Fatal(auto, err)
		}
		if _, err := h.Create(host.Spec{ID: "bad"}); err == nil {
			t.Fatal("open error lost")
		}
		if got, err := h.Get("a"); err != nil || got != a {
			t.Fatal(err)
		}
		if _, err := h.Get("zz"); !errors.Is(err, host.ErrNotFound) {
			t.Fatal(err)
		}
		l := h.List()
		if len(l) != 2 || l[0].Spec.ID != "a" || l[0].Spec.Model != "m" || l[0].State != agent.StateIdle || l[1].Spec.ID != "auto-1" {
			t.Fatalf("list = %+v", l)
		}
		if err := h.Remove("a"); err != nil || a.State() != agent.StateClosed {
			t.Fatal(err, a.State())
		}
		if err := h.Remove("a"); !errors.Is(err, host.ErrNotFound) {
			t.Fatal(err)
		}
		if err := h.Send(context.Background(), "a", "x"); !errors.Is(err, host.ErrNotFound) {
			t.Fatal(err)
		}
	})

	t.Run("live cap stops the least recently active", func(t *testing.T) {
		h, _ := fakeHost(t, host.Config{MaxLive: 2})
		ctx := context.Background()
		for _, id := range []string{"a", "b", "c"} {
			if _, err := h.Create(host.Spec{ID: id}); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"a", "b"} {
			if err := h.Send(ctx, id, "hi "+id); err != nil {
				t.Fatal(err)
			}
			s, _ := h.Get(id)
			waitState(t, s, agent.StateLive)
			time.Sleep(5 * time.Millisecond) // distinct activity times
		}
		if err := h.Send(ctx, "c", "hi c"); err != nil {
			t.Fatal(err)
		}
		a, _ := h.Get("a")
		c, _ := h.Get("c")
		waitState(t, c, agent.StateLive)
		if a.State() != agent.StateIdle {
			t.Fatalf("a not evicted: %s", states(h))
		}
		// a comes back on its next Send (b is now the oldest and goes).
		if err := h.Send(ctx, "a", "back"); err != nil {
			t.Fatal(err)
		}
		waitState(t, a, agent.StateLive)
		b, _ := h.Get("b")
		if b.State() != agent.StateIdle {
			t.Fatalf("b not evicted: %s", states(h))
		}
		// A busy session is never evicted: with both live ones busy, a third
		// start fails.
		for _, s := range []agent.Session{a, c} {
			ch, _ := s.Events(ctx, s.Log().Last())
			if err := h.Send(ctx, s.ID(), "tool Bash"); err != nil {
				t.Fatal(err)
			}
			for e := range ch {
				if e.Kind == agent.EventApproval {
					break
				}
			}
		}
		if err := h.Send(ctx, "b", "x"); !errors.Is(err, host.ErrTooManyLive) {
			t.Fatalf("Send with all busy = %v (%s)", err, states(h))
		}
		if err := h.Reacquire(ctx, "b"); !errors.Is(err, host.ErrTooManyLive) {
			t.Fatal(err)
		}
		for _, s := range []agent.Session{a, c} {
			_ = s.Approve(ctx, s.Pending()[0].ID, agent.Decision{})
			waitState(t, s, agent.StateLive)
		}
		if err := h.Reacquire(ctx, "b"); err != nil {
			t.Fatal(err)
		}
		if n := countLive(h); n != 2 {
			t.Fatalf("%d live: %s", n, states(h))
		}
	})

	t.Run("idle eviction", func(t *testing.T) {
		h, _ := fakeHost(t, host.Config{IdleAfter: 80 * time.Millisecond})
		s, _ := h.Create(host.Spec{ID: "a"})
		if err := h.Send(context.Background(), "a", "hi"); err != nil {
			t.Fatal(err)
		}
		waitState(t, s, agent.StateLive)
		waitState(t, s, agent.StateIdle)
		if l := h.List(); l[0].LastActive.IsZero() || l[0].LastSeq == 0 {
			t.Fatalf("info = %+v", l[0])
		}
		// A session waiting on an approval is busy: never stopped as idle.
		ch, _ := s.Events(context.Background(), s.Log().Last())
		if err := h.Send(context.Background(), "a", "tool Bash"); err != nil {
			t.Fatal(err)
		}
		for e := range ch {
			if e.Kind == agent.EventApproval {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
		if s.State() != agent.StateBusy {
			t.Fatalf("busy session stopped: %s", s.State())
		}
	})

	t.Run("shutdown ends turns and keeps sessions", func(t *testing.T) {
		h, made := fakeHost(t, host.Config{})
		ctx := context.Background()
		for _, id := range []string{"a", "b"} {
			_, _ = h.Create(host.Spec{ID: id})
		}
		_ = h.Send(ctx, "a", "hi")
		b, _ := h.Get("b")
		ch, _ := b.Events(ctx, 0)
		_ = h.Send(ctx, "b", "tool Bash") // waits on an approval
		for e := range ch {
			if e.Kind == agent.EventApproval {
				break
			}
		}
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := h.Shutdown(sctx); err != nil {
			t.Fatal(err)
		}
		for id, s := range made {
			if s.State() != agent.StateIdle {
				t.Errorf("%s after shutdown: %s", id, s.State())
			}
		}
		if len(h.List()) != 2 {
			t.Fatal("sessions dropped")
		}
		if err := h.Send(ctx, "a", "x"); !errors.Is(err, host.ErrShutdown) {
			t.Fatal(err)
		}
		if _, err := h.Create(host.Spec{ID: "c"}); !errors.Is(err, host.ErrShutdown) {
			t.Fatal(err)
		}
		if err := h.Shutdown(ctx); err != nil {
			t.Fatal("second shutdown", err)
		}
	})

	if _, err := host.New(host.Config{}); err == nil {
		t.Fatal("New without Open")
	}
}

func countLive(h *host.Host) int {
	n := 0
	for _, i := range h.List() {
		if i.State == agent.StateLive || i.State == agent.StateBusy {
			n++
		}
	}
	return n
}

// stuckStop is a fake whose Stop fails or hangs.
type stuckStop struct {
	*hosttest.Session
	err   error
	block chan struct{}
}

func (s *stuckStop) Stop(ctx context.Context) error {
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
		}
	}
	if s.err != nil {
		return s.err
	}
	return s.Session.Stop(ctx)
}

func TestHostStopFailures(t *testing.T) {
	ctx := context.Background()
	block := make(chan struct{})
	defer close(block)
	h, err := host.New(host.Config{MaxLive: 1, Open: func(spec host.Spec) (agent.Session, error) {
		switch spec.ID {
		case "fails":
			return &stuckStop{Session: hosttest.New(spec.ID), err: errors.New("boom")}, nil
		case "hangs":
			return &stuckStop{Session: hosttest.New(spec.ID), block: block}, nil
		}
		return hosttest.New(spec.ID), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"fails", "hangs", "other"} {
		_, _ = h.Create(host.Spec{ID: id})
	}
	if err := h.Send(ctx, "fails", "hi"); err != nil {
		t.Fatal(err)
	}
	s, _ := h.Get("fails")
	waitState(t, s, agent.StateLive)
	if err := h.Send(ctx, "other", "hi"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("make room with a failing Stop = %v", err)
	}
	// Shutdown reports a failing Stop, and gives up on a hanging one at ctx.
	sctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := h.Shutdown(sctx); err == nil {
		t.Fatal("shutdown hid a failure")
	}

	h2, _ := host.New(host.Config{Open: func(spec host.Spec) (agent.Session, error) {
		return &stuckStop{Session: hosttest.New(spec.ID), err: errors.New("boom")}, nil
	}})
	_, _ = h2.Create(host.Spec{ID: "x"})
	if err := h2.Shutdown(ctx); err == nil || !strings.Contains(err.Error(), "x: boom") {
		t.Fatalf("shutdown error = %v", err)
	}
}

// Two Creates that the Opener gives the same id: the second is refused and
// its session closed.
func TestHostCreateSameIDFromOpener(t *testing.T) {
	var made []*hosttest.Session
	h, _ := host.New(host.Config{Open: func(host.Spec) (agent.Session, error) {
		s := hosttest.New("same")
		made = append(made, s)
		return s, nil
	}})
	defer h.Shutdown(context.Background())
	if _, err := h.Create(host.Spec{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Create(host.Spec{}); !errors.Is(err, host.ErrExists) {
		t.Fatal(err)
	}
	if made[1].State() != agent.StateClosed {
		t.Fatal("refused session not closed")
	}
}

// A host restart (Shutdown, then New over the same registry) keeps every
// session with its spec, marks the ones that took a message as existing,
// and continues their event seqs.
func TestHostRestartFromRegistry(t *testing.T) {
	dir := t.TempDir()
	reg, err := host.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	opened := map[string]host.Spec{}
	open := func(spec host.Spec) (agent.Session, error) {
		if spec.ID == "cannot" {
			return nil, errors.New("cannot reopen")
		}
		opened[spec.ID] = spec
		return hosttest.New(spec.ID), nil
	}
	ctx := context.Background()
	h1, err := host.New(host.Config{Open: open, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	for _, sp := range []host.Spec{{ID: "a", WorkDir: "/wa", Model: "m1"}, {ID: "b", WorkDir: "/wb", Model: "m2"}, {ID: "cannot"}} {
		if _, err := h1.Create(sp); err != nil && sp.ID != "cannot" {
			t.Fatal(err)
		}
	}
	// "cannot" never opens; write its record by hand to see a reopen
	// failure after the restart.
	if err := reg.Save(host.Record{Spec: host.Spec{ID: "cannot"}, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := h1.Send(ctx, "a", "hello"); err != nil {
		t.Fatal(err)
	}
	a1, _ := h1.Get("a")
	waitState(t, a1, agent.StateLive)
	if err := h1.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	lastSeq := a1.Log().Last() // includes the stop events of the shutdown
	_ = os.WriteFile(filepath.Join(dir, "junk.json"), []byte("{"), 0o600)

	h2, err := host.New(host.Config{Open: open, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Shutdown(ctx)
	if errs := h2.LoadErrors(); len(errs) != 2 {
		t.Fatalf("load errors = %v", errs)
	}
	l := h2.List()
	if len(l) != 2 || l[0].Spec.ID != "a" || l[0].Spec.WorkDir != "/wa" || l[0].Spec.Model != "m1" || l[1].Spec.Model != "m2" {
		t.Fatalf("list after restart = %+v", l)
	}
	if !opened["a"].Existing || opened["b"].Existing {
		t.Fatalf("existing: a=%v b=%v", opened["a"].Existing, opened["b"].Existing)
	}
	if l[0].State != agent.StateIdle || l[0].LastActive.IsZero() {
		t.Fatalf("a after restart: %+v", l[0])
	}
	a2, _ := h2.Get("a")
	// The events of the earlier life are gone: from 0 is a gap; a UI that
	// saw lastSeq follows on with no seq reused.
	if _, err := a2.Events(ctx, 0); !errors.Is(err, agent.ErrGap) {
		t.Fatalf("Events(0) after restart = %v", err)
	}
	ch, err := a2.Events(ctx, lastSeq)
	if err != nil {
		t.Fatal(err)
	}
	if err := h2.Send(ctx, "a", "again"); err != nil {
		t.Fatal(err)
	}
	if e := <-ch; e.Seq != lastSeq+1 {
		t.Fatalf("first seq after restart = %d, want %d", e.Seq, lastSeq+1)
	}
	if err := h2.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.json")); !os.IsNotExist(err) {
		t.Fatal("removed session still on disk")
	}

	// Save failures: Create fails, later ones go to OnSaveError.
	if _, err := h1.Create(host.Spec{ID: "late"}); !errors.Is(err, host.ErrShutdown) {
		t.Fatal(err)
	}
	// A host with no sessions (no watcher writing), over a registry whose
	// directory is gone: Create fails.
	dir2 := t.TempDir()
	reg2, _ := host.OpenRegistry(dir2)
	h4, _ := host.New(host.Config{Open: open, Registry: reg2})
	defer h4.Shutdown(ctx)
	_ = os.RemoveAll(dir2)
	if _, err := h4.Create(host.Spec{ID: "c"}); err == nil {
		t.Fatal("Create with an unwritable registry")
	}
	_ = h2.Shutdown(ctx) // its watchers would race the directory removal below
	var mu sync.Mutex
	var got []string
	h3, _ := host.New(host.Config{Open: open, Registry: reg, OnSaveError: func(id string, err error) {
		mu.Lock()
		got = append(got, id)
		mu.Unlock()
	}})
	defer h3.Shutdown(ctx)
	_ = os.MkdirAll(dir, 0o700)
	if _, err := h3.Create(host.Spec{ID: "d"}); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(dir)
	_ = h3.Send(ctx, "d", "x")
	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 || got[0] != "d" {
		t.Fatalf("OnSaveError got %v", got)
	}
}

func waitApproval(t *testing.T, s agent.Session) agent.Approval {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for len(s.Pending()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no pending approval")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return s.Pending()[0]
}

func recordOf(t *testing.T, reg *host.Registry, id string) host.Record {
	t.Helper()
	recs, _ := reg.Load()
	for _, r := range recs {
		if r.Spec.ID == id {
			return r
		}
	}
	t.Fatalf("no record for %s", id)
	return host.Record{}
}

// An approval open when the host stops, by Shutdown or by a crash, is
// closed after the restart as cancelled, with RestartReason: never allowed,
// never left hanging.
func TestHostPendingApprovalAcrossRestart(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(map[bool]string{false: "shutdown", true: "crash"}[crash], func(t *testing.T) {
			reg, _ := host.OpenRegistry(t.TempDir())
			open := func(spec host.Spec) (agent.Session, error) { return hosttest.New(spec.ID), nil }
			ctx := context.Background()
			h1, _ := host.New(host.Config{Open: open, Registry: reg})
			defer h1.Shutdown(ctx)
			s1, _ := h1.Create(host.Spec{ID: "a"})
			if err := h1.Send(ctx, "a", "tool Bash"); err != nil {
				t.Fatal(err)
			}
			a := waitApproval(t, s1)
			if crash {
				// The watcher wrote the pending approval when it opened.
				deadline := time.Now().Add(5 * time.Second)
				// (and the turn's blocker: the watcher's last write)
				for r := recordOf(t, reg, "a"); len(r.Pending) == 0 || r.Recovery == nil || len(r.Recovery.Blockers) == 0; r = recordOf(t, reg, "a") {
					if time.Now().After(deadline) {
						t.Fatal("pending approval never saved")
					}
					time.Sleep(5 * time.Millisecond)
				}
			} else {
				if err := h1.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
				if p := recordOf(t, reg, "a").Pending; len(p) != 1 || p[0].ID != a.ID {
					t.Fatalf("record pending = %+v", p)
				}
			}

			h2, _ := host.New(host.Config{Open: open, Registry: reg})
			defer h2.Shutdown(ctx)
			s2, _ := h2.Get("a")
			// The turn waited on a person: it is closed, and the session
			// waits for one (intervention), nothing is resumed.
			evs, err := s2.Log().Since(s2.Log().Last() - 2)
			if err != nil || len(evs) != 2 || evs[0].Kind != agent.EventApprovalDone || evs[1].Kind != agent.EventIntervention {
				t.Fatalf("after restart: %+v %v", evs, err)
			}
			if d := evs[0].Approval; d.ID != a.ID || d.Outcome != "cancelled" || d.Message != host.RestartReason {
				t.Fatalf("closed as %+v", d)
			}
			if len(s2.Pending()) != 0 {
				t.Fatal("pending after restart")
			}
			if err := s2.Approve(ctx, a.ID, agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
				t.Fatalf("Approve of the old request = %v", err)
			}
			if p := recordOf(t, reg, "a").Pending; len(p) != 0 {
				t.Fatalf("record still pending: %+v", p)
			}
		})
	}
}

func TestHostChangeModelAndMode(t *testing.T) {
	h, made := fakeHost(t, host.Config{})
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a", Model: "m1"})
	if err := h.SetModel(ctx, "a", "m2"); err != nil {
		t.Fatal(err)
	}
	if err := h.SetPermissionMode(ctx, "a", "plan"); err != nil {
		t.Fatal(err)
	}
	if err := h.SetPermissionMode(ctx, "a", "bogus"); err == nil {
		t.Fatal("bogus mode")
	}
	if err := h.SetModel(ctx, "zz", "m"); !errors.Is(err, host.ErrNotFound) {
		t.Fatal(err)
	}
	if l := h.List(); l[0].Spec.Model != "m2" || l[0].Spec.PermissionMode != "plan" || made["a"].Mode() != "plan" {
		t.Fatalf("spec = %+v", l[0].Spec)
	}
	if err := h.Compact(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	made["a"].HoldBy("t")
	if err := made["a"].Compact(ctx); !errors.Is(err, agent.ErrHeld) {
		t.Fatal(err)
	}
}

func turnDone(t *testing.T, h *host.Host, id, text string) {
	t.Helper()
	s, _ := h.Get(id)
	ch, err := s.Events(context.Background(), s.Log().Last())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(context.Background(), id, text); err != nil {
		t.Fatal(err)
	}
	for e := range ch {
		if e.Kind == agent.EventTurnEnd {
			return
		}
	}
}

// A session cap and a host budget stop new turns (not running ones); the
// spend is kept across a restart, and raising the cap lets turns go on.
func TestHostSpendCaps(t *testing.T) {
	reg, _ := host.OpenRegistry(t.TempDir())
	ctx := context.Background()
	open := func(spec host.Spec) (agent.Session, error) {
		s := hosttest.New(spec.ID)
		s.SetTurnCost(1)
		return s, nil
	}
	h, _ := host.New(host.Config{Open: open, Registry: reg})
	_, _ = h.Create(host.Spec{ID: "a", MaxCostUSD: 1.5})
	turnDone(t, h, "a", "one")
	turnDone(t, h, "a", "two") // 1 < 1.5: allowed; now 2
	err := h.Send(ctx, "a", "three")
	var capErr *host.SpendCapError
	if !errors.Is(err, host.ErrSpendCap) || !errors.As(err, &capErr) || capErr.SpentUSD != 2 || capErr.MaxUSD != 1.5 || capErr.Host {
		t.Fatalf("third Send = %v", err)
	}
	if !strings.Contains(err.Error(), "session a spent $2 of its $1.5 cap") {
		t.Fatal(err)
	}
	if err := h.Compact(ctx, "a"); !errors.Is(err, host.ErrSpendCap) {
		t.Fatalf("Compact over the cap = %v", err)
	}
	a, _ := h.Get("a")
	a.(*hosttest.Session).Lock()
	n := len(a.(*hosttest.Session).Messages)
	a.(*hosttest.Session).Unlock()
	if n != 2 {
		t.Fatalf("%d messages reached the agent", n)
	}
	if l := h.List(); l[0].SpentUSD != 2 {
		t.Fatalf("spent = %v", l[0].SpentUSD)
	}
	if err := h.SetMaxCost("a", 10); err != nil {
		t.Fatal(err)
	}
	turnDone(t, h, "a", "three")
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	// After a restart the spend is still there.
	b := budget.New(4.5)
	h2, _ := host.New(host.Config{Open: open, Registry: reg, Budget: b})
	defer h2.Shutdown(ctx)
	if l := h2.List(); l[0].SpentUSD != 3 || l[0].Spec.MaxCostUSD != 10 {
		t.Fatalf("after restart: %+v", l[0])
	}
	// The host budget counts from its own start: after 5 turns of $1 it
	// is past $4.5, so the next one is refused, in any session.
	_, _ = h2.Create(host.Spec{ID: "b"})
	for _, id := range []string{"a", "b", "a", "b", "a"} {
		turnDone(t, h2, id, "x")
	}
	err = h2.Send(ctx, "b", "over")
	if !errors.As(err, &capErr) || !capErr.Host || capErr.MaxUSD != 4.5 || !strings.Contains(err.Error(), "host budget") {
		t.Fatalf("Send over the host budget = %v", err)
	}
	if b.SessionSpent("a") != 3 || b.SessionSpent("b") != 2 {
		t.Fatalf("budget by session: a=%v b=%v", b.SessionSpent("a"), b.SessionSpent("b"))
	}
	if err := h2.SetMaxCost("zz", 1); !errors.Is(err, host.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestHostSendParts(t *testing.T) {
	h, made := fakeHost(t, host.Config{})
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a"})
	if err := h.SendParts(ctx, "a", []agent.Part{{File: "x.txt"}, {Image: &agent.Image{Data: make([]byte, hosttest.MaxImageBytes+1)}}}); !errors.Is(err, agent.ErrInvalidInput) || !strings.Contains(err.Error(), "part 1 refused") {
		t.Fatal(err)
	}
	if err := h.SendParts(ctx, "a", []agent.Part{{Text: "see"}, {File: "x.txt"}, {Image: &agent.Image{MediaType: "image/png", Data: hosttest.PNG}}}); err != nil {
		t.Fatal(err)
	}
	if infos := h.List(); len(infos) != 1 || infos[0].Capabilities != made["a"].Capabilities() {
		t.Fatalf("Info.Capabilities = %+v", infos)
	}
	made["a"].Lock()
	defer made["a"].Unlock()
	if m := made["a"].Messages; len(m) != 1 || m[0] != "see @x.txt [image image/png 70 bytes]" {
		t.Fatalf("messages = %q", m)
	}
	if s := (&agent.InputError{Part: -1, Reason: "r"}).Error(); s != "agent: message refused: r" {
		t.Fatal(s)
	}
	var round agent.Part
	b, _ := json.Marshal(agent.Part{Image: &agent.Image{MediaType: "image/png", Data: hosttest.PNG}})
	if err := json.Unmarshal(b, &round); err != nil || !bytes.Equal(round.Image.Data, hosttest.PNG) {
		t.Fatalf("JSON round trip: %s, %v", b, err)
	}
}

// costly is a session whose cost shows only in SpentUSD (no turn_end event
// carries it), and whose Stop adds the cost of the turn it interrupts.
type costly struct {
	*hosttest.Session
	mu        sync.Mutex
	spent     float64
	stopAdds  float64
	sendGate  chan struct{} // when set, Send waits on it
	stops     int
	stopsInOp int // Stop calls while a Send was running
	inSend    bool
}

func (c *costly) SpentUSD() float64 { c.mu.Lock(); defer c.mu.Unlock(); return c.spent }

func (c *costly) Stop(ctx context.Context) error {
	c.mu.Lock()
	c.spent += c.stopAdds
	c.stops++
	if c.inSend {
		c.stopsInOp++
	}
	c.mu.Unlock()
	return c.Session.Stop(ctx)
}

func (c *costly) Send(ctx context.Context, text string) error {
	c.mu.Lock()
	c.inSend = true
	gate := c.sendGate
	c.mu.Unlock()
	if gate != nil {
		<-gate
	}
	err := c.Session.Send(ctx, text)
	c.mu.Lock()
	c.inSend = false
	c.mu.Unlock()
	return err
}

// Costs come from SpentUSD, not from events: none is lost when the watcher
// misses events, and Shutdown counts the cost of the turn it interrupts.
func TestHostCostsDoNotDependOnEvents(t *testing.T) {
	reg, _ := host.OpenRegistry(t.TempDir())
	b := budget.New(100)
	var c *costly
	h, _ := host.New(host.Config{Registry: reg, Budget: b, Open: func(s host.Spec) (agent.Session, error) {
		c = &costly{Session: hosttest.New(s.ID), stopAdds: 0.25}
		return c, nil
	}})
	_, _ = h.Create(host.Spec{ID: "a", MaxCostUSD: 1})
	c.mu.Lock()
	c.spent = 1 // spent with no event at all
	c.mu.Unlock()
	if err := h.Send(context.Background(), "a", "x"); !errors.Is(err, host.ErrSpendCap) {
		t.Fatalf("Send past a cap seen only in SpentUSD: %v", err)
	}
	if b.SessionSpent("a") != 1 {
		t.Fatalf("budget got %v", b.SessionSpent("a"))
	}
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	recs, _ := reg.Load()
	if recs[0].SpentUSD != 1.25 || b.SessionSpent("a") != 1.25 {
		t.Fatalf("after shutdown: record %v, budget %v (the interrupted turn's 0.25 lost)", recs[0].SpentUSD, b.SessionSpent("a"))
	}
}

// Eviction never stops a session while a Send is starting a turn in it.
func TestHostEvictionWaitsForASend(t *testing.T) {
	made := map[string]*costly{}
	var mu sync.Mutex
	h, _ := host.New(host.Config{MaxLive: 1, Open: func(s host.Spec) (agent.Session, error) {
		c := &costly{Session: hosttest.New(s.ID)}
		mu.Lock()
		made[s.ID] = c
		mu.Unlock()
		return c, nil
	}})
	defer h.Shutdown(context.Background())
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a"})
	_, _ = h.Create(host.Spec{ID: "b"})
	a := made["a"]
	if err := a.Reacquire(ctx); err != nil { // live, idle: an eviction candidate
		t.Fatal(err)
	}
	gate := make(chan struct{})
	a.mu.Lock()
	a.sendGate = gate
	a.mu.Unlock()
	sent := make(chan error, 1)
	go func() { sent <- h.Send(ctx, "a", "tool Bash") }() // stays busy: waits for approval
	for {
		a.mu.Lock()
		in := a.inSend
		a.mu.Unlock()
		if in {
			break
		}
		time.Sleep(time.Millisecond)
	}
	bErr := make(chan error, 1)
	go func() { bErr <- h.Send(ctx, "b", "hi") }()
	time.Sleep(50 * time.Millisecond) // b's start looks for room now
	close(gate)
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if err := <-bErr; !errors.Is(err, host.ErrTooManyLive) {
		t.Fatalf("b: %v (a is busy, there is no room)", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stops != 0 {
		t.Fatalf("a stopped %d times (%d during its Send)", a.stops, a.stopsInOp)
	}
}

// A session whose agent runs a background task is busy: neither idle
// eviction nor MaxLive stops it, until the task ends.
func TestHostKeepsSessionsWithTasks(t *testing.T) {
	h, made := fakeHost(t, host.Config{MaxLive: 1, IdleAfter: 20 * time.Millisecond})
	ctx := context.Background()
	_, _ = h.Create(host.Spec{ID: "a"})
	_, _ = h.Create(host.Spec{ID: "b"})
	if err := h.Send(ctx, "a", "start a background task"); err != nil {
		t.Fatal(err)
	}
	a := made["a"]
	for len(a.Tasks()) == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // five idle periods
	if st := a.State(); st != agent.StateBusy {
		t.Fatalf("state with a task running = %s", st)
	}
	if err := h.Send(ctx, "b", "hi"); !errors.Is(err, host.ErrTooManyLive) {
		t.Fatalf("b's Send with a busy = %v", err)
	}
	info := h.List()
	if len(info[0].Tasks) != 1 || info[0].Tasks[0].Status != agent.TaskRunning {
		t.Fatalf("Info.Tasks = %+v", info[0].Tasks)
	}
	id := a.Tasks()[0].ID
	if err := h.StopTask(ctx, "a", id); err != nil {
		t.Fatal(err)
	}
	if err := h.StopTask(ctx, "nope", id); !errors.Is(err, host.ErrNotFound) {
		t.Fatalf("StopTask on an unknown session = %v", err)
	}
	var stopped bool
	evs, _ := a.Log().Since(0)
	for _, e := range evs {
		stopped = stopped || (e.Kind == agent.EventTask && e.Task.ID == id && e.Task.Status == "stopped")
	}
	if !stopped {
		t.Fatal("no task event says it stopped")
	}
	// Idle again: eviction stops it.
	waitState(t, a, agent.StateIdle)

	// A task that finishes by itself: the agent's own turn, then idle.
	if err := h.Send(ctx, "a", "start a background task"); err != nil {
		t.Fatal(err)
	}
	for len(a.Tasks()) == 0 {
		time.Sleep(time.Millisecond)
	}
	a.FinishTask(a.Tasks()[0].ID, "all done")
	last, _ := a.Log().Since(0)
	var done *agent.Task
	for _, e := range last {
		if e.Kind == agent.EventTask && e.Task.Status == "completed" {
			done = e.Task
		}
	}
	if done == nil || done.Summary != "all done" || last[len(last)-1].Kind != agent.EventTurnEnd {
		t.Fatalf("finished task %+v, last event %s", done, last[len(last)-1].Kind)
	}
	waitState(t, a, agent.StateIdle)
	a.FinishTask("gone", "") // unknown: nothing happens
}

// A Commit whose registry write fails is not taken as done: a retry writes
// it, and a reload finds it.
func TestCommitRetryAfterFailedSave(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "reg")
	reg, err := host.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	open := func(spec host.Spec) (agent.Session, error) { return hosttest.New(spec.ID), nil }
	h, err := host.New(host.Config{Open: open, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	s, err := h.Create(host.Spec{ID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	ev := s.Log().Append(agent.Event{Kind: agent.EventText, Text: "x", Source: &agent.Source{Keeper: "k1", Seq: 7}})
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := h.Commit("c", ev.Seq); err == nil {
		os.Chmod(dir, 0o700)
		t.Skip("the registry dir is writable anyway (root?)")
	}
	os.Chmod(dir, 0o700)
	if err := h.Commit("c", ev.Seq); err != nil {
		t.Fatal(err)
	}
	recs, _ := reg.Load()
	if len(recs) != 1 || recs[0].Spec.Committed == nil || recs[0].Spec.Committed.Seq != 7 {
		t.Fatalf("records %+v", recs)
	}
}

// A delayed commit of an event from an older keeper, after an event of a
// newer keeper was committed, does not move the cursor back; it survives a
// reload.
func TestCommitAcrossKeepersNeverRewinds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "reg")
	reg, err := host.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	open := func(spec host.Spec) (agent.Session, error) { return hosttest.New(spec.ID), nil }
	h, err := host.New(host.Config{Open: open, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	s, err := h.Create(host.Spec{ID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	old := s.Log().Append(agent.Event{Kind: agent.EventText, Text: "a", Source: &agent.Source{Keeper: "k1", Seq: 90}})
	newer := s.Log().Append(agent.Event{Kind: agent.EventText, Text: "b", Source: &agent.Source{Keeper: "k2", Seq: 3}})
	if err := h.Commit("c", newer.Seq); err != nil {
		t.Fatal(err)
	}
	if err := h.Commit("c", old.Seq); err != nil { // the late ACK
		t.Fatal(err)
	}
	recs, _ := reg.Load()
	if len(recs) != 1 || recs[0].Spec.Committed == nil || recs[0].Spec.Committed.Keeper != "k2" || recs[0].Spec.CommittedAt != newer.Seq {
		t.Fatalf("records %+v", recs[0].Spec)
	}
	if got := h.List()[0].Spec.Committed; got == nil || got.Keeper != "k2" {
		t.Fatalf("in memory %+v", got)
	}
}

// An event appended later but carrying an older Source of the same keeper
// (a pending approval announced again) does not move the cursor back.
func TestCommitOlderSourceSameKeeper(t *testing.T) {
	reg, err := host.OpenRegistry(filepath.Join(t.TempDir(), "reg"))
	if err != nil {
		t.Fatal(err)
	}
	open := func(spec host.Spec) (agent.Session, error) { return hosttest.New(spec.ID), nil }
	h, err := host.New(host.Config{Open: open, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	s, err := h.Create(host.Spec{ID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	newer := s.Log().Append(agent.Event{Kind: agent.EventText, Source: &agent.Source{Keeper: "k", Seq: 20}})
	again := s.Log().Append(agent.Event{Kind: agent.EventApproval, Source: &agent.Source{Keeper: "k", Seq: 5}})
	if err := h.Commit("c", newer.Seq); err != nil {
		t.Fatal(err)
	}
	if err := h.Commit("c", again.Seq); err != nil {
		t.Fatal(err)
	}
	recs, _ := reg.Load()
	if c := recs[0].Spec.Committed; c == nil || c.Seq != 20 {
		t.Fatalf("committed %+v", c)
	}
}

func TestCommandsRequireCapability(t *testing.T) {
	h, _ := fakeHost(t, host.Config{})
	s, err := h.Create(host.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, send := h.SendCommand(ctx, s.ID(), host.Command{ID: "x", Text: "hello"})
	_, interrupt := h.InterruptCommand(ctx, s.ID(), "i")
	_, lookup := h.CommandOutcome(ctx, s.ID(), "x")
	for _, err := range []error{send, interrupt, lookup} {
		if !errors.Is(err, agent.ErrUnsupported) {
			t.Fatalf("unsupported: %v", err)
		}
	}
}
