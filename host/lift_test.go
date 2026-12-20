package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// keeperLog is a log-only session whose TakeOver succeeds (agent still runs).
type keeperLog struct{ *logOnly }

func (k keeperLog) Capabilities() Capabilities             { return Capabilities{Keep: true} }
func (k keeperLog) TakeOver(context.Context) (bool, error) { return true, nil }
func (k keeperLog) Detach(context.Context) error           { return nil }

// heldKept makes a session in intervention (turn 1) whose keeper is alive.
func heldKept(t *testing.T, cfg Config) (*Host, *entry) {
	t.Helper()
	cfg.Open = func(s Spec) (Session, error) { return keeperLog{newLogOnly(s.ID)}, nil }
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Shutdown(context.Background()) })
	if _, err := h.Create(Spec{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	e, err := h.entry("a")
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.rec.Turn, e.rec.Intervention = 1, "lost"
	e.mu.Unlock()
	return h, e
}

// The watcher installs a newer turn's intervention right after the lift:
// the lift must not erase it.
func TestLiftKeepsNewerInterventionWrittenMeanwhile(t *testing.T) {
	h, e := heldKept(t, Config{})
	testAfterLift = func() {
		e.mu.Lock()
		e.rec.Turn, e.rec.Intervention = 2, "newer"
		e.mu.Unlock()
	}
	defer func() { testAfterLift = nil }()
	if err := h.Retry(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rec.Turn != 2 || e.rec.Intervention != "newer" {
		t.Fatalf("newer hold lost: turn %d, %q", e.rec.Turn, e.rec.Intervention)
	}
}

// A failed save rolls the hold back only if nothing newer was written.
func TestLiftRollbackLeavesNewerHold(t *testing.T) {
	for _, newer := range []bool{false, true} {
		reg, dir := testReg(t)
		h, e := heldKept(t, Config{Registry: reg})
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		if f, err := os.Create(filepath.Join(dir, "probe")); err == nil {
			f.Close()
			os.Chmod(dir, 0o700)
			t.Skip("registry dir is writable anyway (root?)")
		}
		if newer {
			testAfterLift = func() {
				e.mu.Lock()
				e.rec.Turn, e.rec.Intervention = 2, "newer"
				e.mu.Unlock()
			}
		}
		if err := h.Retry(context.Background(), "a"); err == nil {
			t.Fatal("Retry succeeded with an unwritable registry")
		}
		testAfterLift = nil
		os.Chmod(dir, 0o700)
		e.mu.Lock()
		turn, hold := e.rec.Turn, e.rec.Intervention
		e.mu.Unlock()
		if newer && (turn != 2 || hold != "newer") {
			t.Fatalf("rollback overwrote the newer hold: turn %d, %q", turn, hold)
		}
		if !newer && (turn != 1 || hold != "lost") {
			t.Fatalf("hold not restored: turn %d, %q", turn, hold)
		}
	}
}

type uncertainSend struct {
	*logOnly
	accepted func(string)
}

var errDeliveryUnknown = errors.New("delivery unknown")

func (s uncertainSend) Send(_ context.Context, msg string) error {
	// The provider has failed, but the echo reaches the watcher before rollback.
	defer s.accepted(msg)
	return errDeliveryUnknown
}

func TestRetryAcceptedDespiteStartError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var e *entry
	h, err := New(Config{Open: func(spec Spec) (Session, error) {
		s := newLogOnly(spec.ID)
		return uncertainSend{s, func(msg string) {
			s.Log().Append(Event{Kind: EventAccepted, Text: msg})
			if err := e.waitApplied(ctx, s.Log().Last()); err != nil {
				t.Error(err)
			}
		}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	if _, err := h.Create(Spec{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	e, err = h.entry("a")
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.rec.Turn, e.rec.Intervention, e.rec.Attempts, e.rec.Active = 1, "lost", 3, true
	e.mu.Unlock()
	if err := h.Retry(ctx, "a"); !errors.Is(err, errDeliveryUnknown) {
		t.Fatalf("Retry: %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.rec; r.Turn != 1 || r.Attempts != 1 || r.SelfCheck != "" || r.Intervention != "" || r.Failed != "" || !r.Active {
		t.Fatalf("accepted self-check rolled back: %+v", r)
	}
}

func TestRestorePreservesChangedAttempts(t *testing.T) {
	e := &entry{}
	e.rec.Failed = "lost"
	prev := e.rec
	e.rec.Failed = ""
	staged := e.rec
	e.rec.Attempts++
	e.restoreIfUntouched(prev, staged)
	if e.rec.Attempts != 1 || e.rec.Failed != "" {
		t.Fatalf("changed attempts rolled back: %+v", e.rec)
	}
}
