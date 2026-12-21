package client

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/internal/fakeapi"
)

// These tests run the real claude against the fake API and read what the CLI
// sent to the model.

const configuredPrompt = "CONFIGURED-PROMPT"

func goalV(v int64, text string) agent.Goal { return agent.Goal{Version: v, Text: text} }

func byPrompt(v int64) agent.GoalApplied {
	return agent.GoalApplied{Version: v, Method: agent.GoalBySystemPrompt}
}

func byGuidance(v int64) agent.GoalApplied {
	return agent.GoalApplied{Version: v, Method: agent.GoalByGuidance}
}

type goalRig struct {
	t    *testing.T
	env  []string
	mu   sync.Mutex
	reqs []fakeapi.Request
}

func newGoalRig(t *testing.T) *goalRig {
	r := &goalRig{t: t}
	r.env = fakeClaude(t, func(q fakeapi.Request) fakeapi.Reply {
		r.mu.Lock()
		r.reqs = append(r.reqs, q)
		r.mu.Unlock()
		if strings.Contains(q.Last().Text, "run the tool") && !hasToolResult(q) {
			return fakeapi.Tool("Bash", map[string]any{"command": "touch made-by-the-test", "description": "test"})
		}
		return fakeapi.Text("OK")
	})
	out, err := exec.Command("claude", "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("claude %s", strings.TrimSpace(string(out)))
	return r
}

func (r *goalRig) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *goalRig) last() fakeapi.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[len(r.reqs)-1]
}

func (r *goalRig) query(s *Session, text string) fakeapi.Request {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := s.Query(ctx, text, nil); err != nil {
		r.t.Fatal(err)
	}
	return r.last()
}

func (r *goalRig) set(s *Session, g agent.Goal) {
	r.t.Helper()
	if err := s.SetGoal(context.Background(), g); err != nil {
		r.t.Fatal(err)
	}
}

func wantApplied(t *testing.T, s *Session, want agent.GoalApplied) {
	t.Helper()
	if st := s.Goal(); st.Applied != want {
		t.Fatalf("goal %+v, want applied %+v", st, want)
	}
}

// S1: the goal is in the system prompt, next to the configured one, at the
// start and after a stop and --resume; a goal set in between is the one the
// resumed agent has.
func TestGoal_SurvivesResume(t *testing.T) {
	r := newGoalRig(t)
	s, events := sessionWithEnv(t, SessionConfig{
		Config: Config{SystemPrompt: configuredPrompt, ExtraArgs: []string{"--append-system-prompt", "EXTRA-RULE"}},
		Goal:   &agent.GoalState{Desired: goalV(1, "GOAL-ONE")},
	}, r.env)
	check := func(q fakeapi.Request, want, not string) {
		t.Helper()
		for _, w := range []string{configuredPrompt, "EXTRA-RULE", want} {
			if w != "" && !strings.Contains(q.System, w) {
				t.Fatalf("no %s in the system prompt: %s", w, q.System)
			}
		}
		if not != "" && strings.Contains(q.System, not) {
			t.Fatalf("%s is still in the system prompt", not)
		}
	}
	check(r.query(s, "hello"), "GOAL-ONE", "")
	wantApplied(t, s, byPrompt(1))

	stop := func() {
		t.Helper()
		if err := s.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	check(r.query(s, "again"), "GOAL-ONE", "")
	wantApplied(t, s, byPrompt(1))

	stop()
	r.set(s, goalV(2, "GOAL-TWO"))
	wantApplied(t, s, byPrompt(1))
	check(r.query(s, "again"), "GOAL-TWO", "GOAL-ONE")
	wantApplied(t, s, byPrompt(2))

	stop()
	r.set(s, goalV(3, "")) // withdrawn
	check(r.query(s, "again"), "", "GOAL-")
	wantApplied(t, s, byPrompt(3))

	resumed := 0
	for _, e := range events() {
		if e.Kind == EventStarted && e.Resumed {
			resumed++
		}
	}
	if resumed != 3 {
		t.Fatalf("%d resumed starts, want 3", resumed)
	}
}

// A conversation that began without a goal has its system prompt recorded by
// the CLI; a first goal still reaches it at the next launch.
func TestGoal_FirstGoalOnResume(t *testing.T) {
	r := newGoalRig(t)
	s, _ := sessionWithEnv(t, SessionConfig{Config: Config{SystemPrompt: configuredPrompt}, Goal: &agent.GoalState{}}, r.env)
	r.query(s, "hello")
	wantApplied(t, s, agent.GoalApplied{})
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.set(s, goalV(1, "GOAL-ONE"))
	if q := r.query(s, "again"); !strings.Contains(q.System, "GOAL-ONE") || !strings.Contains(q.System, configuredPrompt) {
		t.Fatalf("system prompt: %s", q.System)
	}
	wantApplied(t, s, byPrompt(1))
}

// S2: SetGoal on an idle session makes no request, whether its process runs
// or not; the newest goal comes with the next message, and in the system
// prompt from the next launch on.
func TestGoal_IdleStartsNoTurn(t *testing.T) {
	r := newGoalRig(t)
	s, events := sessionWithEnv(t, SessionConfig{Goal: &agent.GoalState{}}, r.env)
	r.set(s, goalV(1, "GOAL-ONE"))
	time.Sleep(300 * time.Millisecond)
	if s.Running() || r.count() != 0 {
		t.Fatal("SetGoal started the agent")
	}
	r.query(s, "hello")

	n, evs := r.count(), len(events())
	r.set(s, goalV(2, "GOAL-TWO"))
	r.set(s, goalV(3, "GOAL-THREE"))
	time.Sleep(time.Second)
	if s.Active() || r.count() != n || len(events()) != evs {
		t.Fatalf("SetGoal on an idle session: active=%v, %d requests, %d events", s.Active(), r.count()-n, len(events())-evs)
	}
	wantApplied(t, s, byPrompt(1))

	q := r.query(s, "next")
	if !q.Has("GOAL-THREE") || q.Has("GOAL-TWO") {
		t.Fatalf("want only the newest goal: %+v", q.Messages)
	}
	wantApplied(t, s, byGuidance(3))

	r.set(s, goalV(4, "GOAL-FOUR"))
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if q := r.query(s, "after the launch"); !strings.Contains(q.System, "GOAL-FOUR") || q.Has("GOAL-FOUR") {
		t.Fatal("the goal is not (only) in the system prompt after the launch")
	}
	wantApplied(t, s, byPrompt(4))
}

// A goal set while a turn waits for an approval is not given to that turn,
// not even with a message folded into it; the next turn has it.
func TestGoal_WaitsForTheTurn(t *testing.T) {
	r := newGoalRig(t)
	asked, answer := make(chan struct{}), make(chan struct{})
	s, _ := sessionWithEnv(t, SessionConfig{
		Goal: &agent.GoalState{Desired: goalV(1, "GOAL-ONE")},
		Config: Config{CanUseTool: func(context.Context, string, json.RawMessage, PermissionContext) (PermissionResult, error) {
			close(asked)
			<-answer
			return Allow(), nil
		}},
	}, r.env)
	done := make(chan error, 1)
	go func() {
		_, err := s.Query(context.Background(), "run the tool", nil)
		done <- err
	}()
	select {
	case <-asked:
	case <-time.After(20 * time.Second):
		t.Fatal("no approval asked")
	}
	r.set(s, goalV(2, "GOAL-TWO"))
	if err := s.Send(context.Background(), "a steering message"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	wantApplied(t, s, byPrompt(1))
	close(answer)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if q := r.last(); !q.Has("a steering message") || q.Has("GOAL-TWO") {
		t.Fatal("the running turn got the new goal, or the message was not folded into it")
	}
	wantApplied(t, s, byPrompt(1))
	if q := r.query(s, "next"); !q.Has("GOAL-TWO") {
		t.Fatal("the next turn has no new goal")
	}
	wantApplied(t, s, byGuidance(2))
}

// A compaction may drop guidance from the conversation: it no longer counts
// as applied and comes again with the next message. The largest goal arrives
// whole.
func TestGoal_AgainAfterCompact(t *testing.T) {
	r := newGoalRig(t)
	s, _ := sessionWithEnv(t, SessionConfig{Goal: &agent.GoalState{Desired: goalV(1, "GOAL-ONE")}}, r.env)
	r.query(s, "hello")
	big := "GOAL-BIG " + strings.Repeat("x", agent.MaxGoalBytes-len("GOAL-BIG  BIG-END")) + " BIG-END"
	r.set(s, goalV(2, big))
	if q := r.query(s, "next"); !q.Has(big) {
		t.Fatal("the goal did not arrive whole")
	}
	wantApplied(t, s, byGuidance(2))
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantApplied(t, s, byPrompt(1))
	if q := r.query(s, "after the compaction"); !q.Has(big) {
		t.Fatal("the goal did not come again")
	}
	wantApplied(t, s, byGuidance(2))
}

// A later host learns from the keeper's journal which goal the running agent
// has, with no help from what the earlier host saved.
func TestGoal_KeeperTakeOver(t *testing.T) {
	r := newGoalRig(t)
	k := keptBase(t)
	wd, id := t.TempDir(), NewSessionID()
	var log keptLog
	open := func(st agent.GoalState) *Session {
		kc := k
		s, err := OpenSession(SessionConfig{
			Config: Config{Model: "haiku", WorkDir: wd, Env: r.env, OnEvent: log.add},
			ID:     id, Keeper: &kc, Goal: &st,
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	takeOver := func(st agent.GoalState) *Session {
		t.Helper()
		s := open(st)
		if ok, err := s.TakeOver(context.Background()); !ok || err != nil {
			t.Fatalf("take over: %v %v", ok, err)
		}
		return s
	}
	detach := func(s *Session) {
		t.Helper()
		if err := s.Detach(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	s := open(agent.GoalState{Desired: goalV(1, "GOAL-ONE")})
	r.query(s, "hello")
	wantApplied(t, s, byPrompt(1))
	detach(s)

	s = takeOver(agent.GoalState{Desired: goalV(2, "GOAL-TWO")})
	wantApplied(t, s, byPrompt(1))
	if q := r.query(s, "next"); !q.Has("GOAL-TWO") {
		t.Fatal("the agent taken over did not get the new goal")
	}
	wantApplied(t, s, byGuidance(2))
	detach(s)

	s = takeOver(agent.GoalState{Desired: goalV(2, "GOAL-TWO")})
	defer s.Close()
	wantApplied(t, s, byGuidance(2))
	for _, e := range log.all() {
		if e.Kind == EventGoal && (e.Seq == 0 || e.Keeper == "") {
			t.Fatalf("a goal event without its journal line: %+v", e)
		}
	}
}

func TestSetGoal_Refused(t *testing.T) {
	s, err := OpenSession(SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoal(context.Background(), goalV(1, "x")); !errors.Is(err, agent.ErrUnsupported) || s.Goal() != (agent.GoalState{}) {
		t.Fatalf("without SessionConfig.Goal: %v", err)
	}
	if _, err := OpenSession(SessionConfig{Goal: &agent.GoalState{Desired: agent.Goal{Text: "no version"}}}); !errors.Is(err, agent.ErrInvalidGoal) {
		t.Fatalf("an invalid first goal: %v", err)
	}
	s, err = OpenSession(SessionConfig{Goal: &agent.GoalState{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.SetGoal(ctx, goalV(1, "x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled call: %v", err)
	}
}

func TestWithGoal_ExtraArgs(t *testing.T) {
	extra := []string{"--foo", "--append-system-prompt=first", "--append-system-prompt", "last"}
	got := withGoal(Config{ExtraArgs: extra}, goalV(1, "GOAL"))
	if n := len(got.ExtraArgs); n != 5 || got.ExtraArgs[0] != "--foo" || !strings.HasPrefix(got.ExtraArgs[2], "last\n\n# Session goal") {
		t.Fatalf("args %q", got.ExtraArgs)
	}
	if got := withGoal(Config{ExtraArgs: extra}, agent.Goal{}); len(got.ExtraArgs) != len(extra) {
		t.Fatalf("no goal changed the args: %q", got.ExtraArgs)
	}
	if s := goalGuidance(agent.Goal{Version: 2}); !strings.Contains(s, "withdrawn") {
		t.Fatal(s)
	}
}
