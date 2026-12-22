package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host/hosttest"
	"github.com/i-am-hero-dev/agents/internal/keptdir"
	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/transport"
)

// The test binary is also the keeper, the fake Pi and the host that a test
// kills.
func TestMain(m *testing.M) {
	switch {
	case len(os.Args) > 2 && os.Args[1] == "--mode" && os.Args[2] == "rpc":
		os.Exit(runFakePi(os.Args[1:]))
	case os.Getenv("AGENTS_TEST_KEEPER") == "1":
		os.Exit(keeper.Main(os.Args[1:], os.Stderr))
	case os.Getenv("AGENTS_TEST_HOST") != "":
		os.Exit(childHost(os.Getenv("AGENTS_TEST_HOST")))
	}
	os.Exit(m.Run())
}

// hostSetup is what the child needs of a Config, which itself is not JSON.
type hostSetup struct {
	ID, WorkDir, SessionDir, Binary, Model, KeeperDir string
	Env                                               []string
}

func (h hostSetup) config() Config {
	exe, _ := os.Executable()
	return Config{
		ID: h.ID, WorkDir: h.WorkDir, SessionDir: h.SessionDir, Binary: h.Binary, Model: h.Model, Env: h.Env,
		Keeper: transport.Keeper{KeeperArgv: []string{exe}, Env: []string{"AGENTS_TEST_KEEPER=1"}, Dir: h.KeeperDir, Linger: 300 * time.Millisecond},
	}
}

// childHost opens a session, sends a message that needs an approval, says so
// and waits to be killed.
func childHost(raw string) int {
	var set hostSetup
	if err := json.Unmarshal([]byte(raw), &set); err != nil {
		return 1
	}
	cfg := set.config()
	s, err := Open(cfg)
	if err != nil {
		return 1
	}
	ch, _ := s.Events(context.Background(), 0)
	if err := s.Send(context.Background(), "tool Bash echo kept >> kept.txt"); err != nil {
		os.Stderr.WriteString(err.Error())
		return 1
	}
	for e := range ch {
		if e.Kind == agent.EventApproval {
			os.Stdout.WriteString("asked\n")
			time.Sleep(time.Minute)
		}
	}
	return 1
}

var sessions int

// config is a new session's, with everything in temporary directories. The
// keeper's socket needs a short path.
func config(t *testing.T, change func(*Config)) Config {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp("", "pi")
	if err != nil {
		t.Fatal(err)
	}
	sessions++
	work := filepath.Join(base, "work")
	conv := filepath.Join(base, "conv")
	for _, d := range []string{work, conv} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := hostSetup{
		ID: fmt.Sprintf("session-%d", sessions), WorkDir: work, SessionDir: conv, Binary: exe, KeeperDir: filepath.Join(base, "k"),
	}.config()
	if change != nil {
		change(&cfg)
	}
	t.Cleanup(func() {
		dirs, _, _ := keptdir.List(cfg.Keeper.Dir)
		for _, d := range dirs { // agents a failed test left
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if c, err := keeper.Attach(ctx, d, 0); err == nil {
				_, _, _ = c.Signal(ctx, "cleanup", keeper.SigKill)
				_ = c.Close()
			}
			cancel()
		}
		_ = os.RemoveAll(base)
	})
	return cfg
}

func open(t *testing.T, cfg Config) *Session {
	t.Helper()
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// until reads events to the first of kind.
func until(t *testing.T, ch <-chan agent.Event, kind agent.EventKind) []agent.Event {
	t.Helper()
	var got []agent.Event
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("the log closed before %s: %s", kind, show(got))
			}
			got = append(got, e)
			if e.Kind == kind {
				return got
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("no %s: %s", kind, show(got))
		}
	}
}

func show(es []agent.Event) string {
	var b strings.Builder
	for _, e := range es {
		b.WriteString(string(e.Kind) + "(" + e.Text + e.Err + ") ")
	}
	return b.String()
}

func follow(t *testing.T, s *Session) <-chan agent.Event {
	t.Helper()
	ch, err := s.Events(testCtx(t), s.Log().Last())
	must(t, err)
	return ch
}

func last(es []agent.Event) agent.Event { return es[len(es)-1] }

func waitState(t *testing.T, s *Session, want agent.State) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); s.State() != want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("state %s, want %s", s.State(), want)
		}
	}
}

func exists(cfg Config, name string) bool {
	_, err := os.Stat(filepath.Join(cfg.WorkDir, name))
	return err == nil
}

// scenarios run on the fake (TestFake) and on the real Pi (TestReal).
func scenarios(t *testing.T, change func(*Config)) {
	t.Run("conformance", func(t *testing.T) {
		hosttest.Run(t, func(t *testing.T) agent.Session { return open(t, config(t, change)) })
	})

	t.Run("denied and replaced", func(t *testing.T) {
		cfg := config(t, change)
		s, ctx := open(t, cfg), testCtx(t)
		ch := follow(t, s)
		must(t, s.Send(ctx, "tool Bash echo x > denied.txt"))
		a := last(until(t, ch, agent.EventApproval)).Approval
		if !strings.Contains(string(a.Input), "denied.txt") || exists(cfg, "denied.txt") {
			t.Fatalf("approval %+v", a)
		}
		must(t, s.Approve(ctx, a.ID, agent.Decision{Message: "use the other file"}))
		var output string
		for _, e := range until(t, ch, agent.EventTurnEnd) {
			if e.Kind == agent.EventToolResult {
				output = e.Tool.Output
			}
		}
		if exists(cfg, "denied.txt") || !strings.Contains(output, "use the other file") {
			t.Fatalf("after a deny: ran %v, the agent was told %q", exists(cfg, "denied.txt"), output)
		}
		must(t, s.Send(ctx, "tool Bash echo x > asked.txt"))
		a = last(until(t, ch, agent.EventApproval)).Approval
		must(t, s.Approve(ctx, a.ID, agent.Decision{Allow: true, Input: json.RawMessage(`{"command":"echo x > replaced.txt"}`)}))
		until(t, ch, agent.EventTurnEnd)
		if exists(cfg, "asked.txt") || !exists(cfg, "replaced.txt") {
			t.Fatal("the replaced input was not used")
		}
	})

	t.Run("unasked and no approvals", func(t *testing.T) {
		for _, free := range []func(*Config){
			func(c *Config) { c.Unasked = []string{"read", "bash"} },
			func(c *Config) { c.NoApprovals = true },
		} {
			cfg := config(t, change)
			free(&cfg)
			s := open(t, cfg)
			ch := follow(t, s)
			must(t, s.Send(testCtx(t), "tool Bash echo x > free.txt"))
			for _, e := range until(t, ch, agent.EventTurnEnd) {
				if e.Kind == agent.EventApproval {
					t.Fatal("asked")
				}
			}
			if !exists(cfg, "free.txt") {
				t.Fatal("the tool did not run")
			}
		}
	})

	t.Run("interrupt", func(t *testing.T) {
		cfg := config(t, change)
		s, ctx := open(t, cfg), testCtx(t)
		ch := follow(t, s)
		must(t, s.Interrupt(ctx)) // nothing runs
		must(t, s.Send(ctx, "slow one"))
		must(t, s.Send(ctx, "never read")) // queued behind it
		must(t, s.Interrupt(ctx))
		if e := last(until(t, ch, agent.EventTurnEnd)); !e.Turn.IsError {
			t.Fatalf("turn end %+v", e.Turn)
		}
		waitState(t, s, agent.StateLive)

		// While an approval waits: Pi's abort needs the dialog closed.
		must(t, s.Send(ctx, "tool Bash echo x > interrupted.txt"))
		id := last(until(t, ch, agent.EventApproval)).Approval.ID
		must(t, s.Interrupt(ctx))
		evs := until(t, ch, agent.EventTurnEnd)
		if evs[0].Kind != agent.EventApprovalDone || evs[0].Approval.Outcome != "cancelled" || exists(cfg, "interrupted.txt") {
			t.Fatalf("after the interrupt: %s", show(evs))
		}
		if err := s.Approve(ctx, id, agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
			t.Fatalf("late approve: %v", err)
		}
		must(t, s.Send(ctx, "after it"))
		for _, e := range until(t, ch, agent.EventTurnEnd) {
			if e.Kind == agent.EventAccepted && e.Text != "after it" {
				t.Fatalf("a dropped message came back: %q", e.Text)
			}
		}
	})

	t.Run("steer", func(t *testing.T) {
		s, ctx := open(t, config(t, change)), testCtx(t)
		ch := follow(t, s)
		must(t, s.Send(ctx, "tool Bash true"))
		id := last(until(t, ch, agent.EventApproval)).Approval.ID
		must(t, s.Send(ctx, "and this"))
		must(t, s.Approve(ctx, id, agent.Decision{Allow: true}))
		steered := false
		for _, e := range until(t, ch, agent.EventTurnEnd) {
			steered = steered || e.Kind == agent.EventAccepted && e.Steer && e.Text == "and this"
		}
		if !steered {
			t.Fatal("the message did not join the turn")
		}
	})

	t.Run("model and cost", func(t *testing.T) {
		s, ctx := open(t, config(t, change)), testCtx(t)
		ch := follow(t, s)
		must(t, s.Send(ctx, "hello"))
		one := last(until(t, ch, agent.EventTurnEnd)).Turn
		if one.CostUSD <= 0 || one.InputTokens == 0 || one.Text == "" || one.IsError || s.SpentUSD() != one.CostUSD {
			t.Fatalf("turn %+v, spent %v", one, s.SpentUSD())
		}
		if err := s.SetModel(ctx, "fake/none"); err == nil {
			t.Fatal("an unknown model was taken")
		}
		must(t, s.SetModel(ctx, "fake/two"))
		must(t, s.Send(ctx, "hello"))
		if m := last(until(t, ch, agent.EventTurnEnd)).Turn.Model; m != "two" {
			t.Fatalf("model %q", m)
		}
		must(t, s.Stop(ctx)) // a restart keeps it
		must(t, s.Send(ctx, "hello"))
		if m := last(until(t, ch, agent.EventTurnEnd)).Turn.Model; m != "two" {
			t.Fatalf("model after a restart %q", m)
		}
	})

	t.Run("the host is killed during an approval", func(t *testing.T) {
		cfg := config(t, change)
		raw, err := json.Marshal(hostSetup{cfg.ID, cfg.WorkDir, cfg.SessionDir, cfg.Binary, cfg.Model, cfg.Keeper.Dir, cfg.Env})
		must(t, err)
		host := exec.Command(cfg.Keeper.KeeperArgv[0])
		host.Env = append(os.Environ(), "AGENTS_TEST_HOST="+string(raw))
		out, err := host.StdoutPipe()
		must(t, err)
		host.Stderr = os.Stderr
		must(t, host.Start())
		buf := make([]byte, 6)
		if _, err := out.Read(buf); err != nil || string(buf) != "asked\n" {
			t.Fatalf("the first host: %q %v", buf, err)
		}
		must(t, host.Process.Kill())
		_ = host.Wait()

		cfg.Existing = true
		s, ctx := open(t, cfg), testCtx(t)
		ch := follow(t, s)
		if ok, err := s.TakeOver(ctx); !ok || err != nil {
			t.Fatalf("take over: %v %v", ok, err)
		}
		if s.State() != agent.StateBusy || len(s.Pending()) != 1 {
			t.Fatalf("state %s, pending %+v", s.State(), s.Pending())
		}
		a := last(until(t, ch, agent.EventApproval))
		if a.Source == nil || a.Approval.ID != s.Pending()[0].ID || exists(cfg, "kept.txt") {
			t.Fatalf("approval %+v", a)
		}
		must(t, s.Approve(ctx, a.Approval.ID, agent.Decision{Allow: true}))
		until(t, ch, agent.EventTurnEnd)
		if err := s.Approve(ctx, a.Approval.ID, agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
			t.Fatalf("the same approval again: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(cfg.WorkDir, "kept.txt")); err != nil || string(b) != "kept\n" {
			t.Fatalf("the approved tool did not run exactly once: %q %v", b, err)
		}
		must(t, s.Stop(ctx)) // and the conversation resumes in a new process
		must(t, s.Send(ctx, "again"))
		if !last(until(t, ch, agent.EventStarted)).Resumed {
			t.Fatal("not resumed")
		}
		until(t, ch, agent.EventTurnEnd)
	})

	t.Run("a missing conversation", func(t *testing.T) {
		cfg := config(t, change)
		cfg.Existing = true
		s := open(t, cfg)
		if err := s.Send(testCtx(t), "hello"); !errors.Is(err, ErrNoConversation) || s.State() != agent.StateFailed {
			t.Fatalf("send: %v, state %s", err, s.State())
		}
	})
}

func TestFake(t *testing.T) { scenarios(t, nil) }
