package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/transport"
)

// fakeKept is a kept process from a script: the journal lines at attach,
// then live lines pushed by the test.
type fakeKept struct {
	seq        int64 // last journal seq; a write is journaled (echoed as an In line) like the keeper does
	fail       error // NextLine's error once the journal lines are read
	failWrites bool  // a write is journaled, then its done record says it failed
	snap       keeper.Snapshot
	lines      chan transport.Line
	mu         sync.Mutex
	in         []string
	done       chan struct{}
	once       sync.Once
}

func newFakeKept(snap keeper.Snapshot, journal []transport.Line) *fakeKept {
	f := &fakeKept{snap: snap, lines: make(chan transport.Line, 100), done: make(chan struct{})}
	for _, l := range journal {
		f.lines <- l
		f.seq = l.Seq
	}
	return f
}

func (f *fakeKept) NextLine(ctx context.Context) (transport.Line, error) {
	select {
	case l := <-f.lines:
		return l, nil
	default:
	}
	if f.fail != nil {
		return transport.Line{}, f.fail
	}
	select {
	case l := <-f.lines:
		return l, nil
	case <-f.done:
		select { // lines queued before the stop come first
		case l := <-f.lines:
			return l, nil
		default:
		}
		return transport.Line{}, io.EOF
	}
}
func (f *fakeKept) Snapshot() keeper.Snapshot { return f.snap }
func (f *fakeKept) Epoch() int64              { return 2 }
func (f *fakeKept) Stdin() io.WriteCloser     { return fakeIn{f} }
func (f *fakeKept) Stdout() io.Reader         { panic("Stdout on a LineSource") }
func (f *fakeKept) Wait() error               { <-f.done; return nil }
func (f *fakeKept) State() *os.ProcessState   { return nil }
func (f *fakeKept) Stop(time.Duration, <-chan struct{}) {
	f.once.Do(func() { close(f.done) })
}
func (f *fakeKept) Detach() error { f.once.Do(func() { close(f.done) }); return nil }

func (f *fakeKept) written() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.in...)
}

type fakeIn struct{ f *fakeKept }

func (w fakeIn) Write(b []byte) (int, error) {
	w.f.mu.Lock()
	line := strings.TrimSpace(string(b))
	w.f.in = append(w.f.in, line)
	w.f.seq++
	w.f.lines <- in(w.f.seq, line)
	w.f.seq++
	w.f.lines <- transport.Line{Seq: w.f.seq, Done: true, Ref: w.f.seq - 1, Failed: w.f.failWrites}
	failed := w.f.failWrites
	w.f.mu.Unlock()
	if failed { // the keeper's answer, as the done record says
		return 0, fmt.Errorf("%w (%w)", keeper.ErrFailed, keeper.ErrRecorded)
	}
	return len(b), nil
}
func (w fakeIn) Close() error { w.f.once.Do(func() { close(w.f.done) }); return nil }

func done(seq, ref int64) transport.Line { return transport.Line{Seq: seq, Done: true, Ref: ref} }

func out(seq int64, s string) transport.Line { return transport.Line{Seq: seq, Text: []byte(s)} }
func in(seq int64, s string) transport.Line {
	return transport.Line{Seq: seq, Text: []byte(s), In: true}
}

const (
	askA   = `{"type":"control_request","request_id":"A","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{}}}`
	askB   = `{"type":"control_request","request_id":"B","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{}}}`
	answer = `{"type":"control_response","response":{"subtype":"success","request_id":"A","response":{"behavior":"allow"}}}`
)

// A pending request an earlier host already answered (its response is in
// the journal, not yet delivered) is not asked again; one never answered is
// asked once. Events up to Committed are not emitted, later ones once; a
// replayed user message counts as sent, so Busy matches the CLI.
func TestReattachReplayBoundary(t *testing.T) {
	user := `{"type":"user","message":{"role":"user","content":"hi"}}`
	echo := `{"type":"user","isReplay":true,"message":{"role":"user","content":"hi"}}`
	journal := []transport.Line{
		in(1, user),
		done(2, 1),
		out(3, echo),
		out(4, `{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}`),
		out(5, askA),
		in(6, answer),
		done(7, 6),
		out(8, askB),
		out(9, `{"type":"system","subtype":"status"}`),
	}
	f := newFakeKept(keeper.Snapshot{
		Running: true, LastSeq: 9,
		Pending: []keeper.Pending{{RequestID: "A", Seq: 5}, {RequestID: "B", Seq: 8}},
	}, journal)

	var asked []string
	var amu sync.Mutex
	var evs []Event
	var emu sync.Mutex
	var n atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, Config{
		Process: f, Committed: 4,
		CanUseTool: func(_ context.Context, _ string, _ json.RawMessage, p PermissionContext) (PermissionResult, error) {
			amu.Lock()
			asked = append(asked, "x")
			amu.Unlock()
			n.Add(1)
			return Allow(), nil
		},
		OnEvent: func(e Event) { emu.Lock(); evs = append(evs, e); emu.Unlock() },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Busy() {
		t.Fatal("a turn runs in the journal, but the client is idle")
	}
	deadline := time.Now().Add(3 * time.Second)
	for n.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n.Load() != 1 {
		t.Fatalf("asked %d times, want 1 (only B)", n.Load())
	}
	w := f.written()
	if len(w) != 1 || !strings.Contains(w[0], `"request_id":"B"`) {
		t.Fatalf("written %q", w)
	}
	// Live: the result ends the turn.
	f.push(`{"type":"result","subtype":"success","result":"done"}`)
	for c.Busy() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.Busy() {
		t.Fatal("still busy after the result")
	}
	_ = c.Detach()

	emu.Lock()
	defer emu.Unlock()
	var seqs []int64
	for _, e := range evs {
		if e.Seq != 0 && e.Seq <= 4 {
			t.Fatalf("event %d is at or before Committed: %+v", e.Seq, e.Kind)
		}
		if e.Seq != 0 {
			seqs = append(seqs, e.Seq)
		}
	}
	// 5: A asked, 6: A answered by the earlier host (its write, done at 7),
	// 8: B asked, 9: the status line, 10: B answered by this host (done at
	// 11), 12: the result.
	want := []int64{5, 6, 8, 9, 10, 12}
	if len(seqs) != len(want) {
		t.Fatalf("event seqs %v, want %v", seqs, want)
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("event seqs %v, want %v", seqs, want)
		}
	}
}

// The record at LastSeq may be one that is not a line (an EOF, a signal):
// New still returns, and the live lines after it go out.
func TestReattachLastSeqNotALine(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 4, Pending: []keeper.Pending{{RequestID: "B", Seq: 3}}},
		[]transport.Line{
			in(1, `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}`),
			done(2, 1),
			out(3, askB),
			{Seq: 4, Meta: true},
		})
	var n atomic.Int32
	var mu sync.Mutex
	var evs []Event
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{
		Process: f,
		CanUseTool: func(context.Context, string, json.RawMessage, PermissionContext) (PermissionResult, error) {
			n.Add(1)
			return Allow(), nil
		},
		OnEvent: func(e Event) { mu.Lock(); evs = append(evs, e); mu.Unlock() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	deadline := time.Now().Add(2 * time.Second)
	for n.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n.Load() != 1 {
		t.Fatalf("held request asked %d times", n.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(evs) == 0 || evs[0].Kind != EventSent || evs[0].Text != "a\nb" || evs[0].Seq != 1 {
		t.Fatalf("first event %+v", evs)
	}
}

// A Process attached after a seq other than 0 cannot rebuild the state.
func TestReattachNeedsJournalFromStart(t *testing.T) {
	f := &afterKept{newFakeKept(keeper.Snapshot{}, nil)}
	if _, err := New(context.Background(), Config{Process: f}); err == nil {
		t.Fatal("a Process attached after seq 5 was accepted")
	}
	if _, err := New(context.Background(), Config{Process: plainProc{}}); err == nil {
		t.Fatal("a Process that is no LineSource was accepted")
	}
}

type afterKept struct{ *fakeKept }

func (afterKept) After() int64 { return 5 }

type plainProc struct{ transport.Process }

func (f *fakeKept) push(line string) {
	f.mu.Lock()
	f.seq++
	f.lines <- out(f.seq, line)
	f.mu.Unlock()
}

// A live send is announced from its journal line, with that seq, like a
// replayed one; nothing is announced twice.
func TestKeptSendHasSeq(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true}, nil)
	var mu sync.Mutex
	var evs []Event
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, OnEvent: func(e Event) { mu.Lock(); evs = append(evs, e); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	if err := c.Send(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(evs)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(evs) != 1 || evs[0].Kind != EventSent || evs[0].Seq != 1 || evs[0].Text != "hello" {
		t.Fatalf("events %+v", evs)
	}
}

// A connection lost before the journal at attach was read fails New and
// dispatches nothing from the partial journal.
func TestReattachPartialJournalFails(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 5, Pending: []keeper.Pending{{RequestID: "B", Seq: 2}}},
		[]transport.Line{out(2, askB)})
	f.fail = errors.New("connection lost")
	var n atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := New(ctx, Config{Process: f, CanUseTool: func(context.Context, string, json.RawMessage, PermissionContext) (PermissionResult, error) {
		n.Add(1)
		return Allow(), nil
	}})
	if err == nil || !strings.Contains(err.Error(), "connection lost") {
		t.Fatalf("New: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatal("a request from a partial journal was dispatched")
	}
}

// The agent exited before the boundary: a final state, New succeeds and
// dispatches nothing.
func TestReattachExitedAgent(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{LastSeq: 5, Pending: []keeper.Pending{{RequestID: "B", Seq: 2}}},
		[]transport.Line{out(2, askB)})
	f.Stop(0, nil) // the exit: NextLine ends with io.EOF
	var n atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, CanUseTool: func(context.Context, string, json.RawMessage, PermissionContext) (PermissionResult, error) {
		n.Add(1)
		return Allow(), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	<-c.Done()
	if n.Load() != 0 {
		t.Fatal("a request of an exited agent was dispatched")
	}
}

// Control requests of a later host never reuse the ids of an earlier one,
// so a late answer to the earlier host cannot settle the later one's call.
func TestReattachControlIDsDoNotCollide(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, ControlTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	// A late answer for the earlier host's req-1 arrives.
	f.push(`{"type":"control_response","response":{"subtype":"success","request_id":"req-1","response":{}}}`)
	_ = c.SetModel(ctx, "opus") // nobody answers: times out
	w := f.written()
	if len(w) != 1 || strings.Contains(w[0], `"req-1"`) || !strings.Contains(w[0], `"req-8589934593"`) {
		t.Fatalf("written %q", w)
	}
}

// A write that did not reach the agent is no event and no state: Send
// returns (the keeper took the command), nothing is announced, nothing
// panics, and the next message is counted normally.
func TestKeptFailedWriteIsNotSent(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true}, nil)
	f.failWrites = true
	var mu sync.Mutex
	var evs []Event
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, OnEvent: func(e Event) { mu.Lock(); evs = append(evs, e); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	if err := c.Send(ctx, "lost"); !errors.Is(err, keeper.ErrFailed) {
		t.Fatalf("send: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for c.Busy() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.Busy() {
		t.Fatal("a message that never reached the agent keeps the client busy")
	}
	f.mu.Lock()
	f.failWrites = false
	f.mu.Unlock()
	if err := c.Send(ctx, "kept"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(evs) != 1 || evs[0].Kind != EventSent || evs[0].Text != "kept" || evs[0].Seq != 3 {
		t.Fatalf("events %+v", evs)
	}
}

// An earlier host's answer whose write failed does not settle the request:
// it is asked again after re-attach.
func TestReattachFailedAnswerIsAskedAgain(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 3, Pending: []keeper.Pending{{RequestID: "A", Seq: 1}}},
		[]transport.Line{
			out(1, askA),
			in(2, answer),
			{Seq: 3, Done: true, Ref: 2, Failed: true},
		})
	var n atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, CanUseTool: func(context.Context, string, json.RawMessage, PermissionContext) (PermissionResult, error) {
		n.Add(1)
		return Allow(), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	deadline := time.Now().Add(2 * time.Second)
	for n.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n.Load() != 1 {
		t.Fatalf("asked %d times", n.Load())
	}
}

// An approval that timed out is "timeout" on replay too (the note journaled
// with the answer), not "deny".
func TestReattachTimeoutOutcome(t *testing.T) {
	ans := transport.Line{Seq: 2, In: true, Note: noteTimeout,
		Text: []byte(`{"type":"control_response","response":{"subtype":"success","request_id":"A","response":{"behavior":"deny","message":"no answer"}}}`)}
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 3}, []transport.Line{out(1, askA), ans, done(3, 2)})
	var mu sync.Mutex
	var evs []Event
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, OnEvent: func(e Event) { mu.Lock(); evs = append(evs, e); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(evs) != 2 || evs[1].Kind != EventPermissionDone || evs[1].Permission.Outcome != "timeout" {
		t.Fatalf("events %+v", evs)
	}
}

// Two writes waiting for their outcomes, with output between them: events
// go out in journal order once both are known.
func TestKeptOverlappingWritesInOrder(t *testing.T) {
	u := func(s string) string {
		return `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + s + `"}]}}`
	}
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 5}, []transport.Line{
		in(1, u("a")),
		out(2, `{"type":"system","subtype":"status"}`),
		in(3, u("b")),
		done(4, 1),
		done(5, 3),
	})
	var mu sync.Mutex
	var seqs []int64
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, OnEvent: func(e Event) { mu.Lock(); seqs = append(seqs, e.Seq); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seqs, []int64{1, 2, 3}) {
		t.Fatalf("seqs %v", seqs)
	}
}

// The turn's echo and result are journaled before the message's done
// record: after the replay the turn is over, not busy.
func TestReattachResultBeforeDone(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 4}, []transport.Line{
		in(1, `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"a"}]}}`),
		out(2, `{"type":"user","isReplay":true,"message":{"role":"user","content":[{"type":"text","text":"a"}]}}`),
		out(3, `{"type":"result","subtype":"success","result":"done"}`),
		done(4, 1),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	if c.Busy() {
		t.Fatal("a finished turn is busy after the replay")
	}
}

// The stream ends with a write whose outcome was never recorded: the
// agent's later output is still delivered, and the exit says so.
func TestKeptUnresolvedWriteAtEnd(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true}, nil)
	var mu sync.Mutex
	var evs []Event
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, OnEvent: func(e Event) { mu.Lock(); evs = append(evs, e); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	f.lines <- in(1, `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"a"}]}}`)
	f.lines <- out(2, `{"type":"system","subtype":"status"}`)
	f.Stop(0, nil)
	<-c.Done()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(evs)
		last := Event{}
		if n > 0 {
			last = evs[n-1]
		}
		mu.Unlock()
		if last.Kind == EventExited {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	var stream, exited int
	for _, e := range evs {
		switch e.Kind {
		case EventSent:
			t.Fatal("an unresolved write was announced")
		case EventStream:
			stream++
		case EventExited:
			exited++
			if !errors.Is(e.Err, ErrMaybeSent) {
				t.Fatalf("exit err %v", e.Err)
			}
		}
	}
	if stream != 1 || exited != 1 {
		t.Fatalf("events %+v", evs)
	}
}

// A write before the attach whose done record comes after LastSeq: New
// waits for it, so the earlier turn is fully applied (not busy, its result
// already consumed) before the caller can start a new one.
func TestReattachWaitsForEarlierOutcome(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 3}, []transport.Line{
		in(1, `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"a"}]}}`),
		out(2, `{"type":"user","isReplay":true,"message":{"role":"user","content":[{"type":"text","text":"a"}]}}`),
		out(3, `{"type":"result","subtype":"success","result":"old"}`),
	})
	var pushed atomic.Bool
	go func() {
		time.Sleep(150 * time.Millisecond)
		pushed.Store(true)
		f.lines <- done(4, 1)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	if !pushed.Load() {
		t.Fatal("New returned before the earlier write's outcome was read")
	}
	if c.Busy() {
		t.Fatal("the earlier turn is still busy")
	}
}

// A request still pending at attach whose announcement was committed is
// announced again (its own Seq) before New returns, so a host registers it
// before its callback runs.
func TestReattachCommittedPendingAnnouncedAgain(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 2, Pending: []keeper.Pending{{RequestID: "A", Seq: 1}}},
		[]transport.Line{out(1, askA), out(2, `{"type":"system","subtype":"status"}`)})
	var mu sync.Mutex
	var evs []Event
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f, Committed: 2,
		OnEvent: func(e Event) { mu.Lock(); evs = append(evs, e); mu.Unlock() },
		CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
			<-ctx.Done()
			return PermissionResult{}, ctx.Err()
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	mu.Lock()
	defer mu.Unlock()
	if len(evs) != 1 || evs[0].Kind != EventPermission || evs[0].Seq != 1 || evs[0].Permission.RequestID != "A" {
		t.Fatalf("events at New: %+v", evs)
	}
}

// A request answered before the attach comes back from the journal as
// Settled history; one still pending at attach does not.
func TestReattachSettledRequestIsHistory(t *testing.T) {
	f := newFakeKept(keeper.Snapshot{Running: true, LastSeq: 5, Pending: []keeper.Pending{{RequestID: "B", Seq: 4}}},
		[]transport.Line{out(1, askA), in(2, answer), done(3, 2), out(4, askB), out(5, `{"type":"system","subtype":"status"}`)})
	var mu sync.Mutex
	var evs []Event
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := New(ctx, Config{Process: f,
		OnEvent: func(e Event) { mu.Lock(); evs = append(evs, e); mu.Unlock() },
		CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ PermissionContext) (PermissionResult, error) {
			<-ctx.Done()
			return PermissionResult{}, ctx.Err()
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Detach()
	mu.Lock()
	defer mu.Unlock()
	got := map[string]bool{}
	for _, e := range evs {
		if e.Kind == EventPermission {
			got[e.Permission.RequestID] = e.Settled
		}
	}
	if s, ok := got["A"]; !ok || !s {
		t.Fatalf("A (answered) not settled history: %v", got)
	}
	if s, ok := got["B"]; !ok || s {
		t.Fatalf("B (pending) marked settled: %v", got)
	}
}
