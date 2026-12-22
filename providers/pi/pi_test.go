package pi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/host/hosttest"
	"github.com/i-am-hero-dev/agents/internal/keptdir"
	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/transport"
)

func TestOpenRefuses(t *testing.T) {
	good := func() Config {
		return Config{ID: "a-1", WorkDir: "/w", Keeper: transport.Keeper{KeeperArgv: []string{"k"}, Dir: "/k"}}
	}
	if _, err := Open(good()); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"id":        func(c *Config) { c.ID = "../a" },
		"no id":     func(c *Config) { c.ID = "" },
		"workdir":   func(c *Config) { c.WorkDir = "w" },
		"keeper":    func(c *Config) { c.Keeper.KeeperArgv = nil },
		"dir":       func(c *Config) { c.Keeper.Dir = "k" },
		"transport": func(c *Config) { c.Keeper.Inner = transport.Local{} },
		"model":     func(c *Config) { c.Model = "opus" },
	} {
		cfg := good()
		change(&cfg)
		if _, err := Open(cfg); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}

func TestConvert(t *testing.T) {
	for name, p := range map[string]agent.Part{
		"file": {File: "a.txt"}, "two": {Text: "a", File: "b"}, "none": {},
		"not an image": {Image: &agent.Image{Data: []byte("text")}},
		"another type": {Image: &agent.Image{Data: hosttest.PNG, MediaType: "image/gif"}},
		"too big":      {Image: &agent.Image{Data: append(append([]byte{}, hosttest.PNG...), make([]byte, maxImage)...)}},
	} {
		if _, _, err := convert([]agent.Part{{Text: "x"}, p}); !errors.Is(err, agent.ErrInvalidInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
	text, images, err := convert([]agent.Part{{Text: "a"}, {Image: &agent.Image{Data: hosttest.PNG}}, {Text: "b"}})
	if err != nil || text != "a\nb" || len(images) != 1 || images[0].MimeType != "image/png" {
		t.Fatalf("%q %v %v", text, images, err)
	}
}

// Sources of a session's events; each may appear once.
func unique(t *testing.T, seen map[agent.Source]agent.EventKind, es []agent.Event) {
	t.Helper()
	for _, e := range es {
		if e.Source == nil {
			continue
		}
		if k, dup := seen[*e.Source]; dup {
			t.Fatalf("%s at %+v was emitted before as %s", e.Kind, *e.Source, k)
		}
		seen[*e.Source] = e.Kind
	}
}

func all(t *testing.T, s *Session) []agent.Event {
	t.Helper()
	es, err := s.Log().Since(0)
	must(t, err)
	return es
}

// A later host gets what follows the commit, and nothing of it twice; the
// cost of a turn is counted once. When agent and keeper are gone, the rest
// comes from the journal file.
func TestTakeOverAfterCommit(t *testing.T) {
	cfg, ctx := config(t, nil), testCtx(t)
	cfg.Commits = true
	s := open(t, cfg)
	ch := follow(t, s)
	must(t, s.Send(ctx, "one"))
	first := last(until(t, ch, agent.EventTurnEnd))
	must(t, s.Send(ctx, "two"))
	second := last(until(t, ch, agent.EventTurnEnd))
	spent, counted := s.SpentMark()
	must(t, s.Detach(ctx))
	if e := last(until(t, ch, agent.EventExited)); !e.Detached {
		t.Fatalf("exit %+v", e)
	}

	cfg.Existing, cfg.Committed, cfg.Counted = true, first.Source, counted
	s = open(t, cfg)
	if ok, err := s.TakeOver(ctx); !ok || err != nil {
		t.Fatalf("take over: %v %v", ok, err)
	}
	if ok, err := s.TakeOver(ctx); !ok || err != nil { // already attached
		t.Fatalf("second take over: %v %v", ok, err)
	}
	seen := map[agent.Source]agent.EventKind{}
	es := all(t, s)
	unique(t, seen, es)
	for at := range seen {
		if at.Seq < first.Source.Seq {
			t.Fatalf("a committed event was emitted again: %+v", at)
		}
	}
	if seen[*second.Source] != agent.EventTurnEnd || s.SpentUSD() != 0 || spent == 0 {
		t.Fatalf("the uncommitted turn: %s; spent again %v", show(es), s.SpentUSD())
	}
	must(t, s.Detach(ctx))

	// The agent ends and its keeper lingers out while no host is there.
	dir := filepath.Join(cfg.Keeper.Dir, "1")
	k, err := keeper.Attach(ctx, dir, 0)
	must(t, err)
	_, _, err = k.EOF(ctx, "end")
	must(t, err)
	_ = k.Close()
	for {
		if _, err := transport.Reattach(ctx, dir, 1<<60); keptdir.Gone(err) {
			break
		}
		must(t, ctx.Err())
		time.Sleep(20 * time.Millisecond)
	}
	s = open(t, cfg)
	if ok, err := s.TakeOver(ctx); ok || err != nil {
		t.Fatalf("take over of an ended agent: %v %v", ok, err)
	}
	seen = map[agent.Source]agent.EventKind{}
	unique(t, seen, all(t, s))
	if seen[*second.Source] != agent.EventTurnEnd || s.State() != agent.StateIdle {
		t.Fatalf("from the journal file: %s", show(all(t, s)))
	}
	ch = follow(t, s)
	must(t, s.Send(ctx, "three")) // a new process, the same conversation
	if e := until(t, ch, agent.EventTurnEnd)[0]; e.Kind != agent.EventStarted || !e.Resumed {
		t.Fatalf("first event %+v", e)
	}
}

// Another controller takes the keeper: the agent runs on, so the session
// attaches again and starts no second one.
func TestConnectionLost(t *testing.T) {
	cfg, ctx := config(t, nil), testCtx(t)
	s := open(t, cfg)
	ch := follow(t, s)
	must(t, s.Send(ctx, "tool Bash echo x > lost.txt"))
	id := last(until(t, ch, agent.EventApproval)).Approval.ID
	k, err := keeper.Attach(ctx, filepath.Join(cfg.Keeper.Dir, "1"), 0)
	must(t, err)
	_ = k.Close()
	if e := last(until(t, ch, agent.EventExited)); !e.Detached || e.Err == "" {
		t.Fatalf("exit %+v", e)
	}
	if err := s.Approve(ctx, id, agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
		t.Fatalf("approve without a connection: %v", err)
	}
	must(t, s.Reacquire(ctx))
	if a := last(until(t, ch, agent.EventApproval)).Approval; a.ID != id {
		t.Fatalf("the open approval came back as %+v", a)
	}
	must(t, s.Approve(ctx, id, agent.Decision{Allow: true}))
	until(t, ch, agent.EventTurnEnd)
	if dirs, _, _ := keptdir.List(cfg.Keeper.Dir); len(dirs) != 1 || !exists(cfg, "lost.txt") {
		t.Fatalf("keepers %v", dirs)
	}
	seen := map[agent.Source]agent.EventKind{}
	for _, e := range all(t, s) {
		if e.Kind != agent.EventApproval { // shown again on purpose
			unique(t, seen, []agent.Event{e})
		}
	}
}

func TestOneOwner(t *testing.T) {
	cfg, ctx := config(t, nil), testCtx(t)
	one, two := open(t, cfg), open(t, cfg)
	must(t, one.Reacquire(ctx))
	if err := two.Send(ctx, "hello"); !errors.Is(err, agent.ErrHeld) || two.State() != agent.StateHeld {
		t.Fatalf("send: %v, state %s", err, two.State())
	}
	must(t, one.Release(ctx))
	must(t, two.Reacquire(ctx))
	if two.State() != agent.StateLive {
		t.Fatalf("state %s", two.State())
	}
}

func TestRefusedFailedAndLost(t *testing.T) {
	s, ctx := open(t, config(t, nil)), testCtx(t)
	ch := follow(t, s)
	var refused *CommandError
	if err := s.Send(ctx, "refuse"); !errors.As(err, &refused) || !strings.Contains(err.Error(), "No API key") {
		t.Fatalf("send: %v", err)
	}
	waitState(t, s, agent.StateLive)

	must(t, s.Send(ctx, "fail"))
	if e := last(until(t, ch, agent.EventTurnEnd)); !e.Turn.IsError || e.Err != "500: scripted" {
		t.Fatalf("turn end %+v %q", e.Turn, e.Err)
	}

	// The dialog of another extension is closed, its notice is not answered.
	must(t, s.Send(ctx, "foreign"))
	if e := last(until(t, ch, agent.EventText)); e.Text != "cancelled: true" || len(s.Pending()) != 0 {
		t.Fatalf("foreign dialog: %q", e.Text)
	}

	must(t, s.Compact(ctx))
	must(t, s.Send(ctx, "hello")) // a compaction's cost is in the next turn
	if c := last(until(t, ch, agent.EventTurnEnd)).Turn.CostUSD; c < 0.75 {
		t.Fatalf("cost %v", c)
	}
	must(t, s.Send(ctx, "tool Bash true"))
	id := last(until(t, ch, agent.EventApproval)).Approval.ID
	if err := s.Compact(ctx); err == nil {
		t.Fatal("compacted during a turn")
	}

	// The agent dies with the approval open.
	if err := s.Send(ctx, "die"); err == nil {
		t.Fatal("a message to a dying agent was taken")
	}
	es := until(t, ch, agent.EventExited)
	exit, done := last(es), es[len(es)-2]
	if exit.Detached || !strings.Contains(exit.Err, "7") || done.Kind != agent.EventApprovalDone || done.Approval.ID != id || done.Approval.Outcome != "cancelled" {
		t.Fatalf("exit: %s", show(es))
	}
	if s.State() != agent.StateIdle {
		t.Fatalf("state %s", s.State())
	}
	for _, err := range []error{s.SetPermissionMode(ctx, "x"), s.StopTask(ctx, "x")} {
		if !errors.Is(err, agent.ErrUnsupported) {
			t.Fatal(err)
		}
	}
}

func TestStartFails(t *testing.T) {
	cfg := config(t, nil)
	cfg.Args = []string{"--extension", "/no/such/file"}
	cfg.NoApprovals = true
	s := open(t, cfg)
	if err := s.Send(testCtx(t), "hello"); err == nil || !strings.Contains(err.Error(), "Failed to load extension") {
		t.Fatalf("send: %v", err)
	}
	if s.State() != agent.StateFailed {
		t.Fatalf("state %s", s.State())
	}
	must(t, s.Close())
	if err := s.Send(context.Background(), "x"); !errors.Is(err, ErrClosed) || s.State() != agent.StateClosed {
		t.Fatalf("after close: %v %s", err, s.State())
	}
}

// Under host.Host: the session survives a host restart with an approval open.
func TestHostRestart(t *testing.T) {
	cfg, ctx := config(t, nil), testCtx(t)
	cfg.Commits = true
	reg, err := host.OpenRegistry(t.TempDir())
	must(t, err)
	newHost := func() *host.Host {
		h, err := host.New(host.Config{Registry: reg, Open: func(spec host.Spec) (host.Session, error) {
			c := cfg
			c.Existing, c.Committed, c.Counted = spec.Existing, spec.Committed, spec.Counted
			return Open(c)
		}})
		must(t, err)
		return h
	}
	h := newHost()
	s, err := h.Create(host.Spec{ID: cfg.ID})
	must(t, err)
	ch, err := s.Events(ctx, 0)
	must(t, err)
	must(t, h.Send(ctx, cfg.ID, "tool Bash echo x > host.txt"))
	id := last(until(t, ch, agent.EventApproval)).Approval.ID
	must(t, h.Shutdown(ctx))

	h = newHost()
	defer h.Shutdown(context.Background())
	s, err = h.Get(cfg.ID)
	must(t, err)
	for len(s.Pending()) == 0 {
		must(t, ctx.Err())
		time.Sleep(10 * time.Millisecond)
	}
	ch, err = s.Events(ctx, s.Log().Last())
	must(t, err)
	must(t, s.Approve(ctx, id, agent.Decision{Allow: true}))
	until(t, ch, agent.EventTurnEnd)
	if _, err := os.Stat(filepath.Join(cfg.WorkDir, "host.txt")); err != nil {
		t.Fatal(err)
	}
	must(t, s.Stop(ctx))
}
