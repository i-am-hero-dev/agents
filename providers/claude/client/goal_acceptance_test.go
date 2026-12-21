package client

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
	"github.com/i-am-hero-dev/agents/transport"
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

// blockRejected is a caller's own hook that blocks a message with "rejectme".
func blockRejected() map[string][]HookMatcher {
	return map[string][]HookMatcher{"UserPromptSubmit": {{Callbacks: []HookCallback{
		func(_ context.Context, in json.RawMessage, _ string) (json.RawMessage, error) {
			if strings.Contains(string(in), "rejectme") {
				return json.RawMessage(`{"decision":"block","reason":"not this one"}`), nil
			}
			return json.RawMessage(`{}`), nil
		},
	}}}}
}

// Guidance that came with a message another hook blocked never reached the
// agent: the goal stays pending, reports nothing, and comes with the next
// message that is allowed. The same behind a keeper, where a later host reads
// it from the journal.
func TestGoal_BlockedMessage(t *testing.T) {
	for _, kept := range []bool{false, true} {
		t.Run(map[bool]string{false: "own process", true: "keeper"}[kept], func(t *testing.T) {
			r := newGoalRig(t)
			var log keptLog
			cfg := SessionConfig{
				Config: Config{Model: "haiku", WorkDir: t.TempDir(), Env: r.env, OnEvent: log.add, Hooks: blockRejected()},
				ID:     NewSessionID(), Goal: &agent.GoalState{},
			}
			if kept {
				k := keptBase(t)
				cfg.Keeper = &k
			}
			open := func(st agent.GoalState) *Session {
				t.Helper()
				cfg.Goal = &st
				s, err := OpenSession(cfg)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := open(agent.GoalState{})
			defer func() { _ = s.Close() }()
			r.query(s, "hello")
			r.set(s, goalV(1, "GOAL-ONE"))
			n := r.count()
			if err := s.Send(context.Background(), "rejectme"); err != nil {
				t.Fatal(err)
			}
			time.Sleep(1500 * time.Millisecond)
			if r.count() != n {
				t.Fatal("the message was not blocked")
			}
			wantApplied(t, s, agent.GoalApplied{})
			if kept {
				if err := s.Detach(context.Background()); err != nil {
					t.Fatal(err)
				}
				s = open(agent.GoalState{Desired: goalV(1, "GOAL-ONE")})
				if ok, err := s.TakeOver(context.Background()); !ok || err != nil {
					t.Fatalf("take over: %v %v", ok, err)
				}
				wantApplied(t, s, agent.GoalApplied{})
			}
			// Send, not Query: Query waits for the echo of every message
			// before its own, and a blocked one has none.
			if err := s.Send(context.Background(), "after"); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(20 * time.Second); s.Goal().Pending() && time.Now().Before(end); {
				time.Sleep(20 * time.Millisecond)
			}
			if q := r.last(); !q.Has("after") || !q.Has("GOAL-ONE") {
				t.Fatal("the next allowed message came without the goal")
			}
			wantApplied(t, s, byGuidance(1))
			goals := 0
			for _, e := range log.all() {
				if e.Kind == EventGoal {
					goals++
				}
			}
			if goals != 1 {
				t.Fatalf("%d goal events, want 1", goals)
			}
		})
	}
}

// A process that ends before it answers initialize never had the goal of its
// launch flags; the next launch gives it.
func TestGoal_FailedLaunch(t *testing.T) {
	for _, kept := range []bool{false, true} {
		t.Run(map[bool]string{false: "own process", true: "keeper"}[kept], func(t *testing.T) {
			r := newGoalRig(t)
			var log keptLog
			first := filepath.Join(t.TempDir(), "first")
			cfg := SessionConfig{
				Config: Config{
					Model: "haiku", WorkDir: t.TempDir(), Env: r.env, OnEvent: log.add,
					Binary: scriptClient(t, "if [ ! -e '"+first+"' ]; then : > '"+first+"'; read line; exit 1; fi\nexec claude \"$@\"\n"),
				},
				ID: NewSessionID(), Goal: &agent.GoalState{Desired: goalV(1, "GOAL-ONE")},
			}
			if kept {
				k := keptBase(t)
				cfg.Transport = transport.Local{Binary: cfg.Binary}
				cfg.Keeper = &k
			}
			s, err := OpenSession(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Send(context.Background(), "hello"); err == nil {
				t.Fatal("the launch did not fail")
			}
			wantApplied(t, s, agent.GoalApplied{})
			for _, e := range log.all() {
				if e.Kind == EventGoal {
					t.Fatalf("a goal event from a process that never started: %+v", e.Goal)
				}
			}
			if q := r.query(s, "again"); !strings.Contains(q.System, "GOAL-ONE") {
				t.Fatal("the next launch came without the goal")
			}
			wantApplied(t, s, byPrompt(1))
		})
	}
}

// What proves that an offered goal arrived, line by line.
func TestGoalOffer(t *testing.T) {
	echo := func(text string) string {
		return `{"type":"user","isReplay":true,"message":{"role":"user","content":"` + text + `"}}`
	}
	const (
		answer    = `{"type":"assistant","message":{"model":"m","content":[]}}`
		synthetic = `{"type":"assistant","message":{"model":"<synthetic>","content":[]}}`
		subagent  = `{"type":"assistant","parent_tool_use_id":"t1","message":{"model":"m","content":[]}}`
		result    = `{"type":"result"}`
		compact   = `{"type":"system","subtype":"compact_boundary"}`
	)
	for name, tc := range map[string]struct {
		lines []string
		want  int64
	}{
		"answered":                 {[]string{echo("hi"), answer}, 2},
		"no echo":                  {[]string{answer}, 0},
		"echo of another message":  {[]string{echo("/compact"), answer}, 0},
		"API error":                {[]string{echo("hi"), synthetic, result, answer}, 0},
		"only a sub-agent spoke":   {[]string{echo("hi"), subagent}, 0},
		"interrupted":              {[]string{echo("hi"), result, answer}, 0},
		"compacted before":         {[]string{echo("hi"), compact, answer}, 0},
		"synthetic then the model": {[]string{echo("hi"), synthetic, answer}, 2},
	} {
		c := &Client{cfg: Config{goal: &goalKeeper{}}}
		c.goalNote(goalLiveNote+"2:"+promptKey("hi"), "")
		for _, l := range tc.lines {
			c.goalLine(claudecli.ParseStreamLine([]byte(l)))
		}
		if got := c.cfg.goal.get().Applied.Version; got != tc.want {
			t.Errorf("%s: applied %d, want %d", name, got, tc.want)
		}
	}

	response := func(id, subtype string) []byte {
		return []byte(`{"type":"control_response","response":{"subtype":"` + subtype + `","request_id":"` + id + `"}}`)
	}
	c := &Client{cfg: Config{goal: &goalKeeper{}}}
	if c.goalStarted(response("req-1", "success")) != nil {
		t.Error("a goal without an offer")
	}
	c.goalNote(goalLaunchNote+"3", "req-1")
	if c.goalStarted([]byte("{")) != nil || c.goalStarted(response("req-2", "success")) != nil {
		t.Error("another request's answer started the goal")
	}
	if a := c.goalStarted(response("req-1", "success")); a == nil || *a != byPrompt(3) {
		t.Errorf("applied %+v", a)
	}
	c.goalNote(goalLaunchNote+"4", "req-5")
	if c.goalStarted(response("req-5", "error")) != nil || c.goalStarted(response("req-5", "success")) != nil {
		t.Error("a refused initialize started the goal")
	}
	if (&Client{}).goalStarted(nil) != nil {
		t.Error("a client without goals")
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
