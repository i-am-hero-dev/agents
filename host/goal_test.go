package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host/hosttest"
)

// noGoals is a provider that takes no goal.
type noGoals struct{ Session }

func (n noGoals) Capabilities() Capabilities {
	c := n.Session.Capabilities()
	c.GoalAtLaunch, c.GoalLive = false, false
	return c
}

func TestSetGoalUnsupported(t *testing.T) {
	h, err := New(Config{Open: func(s Spec) (Session, error) { return noGoals{hosttest.New(s.ID)}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	if _, err := h.Create(Spec{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := h.SetGoal(context.Background(), "a", agent.Goal{Version: 1}); !errors.Is(err, agent.ErrUnsupported) {
		t.Fatalf("SetGoal = %v", err)
	}
	if err := h.SetGoal(context.Background(), "none", agent.Goal{Version: 1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetGoal(unknown) = %v", err)
	}
	// A session that must have a goal is not created without one.
	_, err = h.Create(Spec{ID: "b", Goal: &agent.GoalState{Desired: agent.Goal{Version: 1, Text: "x"}}})
	if !errors.Is(err, agent.ErrUnsupported) || len(h.List()) != 1 {
		t.Fatalf("Create with a goal = %v, %d sessions", err, len(h.List()))
	}
}

// The goal is on disk when SetGoal returns, and a host that starts from the
// registry gives it to the session even if the Opener does not pass it on.
func TestSetGoalSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "reg")
	reg, err := OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Registry: reg, Open: func(s Spec) (Session, error) { return hosttest.New(s.ID), nil }}
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Create(Spec{ID: "a", Goal: &agent.GoalState{Desired: agent.Goal{Version: 1, Text: "one"}}}); err != nil {
		t.Fatal(err)
	}
	two := agent.Goal{Version: 2, Text: "two"}
	if err := h.SetGoal(ctx, "a", two); err != nil {
		t.Fatal(err)
	}
	if err := h.SetGoal(ctx, "a", agent.Goal{Version: 1}); !errors.Is(err, agent.ErrStaleGoal) {
		t.Fatalf("an older goal: %v", err)
	}
	recs, errs := reg.Load()
	if len(errs) > 0 || len(recs) != 1 || recs[0].Spec.Goal == nil || recs[0].Spec.Goal.Desired != two {
		t.Fatalf("record %+v %v", recs, errs)
	}
	if g := h.List()[0].Spec.Goal; g == nil || !g.Pending() {
		t.Fatalf("Info goal %+v", g)
	}

	// A failed save fails SetGoal; the same call is the retry.
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	three := agent.Goal{Version: 3, Text: "three"}
	if err := h.SetGoal(ctx, "a", three); err == nil {
		t.Fatal("SetGoal succeeded without saving")
	}
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	if err := h.SetGoal(ctx, "a", three); err != nil {
		t.Fatal(err)
	}
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	h2, err := New(cfg)
	if err != nil || len(h2.LoadErrors()) > 0 {
		t.Fatal(err, h2.LoadErrors())
	}
	s, _ := h2.Get("a")
	if g := s.(agent.Goals).Goal(); g.Desired != three || !g.Pending() {
		t.Fatalf("after the restart: %+v", g)
	}
	if err := h2.Send(ctx, "a", "go"); err != nil {
		t.Fatal(err)
	}
	if g := h2.List()[0].Spec.Goal; g.Applied != (agent.GoalApplied{Version: 3, Method: agent.GoalBySystemPrompt}) {
		t.Fatalf("applied %+v", g)
	}
	if err := h2.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	// The provider changed to one without goals: reported, not fatal, and
	// the goal stays in the record.
	cfg.Open = func(s Spec) (Session, error) { return noGoals{hosttest.New(s.ID)}, nil }
	h3, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Shutdown(ctx)
	if errs := h3.LoadErrors(); len(errs) != 1 || !errors.Is(errs[0], agent.ErrUnsupported) {
		t.Fatalf("load errors %v", errs)
	}
	if g := h3.List()[0].Spec.Goal; g == nil || g.Desired != three {
		t.Fatalf("the goal was dropped: %+v", g)
	}
}
