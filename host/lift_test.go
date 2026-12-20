package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"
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
