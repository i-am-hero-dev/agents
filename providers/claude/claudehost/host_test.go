package claudehost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/providers/claude/client"
)

var codeWordRe = regexp.MustCompile(`code word is ([A-Z]+-[0-9]+)`)

// memoryModel answers a code-word question only from the conversation the
// CLI sent, so a right answer proves the conversation was resumed.
func memoryModel(r fakeapi.Request) fakeapi.Reply {
	if strings.Contains(r.Last().Text, "What is the code word") {
		var all string
		for _, m := range r.Messages {
			all += m.Text + "\n"
		}
		if m := codeWordRe.FindAllStringSubmatch(all, -1); m != nil {
			return fakeapi.Text(m[len(m)-1][1])
		}
		return fakeapi.Text("UNKNOWN")
	}
	return fakeapi.Text("OK")
}

// claudeOpener opens Claude sessions that run the real claude against a
// fake API (memoryModel) in a fresh HOME. It skips when claude is absent.
func claudeOpener(t *testing.T) host.Opener { return claudeOpenerWith(t, memoryModel) }

func claudeOpenerWith(t *testing.T, script fakeapi.Script) host.Opener {
	t.Helper()
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := fakeapi.Start(t, script)
	t.Cleanup(func() {
		if len(srv.Requests()) == 0 {
			t.Error("claude never reached the fake API")
		}
	})
	env := srv.Env(home)
	lockDir := t.TempDir()
	return func(spec host.Spec) (agent.Session, error) {
		return Open(Config{SessionConfig: client.SessionConfig{
			ID: spec.ID, Existing: spec.Existing, LockDir: lockDir,
			Config: client.Config{Model: spec.Model, MaxTurns: 2, WorkDir: spec.WorkDir, Env: env},
		}})
	}
}

func claudeHost(t *testing.T, cfg host.Config) *host.Host {
	t.Helper()
	if cfg.Open == nil {
		cfg.Open = claudeOpener(t)
	}
	h, err := host.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Shutdown(context.Background()) })
	return h
}

// answer sends text and returns the text of the turn's end.
func answer(t *testing.T, h *host.Host, id, text string) (string, []agent.Event) {
	t.Helper()
	s, err := h.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ch, err := s.Events(ctx, s.Log().Last())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(ctx, id, text); err != nil {
		t.Fatal(err)
	}
	var evs []agent.Event
	for e := range ch {
		evs = append(evs, e)
		if e.Kind == agent.EventTurnEnd {
			return e.Turn.Text, evs
		}
	}
	t.Fatalf("no turn end for %q", text)
	return "", nil
}

// TestHost_LiveCapOnClaude: with room for one process, starting B stops A;
// A's next message starts it again with --resume, and it still knows what
// it was told.
func TestHost_LiveCapOnClaude(t *testing.T) {
	h := claudeHost(t, host.Config{MaxLive: 1})
	work := t.TempDir()
	var ids []string
	for range 2 {
		s, err := h.Create(host.Spec{ID: client.NewSessionID(), WorkDir: work, Model: "haiku"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s.ID())
	}
	a, b := ids[0], ids[1]
	if got, _ := answer(t, h, a, "The code word is ORCA-17. Reply OK."); got != "OK" {
		t.Fatalf("a: %q", got)
	}
	if got, _ := answer(t, h, b, "hello"); got != "OK" {
		t.Fatalf("b: %q", got)
	}
	sa, _ := h.Get(a)
	if sa.State() != agent.StateIdle {
		t.Fatalf("a still %s with MaxLive 1", sa.State())
	}
	got, evs := answer(t, h, a, "What is the code word?")
	if got != "ORCA-17" {
		t.Fatalf("a after eviction answered %q", got)
	}
	if !resumedIn(evs) {
		t.Fatal("a was not resumed")
	}
	sb, _ := h.Get(b)
	if sb.State() != agent.StateIdle {
		t.Fatalf("b still %s after a came back", sb.State())
	}
}

func resumedIn(evs []agent.Event) bool {
	for _, e := range evs {
		if e.Kind == agent.EventStarted && e.Resumed {
			return true
		}
	}
	return false
}

// TestHost_RestartKeepsSessions (scenario S1): a host with two sessions, one
// live and one stopped, is shut down and a new host is started over the same
// registry. List returns both with their workdir and model, and a Send to
// each resumes it: the agent remembers what it was told before the restart.
func TestHost_RestartKeepsSessions(t *testing.T) {
	open := claudeOpener(t)
	reg, err := host.OpenRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h1 := claudeHost(t, host.Config{Open: open, Registry: reg})
	words := map[string]string{}
	var ids []string
	for i, word := range []string{"ORCA-17", "LYNX-3"} {
		spec := host.Spec{ID: client.NewSessionID(), WorkDir: t.TempDir(), Model: []string{"haiku", "sonnet"}[i]}
		if _, err := h1.Create(spec); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, spec.ID)
		words[spec.ID] = word
		if got, _ := answer(t, h1, spec.ID, "The code word is "+word+". Reply OK."); got != "OK" {
			t.Fatalf("%s: %q", spec.ID, got)
		}
	}
	idle, _ := h1.Get(ids[1])
	if err := idle.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := h1.List()
	if before[0].State != agent.StateLive || before[1].State != agent.StateIdle {
		t.Fatalf("before restart: %s %s", before[0].State, before[1].State)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h1.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	h2 := claudeHost(t, host.Config{Open: open, Registry: reg})
	if errs := h2.LoadErrors(); len(errs) != 0 {
		t.Fatal(errs)
	}
	after := h2.List()
	if len(after) != 2 {
		t.Fatalf("List after restart: %+v", after)
	}
	for i, info := range after {
		if info.Spec.ID != ids[i] || info.Spec.WorkDir != before[i].Spec.WorkDir || info.Spec.Model != before[i].Spec.Model {
			t.Fatalf("session %d after restart: %+v, before %+v", i, info.Spec, before[i].Spec)
		}
		got, evs := answer(t, h2, info.Spec.ID, "What is the code word?")
		if got != words[info.Spec.ID] {
			t.Fatalf("%s after restart answered %q, want %q", info.Spec.Model, got, words[info.Spec.ID])
		}
		if !resumedIn(evs) {
			t.Fatalf("%s not resumed", info.Spec.Model)
		}
	}
	t.Logf("both sessions resumed after the restart: %s, %s", words[ids[0]], words[ids[1]])
}

// markerModel asks, for every "tool Bash" prompt, to run a command that
// writes marker.txt in the work dir.
func markerModel(r fakeapi.Request) fakeapi.Reply {
	prompts, results := 0, 0
	for _, m := range r.Messages {
		if m.Role == "user" {
			prompts += strings.Count(m.Text, "tool Bash")
			results += len(m.ToolResults)
		}
	}
	if results < prompts {
		return fakeapi.Tool("Bash", map[string]any{"command": "echo probe > marker.txt"})
	}
	return fakeapi.Text("done")
}

// TestHost_PendingApprovalAcrossRestart (scenario S3): an approval open when
// the host stops is closed after the restart with a reason, and the command
// it asked for never ran; only a later approval answered allow runs it.
func TestHost_PendingApprovalAcrossRestart(t *testing.T) {
	open := claudeOpenerWith(t, markerModel)
	reg, err := host.OpenRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	marker := filepath.Join(work, "marker.txt")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	h1 := claudeHost(t, host.Config{Open: open, Registry: reg})
	s1, err := h1.Create(host.Spec{ID: client.NewSessionID(), WorkDir: work, Model: "haiku"})
	if err != nil {
		t.Fatal(err)
	}
	id := s1.ID()
	ch, _ := s1.Events(ctx, 0)
	if err := h1.Send(ctx, id, "tool Bash: write the marker"); err != nil {
		t.Fatal(err)
	}
	var asked *agent.Approval
	for e := range ch {
		if e.Kind == agent.EventApproval {
			asked = e.Approval
			break
		}
	}
	if asked == nil || asked.Tool != "Bash" {
		t.Fatalf("approval = %+v", asked)
	}
	if err := h1.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the command ran without an allow")
	}

	h2 := claudeHost(t, host.Config{Open: open, Registry: reg})
	s2, err := h2.Get(id)
	if err != nil {
		t.Fatal(err, h2.LoadErrors())
	}
	// Closed, and the turn waits for a person (intervention): nothing ran.
	evs, _ := s2.Log().Since(s2.Log().Last() - 2)
	if len(evs) != 2 || evs[1].Kind != agent.EventIntervention || evs[0].Approval == nil || evs[0].Approval.ID != asked.ID || evs[0].Approval.Outcome != "cancelled" || evs[0].Approval.Message != host.RestartReason {
		t.Fatalf("after restart the approval is %+v", evs)
	}
	if err := s2.Approve(ctx, asked.ID, agent.Decision{Allow: true}); !errors.Is(err, agent.ErrUnknownApproval) {
		t.Fatalf("the old approval can still be answered: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the command ran after the restart without an allow")
	}

	// Asked again and answered allow, it runs.
	ch, _ = s2.Events(ctx, s2.Log().Last())
	if err := h2.Send(ctx, id, "tool Bash: write the marker now"); err != nil {
		t.Fatal(err)
	}
	for e := range ch {
		if e.Kind == agent.EventApproval {
			if err := s2.Approve(ctx, e.Approval.ID, agent.Decision{Allow: true}); err != nil {
				t.Fatal(err)
			}
		}
		if e.Kind == agent.EventTurnEnd {
			break
		}
	}
	if b, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(b)) != "probe" {
		t.Fatalf("marker after allow: %q %v", b, err)
	}
	t.Logf("closed after restart: %s; marker written only after a new allow", evs[0].Approval.Message)
}

func turnModel(evs []agent.Event) string {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == agent.EventTurnEnd {
			return evs[i].Turn.Model
		}
	}
	return ""
}

// TestHost_ChangeModelMidSession (scenario S5): the model of a live session
// changes between turns; the next turn's result names the new model and the
// agent still remembers the turn before. Changed while the agent is stopped,
// the new model is used when it starts again.
func TestHost_ChangeModelMidSession(t *testing.T) {
	h := claudeHost(t, host.Config{})
	s, err := h.Create(host.Spec{ID: client.NewSessionID(), WorkDir: t.TempDir(), Model: "haiku"})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	_, evs := answer(t, h, id, "The code word is HERON-5. Reply OK.")
	if m := turnModel(evs); !strings.Contains(m, "haiku") {
		t.Fatalf("first turn model %q", m)
	}
	ctx := context.Background()
	if err := h.SetModel(ctx, id, "sonnet"); err != nil {
		t.Fatal(err)
	}
	got, evs := answer(t, h, id, "What is the code word?")
	if m := turnModel(evs); !strings.Contains(m, "sonnet") {
		t.Fatalf("turn after SetModel(sonnet) ran on %q", m)
	}
	if got != "HERON-5" {
		t.Fatalf("after the model change the agent answered %q", got)
	}
	if resumedIn(evs) {
		t.Fatal("the model change restarted the process")
	}
	if l := h.List(); l[0].Spec.Model != "sonnet" {
		t.Fatalf("spec model = %q", l[0].Spec.Model)
	}

	// Stopped, changed, started again: the new process runs the new model.
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.SetModel(ctx, id, "haiku"); err != nil {
		t.Fatal(err)
	}
	got, evs = answer(t, h, id, "What is the code word?")
	if m := turnModel(evs); !strings.Contains(m, "haiku") || got != "HERON-5" || !resumedIn(evs) {
		t.Fatalf("after a stopped change: model %q, answer %q, resumed %v", turnModel(evs), got, resumedIn(evs))
	}
	if err := h.SetPermissionMode(ctx, id, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := h.SetPermissionMode(ctx, id, "bogus"); err == nil {
		t.Fatal("bogus mode accepted by a live agent")
	}
	if err := h.Compact(ctx, id); err != nil {
		t.Fatal(err)
	}
	t.Logf("haiku → sonnet live (no restart), → haiku while stopped; memory kept")
}

// TestHost_SessionSpendCap (scenario S4): a session whose cap is below the
// cost of two turns runs two (the cap is checked before a turn starts),
// then the third Send is refused with the cap error and nothing reaches the
// agent. The per-turn cost comes from the CLI's own pricing of the usage the
// fake API reports.
func TestHost_SessionSpendCap(t *testing.T) {
	var reqs atomic.Int64
	open := claudeOpenerWith(t, func(r fakeapi.Request) fakeapi.Reply {
		reqs.Add(1)
		return fakeapi.Text("OK")
	})
	h := claudeHost(t, host.Config{Open: open})
	work := t.TempDir()

	// What one turn costs here.
	probe, _ := h.Create(host.Spec{ID: client.NewSessionID(), WorkDir: work, Model: "haiku"})
	_, evs := answer(t, h, probe.ID(), "hello")
	one := evs[len(evs)-1].Turn.CostUSD
	if one <= 0 {
		t.Fatalf("a turn cost %v", one)
	}

	s, err := h.Create(host.Spec{ID: client.NewSessionID(), WorkDir: work, Model: "haiku", MaxCostUSD: 1.5 * one})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		_, evs := answer(t, h, s.ID(), fmt.Sprint("turn ", i))
		if c := evs[len(evs)-1].Turn; c.CostUSD <= 0 || c.InputTokens == 0 {
			t.Fatalf("turn %d result: %+v", i, c)
		}
	}
	before, lastSeq := reqs.Load(), s.Log().Last()
	err = h.Send(context.Background(), s.ID(), "turn 3")
	var capErr *host.SpendCapError
	if !errors.As(err, &capErr) || capErr.Host || capErr.SpentUSD < 1.5*one {
		t.Fatalf("third Send = %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if reqs.Load() != before || s.Log().Last() != lastSeq {
		t.Fatal("a turn started over the cap")
	}
	info := h.List()[1]
	t.Logf("one turn $%.8f, cap $%.8f, spent $%.8f: %v", one, info.Spec.MaxCostUSD, info.SpentUSD, err)
}
