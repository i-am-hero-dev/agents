package client

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/transport"
)

// The test binary is also the keeper: transport.Keeper starts it with
// AGENTS_TEST_KEEPER=1 and the keeper flags.
func TestMain(m *testing.M) {
	if os.Getenv("AGENTS_TEST_KEEPER") == "1" {
		os.Exit(keeper.Main(os.Args[1:], os.Stderr))
	}
	os.Exit(m.Run())
}

// keptTransport runs claude under a keeper in a fresh dir (short: a unix
// socket path is limited to ~104 bytes on macOS).
func keptTransport(t *testing.T) transport.Keeper {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp("/tmp", "kc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	dir := filepath.Join(base, "k")
	t.Cleanup(func() { // the agent outlives its hosts by design; not this test
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if c, err := keeper.Attach(ctx, dir, 1<<62); err == nil {
			_, _, _ = c.Signal(ctx, "cleanup", keeper.SigKill)
			c.Close()
		} else if c, err := keeper.Attach(ctx, dir, 0); err == nil {
			_, _, _ = c.Signal(ctx, "cleanup", keeper.SigKill)
			c.Close()
		}
	})
	return transport.Keeper{
		KeeperArgv: []string{exe},
		Env:        []string{"AGENTS_TEST_KEEPER=1"},
		Dir:        dir,
		Tracker:    "claude",
		Linger:     2 * time.Second,
	}
}

// keptLog collects the events of one client with their seqs.
type keptLog struct {
	mu  sync.Mutex
	evs []Event
}

func (l *keptLog) add(e Event) {
	l.mu.Lock()
	l.evs = append(l.evs, e)
	l.mu.Unlock()
}

func (l *keptLog) all() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Event(nil), l.evs...)
}

// lastSeq is the seq a consumer that handled every event so far commits.
func (l *keptLog) lastSeq() int64 {
	var s int64
	for _, e := range l.all() {
		if e.Seq > s {
			s = e.Seq
		}
	}
	return s
}

func keptWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func keptResults(evs []Event) []Event {
	var out []Event
	for _, e := range evs {
		if e.Kind == EventStream && e.Stream.IsResult() {
			out = append(out, e)
		}
	}
	return out
}

// TestKeeper_HostRestartMidTurn (S4): the host goes away during a turn,
// the agent runs on under the keeper; a new host re-attaches from the seq
// the old one committed (here: well before it went away, so the replay has
// events to skip and events to deliver) and gets every later event once, in
// order, the same events the journal holds; both hosts can run several turns,
// the new one right after it attached, in the same CLI process.
func TestKeeper_HostRestartMidTurn(t *testing.T) {
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	env := fakeClaude(t, memoryModel)
	kt := keptTransport(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	var log1 keptLog
	c1, err := New(ctx, Config{Model: "haiku", WorkDir: t.TempDir(), Env: env, Transport: kt, OnEvent: log1.add})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c1.Query(ctx, "Remember: the code word is ALPHA-42. Reply OK.", nil); err != nil {
		t.Fatal(err)
	}
	committed := log1.lastSeq() // the host commits here...
	if committed == 0 {
		t.Fatal("no event carried a seq")
	}
	if c1.Busy() {
		t.Fatal("busy after the first turn")
	}
	if _, err := c1.Query(ctx, "What is the code word?", nil); err != nil { // ...handles more...
		t.Fatal(err)
	}
	// ...and dies mid-turn, with these not committed.
	if err := c1.Send(ctx, "Remember also: second word: BRAVO. Reply OK."); err != nil {
		t.Fatal(err)
	}
	if err := c1.Detach(); err != nil {
		t.Fatal(err)
	}

	proc, err := transport.Reattach(ctx, kt.Dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !proc.Snapshot().Running {
		t.Fatal("the agent did not survive its host")
	}
	var log2 keptLog
	c2, err := New(ctx, Config{Model: "haiku", Env: env, Process: proc, Committed: committed, OnEvent: log2.add})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	// Right away: the interrupted turn may still run; the answer must be to
	// this question, not that turn's result.
	turn, err := c2.Query(ctx, "What are the two words?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(turn.Text, "ALPHA-42") || !strings.Contains(turn.Text, "BRAVO") {
		t.Fatalf("the conversation did not continue: %q", turn.Text)
	}
	turn, err = c2.Query(ctx, "Repeat the code word.", nil)
	if err != nil || !strings.Contains(turn.Text, "ALPHA-42") {
		t.Fatalf("second query on the new host: %v %+v", err, turn)
	}
	if c2.Busy() {
		t.Fatal("busy after the last turn")
	}
	if err := c2.Close(); err != nil {
		t.Fatal(err)
	}

	// Every agent line after the commit point became exactly one event at
	// the new host, in journal order.
	recs, err := keeper.ReadJournal(kt.Dir)
	if err != nil {
		t.Fatal(err)
	}
	// Every journal line after the commit point that is an event (agent
	// output other than control traffic, and user messages written to the
	// agent) became exactly one event at the new host, in journal order; no
	// event of the new host lacks a seq except its own exit.
	var want []int64
	for _, r := range recs {
		if r.Seq <= committed || strings.Contains(r.Line, `"type":"control_`) {
			continue
		}
		if r.Kind == keeper.KindOut || (r.Kind == keeper.KindIn && strings.Contains(r.Line, `"type":"user"`)) {
			want = append(want, r.Seq)
		}
	}
	var got []int64
	for _, e := range log2.all() {
		if e.Kind == EventExited {
			continue
		}
		if e.Seq == 0 {
			t.Fatalf("an event without a seq: %+v", e.Kind)
		}
		got = append(got, e.Seq)
	}
	if len(got) != len(want) {
		t.Fatalf("new host got %d agent events, the journal has %d after %d:\ngot  %v\nwant %v", len(got), len(want), committed, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d: seq %d, journal %d", i, got[i], want[i])
		}
	}
	// The uncommitted message is announced again at the new host, once.
	sent := 0
	for _, e := range log2.all() {
		if e.Kind == EventSent && strings.Contains(e.Text, "BRAVO") {
			sent++
		}
	}
	if sent != 1 {
		t.Fatalf("the uncommitted message was announced %d times", sent)
	}
}

// TestKeeper_ApprovalWhileDetached (S5): the agent asks for a tool while no
// host is attached; the next host finds it pending, its callback is called
// once, and the tool runs.
func TestKeeper_ApprovalWhileDetached(t *testing.T) {
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	env := fakeClaude(t, bashModel)
	kt := keptTransport(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	wd := t.TempDir()

	var asked1 atomic.Int32
	c1, err := New(ctx, Config{
		Model: "haiku", MaxTurns: 4, WorkDir: wd, Env: env, Transport: kt,
		CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
			asked1.Add(1)
			<-ctx.Done()
			return PermissionResult{}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c1.Send(ctx, writeProbe); err != nil {
		t.Fatal(err)
	}
	if err := c1.Detach(); err != nil {
		t.Fatal(err)
	}
	// The request arrives with nobody attached.
	keptWait(t, "the permission request in the journal", func() bool {
		recs, _ := keeper.ReadJournal(kt.Dir)
		for _, r := range recs {
			if r.Kind == keeper.KindOut && strings.Contains(r.Line, `"can_use_tool"`) {
				return true
			}
		}
		return false
	})
	if n := asked1.Load(); n != 0 {
		t.Fatalf("the detached host was asked %d times", n)
	}

	proc, err := transport.Reattach(ctx, kt.Dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	pend := proc.Snapshot().Pending
	if len(pend) != 1 || pend[0].RequestID == "" {
		t.Fatalf("pending at attach: %+v", pend)
	}
	var asked2 atomic.Int32
	var log2 keptLog
	c2, err := New(ctx, Config{
		Model: "haiku", MaxTurns: 4, Env: env, Process: proc, OnEvent: log2.add,
		CanUseTool: func(context.Context, string, json.RawMessage, PermissionContext) (PermissionResult, error) {
			asked2.Add(1)
			return Allow(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	keptWait(t, "the turn's result", func() bool { return len(keptResults(log2.all())) >= 1 })
	if n := asked2.Load(); n != 1 {
		t.Fatalf("the new host was asked %d times, want 1", n)
	}
	if r := keptResults(log2.all())[0]; !strings.Contains(r.Stream.Result, "FINISHED") {
		t.Fatalf("result %q", r.Stream.Result)
	}
	// The request and its answer are events of the journal: once each, with
	// their seq, the answer after the request.
	var opened, settled []Event
	for _, e := range log2.all() {
		switch e.Kind {
		case EventPermission:
			opened = append(opened, e)
		case EventPermissionDone:
			settled = append(settled, e)
		}
	}
	if len(opened) != 1 || len(settled) != 1 || opened[0].Seq == 0 || settled[0].Seq <= opened[0].Seq ||
		settled[0].Permission.Outcome != "allow" || opened[0].Permission.RequestID != pend[0].RequestID {
		t.Fatalf("permission events: opened %+v settled %+v", opened, settled)
	}
	if b, err := os.ReadFile(filepath.Join(wd, "out.txt")); err != nil || !strings.Contains(string(b), "probe-ran") {
		t.Fatalf("the tool did not run: %q %v", b, err)
	}
}
