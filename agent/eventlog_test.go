package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func recv(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatal("channel closed")
		}
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return Event{}
}

func closed(t *testing.T, ch <-chan Event) {
	t.Helper()
	select {
	case e, ok := <-ch:
		if ok {
			t.Fatalf("got %+v, want a closed channel", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("channel not closed")
	}
}

// TestEventLog_ReplayFromSeq (scenario S2): a UI that saw seq 25 of 40 gets
// 26..40 replayed in order, then live events; a seq older than the log is a
// gap.
func TestEventLog_ReplayFromSeq(t *testing.T) {
	l := NewEventLog(30, 0)
	for i := 1; i <= 40; i++ {
		if e := l.Append(Event{Kind: EventText, Text: fmt.Sprint("m", i)}); e.Seq != int64(i) {
			t.Fatalf("seq %d for event %d", e.Seq, i)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := l.Follow(ctx, 25)
	if err != nil {
		t.Fatal(err)
	}
	for want := int64(26); want <= 40; want++ {
		if e := recv(t, ch); e.Seq != want || e.Text != fmt.Sprint("m", want) {
			t.Fatalf("replay: got %d %q, want %d", e.Seq, e.Text, want)
		}
	}
	l.Append(Event{Kind: EventText, Text: "live"})
	if e := recv(t, ch); e.Seq != 41 || e.Text != "live" {
		t.Fatalf("live: %+v", e)
	}

	// The log keeps 30 events: 12..41. Seq 10 asks for 11, which is gone.
	_, err = l.Follow(ctx, 10)
	var gap *GapError
	if !errors.Is(err, ErrGap) || !errors.As(err, &gap) || gap.After != 10 || gap.Oldest != 12 {
		t.Fatalf("Follow(10) = %v", err)
	}
	if _, err := l.Since(10); !errors.Is(err, ErrGap) {
		t.Fatalf("Since(10) = %v", err)
	}
	if evs, err := l.Since(11); err != nil || len(evs) != 30 || evs[0].Seq != 12 {
		t.Fatalf("Since(11) = %d events, %v", len(evs), err)
	}
	if !strings.Contains(gap.Error(), "after seq 10") {
		t.Error(gap.Error())
	}
	t.Logf("replayed 26..40, live 41, gap from 10: %v", err)
}

func TestEventLogBoundBySize(t *testing.T) {
	l := NewEventLog(0, 1000)
	big := strings.Repeat("x", 300)
	for range 10 {
		l.Append(Event{Kind: EventText, Text: big})
	}
	evs, err := l.Since(l.Last() - 1)
	if err != nil || len(evs) != 1 {
		t.Fatal(evs, err)
	}
	if _, err := l.Since(0); !errors.Is(err, ErrGap) {
		t.Fatalf("Since(0) after trimming = %v", err)
	}
	if l.bytes > 1000 {
		t.Errorf("bytes = %d", l.bytes)
	}
	// One event bigger than the bound is still kept.
	l.Append(Event{Kind: EventText, Text: strings.Repeat("y", 5000)})
	if evs, _ := l.Since(l.Last() - 1); len(evs) != 1 || len(evs[0].Text) != 5000 {
		t.Fatal("newest event dropped")
	}
	if ev := (&Event{Tool: &ToolCall{Output: big}, Approval: &Approval{Message: big}, Turn: &TurnResult{Text: big}}); ev.size() < 900 {
		t.Errorf("size = %d", ev.size())
	}
	if ev := (&Event{Task: &Task{Description: big, Summary: big}, Agent: &AgentRef{ID: big}}); ev.size() < 3*len(big) {
		t.Errorf("task size = %d", ev.size())
	}
}

func TestEventLogFollowEnds(t *testing.T) {
	l := NewEventLog(3, 0)
	l.Append(Event{Kind: EventText})

	// ctx cancel closes the channel.
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := l.Follow(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	closed(t, ch)

	// A reader that falls behind the log gets a closed channel, then a gap.
	ch, err = l.Follow(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if e := recv(t, ch); e.Seq != 1 {
		t.Fatal(e)
	}
	for range 10 { // the reader does not read: seq 2.. drop out
		l.Append(Event{Kind: EventText})
	}
	// It may still get the batch it copied before falling behind (in order,
	// no holes); then the channel ends, and following on from the last seq
	// it read is a gap.
	last := int64(1)
	for e := range ch {
		if e.Seq != last+1 {
			t.Fatalf("got %d after %d", e.Seq, last)
		}
		last = e.Seq
	}
	if _, err := l.Follow(context.Background(), last); !errors.Is(err, ErrGap) {
		t.Fatalf("Follow(%d) after falling behind = %v (log ends at %d)", last, err, l.Last())
	}

	// Close ends a follower after it got what is left, and later Follows fail.
	ch, err = l.Follow(context.Background(), l.Last()-1)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	if e := recv(t, ch); e.Seq != l.Last() {
		t.Fatal(e)
	}
	closed(t, ch)
	if _, err := l.Follow(context.Background(), 0); !errors.Is(err, ErrLogClosed) {
		t.Fatal(err)
	}
	if e := l.Append(Event{}); e.Seq != 0 {
		t.Fatal("append after close numbered an event")
	}
}

func TestEventLogResumeAt(t *testing.T) {
	l := NewEventLog(0, 0)
	l.ResumeAt(100)
	if e := l.Append(Event{}); e.Seq != 100 {
		t.Fatalf("seq %d", e.Seq)
	}
	l.ResumeAt(500) // too late: ignored
	if e := l.Append(Event{}); e.Seq != 101 {
		t.Fatalf("seq %d", e.Seq)
	}
	// A UI that saw seq 50 in the previous life gets a gap, not seqs reused.
	if _, err := l.Since(50); !errors.Is(err, ErrGap) {
		t.Fatal(err)
	}
	if evs, err := l.Since(101); err != nil || evs != nil {
		t.Fatal(evs, err)
	}
}

func TestEventLogConcurrent(t *testing.T) {
	l := NewEventLog(0, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := l.Follow(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				l.Append(Event{Kind: EventText})
			}
		}()
	}
	for want := int64(1); want <= 800; want++ {
		if e := recv(t, ch); e.Seq != want {
			t.Fatalf("got %d, want %d", e.Seq, want)
		}
	}
	wg.Wait()
}

func TestEventJSONRoundTrip(t *testing.T) {
	e := Event{
		Seq: 7, Time: time.Date(2026, 12, 18, 1, 2, 3, 0, time.UTC), Kind: EventApproval,
		Text: "t", Steer: true, Resumed: true, Err: "e",
		Tool:     &ToolCall{ID: "t1", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`), Output: "o", IsError: true},
		Approval: &Approval{ID: "r1", Tool: "Bash", Input: json.RawMessage(`{}`), Outcome: "deny", Message: "no"},
		Turn:     &TurnResult{IsError: true, CostUSD: 0.5, Model: "m", Text: "x"},
		Raw:      json.RawMessage(`{"type":"x"}`),
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var back Event
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e, back) {
		t.Fatalf("round trip:\n%+v\n%+v", e, back)
	}
}

// Reserve records a bound before a seq at or past it is handed out, once
// per block; a failed record is tried again at the next event.
func TestEventLogReserve(t *testing.T) {
	l := NewEventLog(0, 0)
	var calls []int64
	fail := true
	l.Reserve(3, func(next int64) error {
		calls = append(calls, next)
		if fail {
			fail = false
			return errors.New("disk full")
		}
		return nil
	})
	for range 5 {
		l.Append(Event{Kind: EventText})
	}
	// seq 1 fails to record bound 4 (and is handed out anyway); seq 2
	// records bound 5; seqs 3 and 4 need nothing; seq 5 records bound 8.
	if want := []int64{4, 5, 8}; !slices.Equal(calls, want) {
		t.Fatalf("reserve calls %v, want %v", calls, want)
	}
	l.Close()
	l.Append(Event{Kind: EventText})
	if len(calls) != 3 {
		t.Fatal("reserved on a closed log")
	}
}

// A seq that could not be reserved is never handed out; once reservation
// works again every cursor from before is a gap, so a UI reloads instead of
// missing the dropped event.
func TestEventLogReserveFailure(t *testing.T) {
	l := NewEventLog(0, 0)
	var fail atomic.Bool
	l.Reserve(1, func(int64) error {
		if fail.Load() {
			return errors.New("disk full")
		}
		return nil
	})
	if e := l.Append(Event{Kind: EventText, Text: "a"}); e.Seq != 1 {
		t.Fatalf("first seq %d", e.Seq)
	}
	ch, err := l.Follow(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	if e := l.Append(Event{Kind: EventText, Text: "dropped"}); e.Seq != 0 {
		t.Fatalf("an unreserved event got seq %d", e.Seq)
	}
	if evs, err := l.Since(l.Last() - 1); err == nil && len(evs) > 0 {
		t.Fatalf("the dropped event is in the log: %+v", evs)
	}
	fail.Store(false)
	e := l.Append(Event{Kind: EventText, Text: "c"})
	if e.Seq <= 2 {
		t.Fatalf("seq after recovery %d", e.Seq)
	}
	if _, err := l.Since(1); !errors.Is(err, ErrGap) {
		t.Fatalf("cursor from before the failure: %v, want a gap", err)
	}
	select {
	case ev, ok := <-ch:
		if ok {
			t.Fatalf("follower got %+v instead of a closed channel", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follower not closed after the dropped event")
	}
	if got, err := l.Since(e.Seq - 1); err != nil || len(got) != 1 || got[0].Text != "c" {
		t.Fatalf("from the new cursor: %v %v", got, err)
	}
}

// Two Appends at once, the first one's reservation fails and the second's
// works: the dropped event still makes the older cursor a gap.
func TestEventLogConcurrentReserveFailure(t *testing.T) {
	for range 20 {
		l := NewEventLog(0, 0)
		var calls atomic.Int32
		entered, release := make(chan struct{}), make(chan struct{})
		l.Reserve(1, func(int64) error {
			if calls.Add(1) == 2 { // the first reservation after seq 1 fails, slowly
				close(entered)
				<-release
				return errors.New("disk full")
			}
			return nil
		})
		l.Append(Event{Kind: EventText, Text: "a"}) // seq 1
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); l.Append(Event{Kind: EventText, Text: "dropped"}) }()
		<-entered
		go func() { defer wg.Done(); l.Append(Event{Kind: EventText, Text: "c"}) }() // waits for the reservation
		time.Sleep(10 * time.Millisecond)
		close(release)
		wg.Wait()
		if _, err := l.Since(1); !errors.Is(err, ErrGap) {
			evs, _ := l.Since(1)
			t.Fatalf("cursor 1 after a dropped event: %v %+v, want a gap", err, evs)
		}
	}
}

// A dropped event shows as a gap at once, with no later Append.
func TestEventLogReserveFailureGapAtOnce(t *testing.T) {
	l := NewEventLog(0, 0)
	var fail atomic.Bool
	l.Reserve(1, func(int64) error {
		if fail.Load() {
			return errors.New("disk full")
		}
		return nil
	})
	l.Append(Event{Kind: EventText})
	fail.Store(true)
	l.Append(Event{Kind: EventText})
	if _, err := l.Since(1); !errors.Is(err, ErrGap) {
		t.Fatalf("Since(1) right after the drop: %v, want a gap", err)
	}
}

// After a failed reservation the cursor a client gets (Last) is never a seq
// a restart could give to a new event.
func TestEventLogLastAfterReserveFailureSurvivesRestart(t *testing.T) {
	l := NewEventLog(0, 0)
	var recorded int64 // what the registry holds: seqs below it are taken
	var fail atomic.Bool
	l.Reserve(1, func(bound int64) error {
		if fail.Load() {
			return errors.New("disk full")
		}
		recorded = bound
		return nil
	})
	l.Append(Event{Kind: EventText, Text: "a"}) // seq 1, recorded 2
	fail.Store(true)
	l.Append(Event{Kind: EventText, Text: "dropped"}) // seq 2 skipped
	last := l.Last()
	if last >= recorded {
		t.Fatalf("Last %d is not below the recorded bound %d: a restart could reuse it", last, recorded)
	}
	// The host crashes and restarts: the log resumes at the recorded bound.
	l2 := NewEventLog(0, 0)
	l2.ResumeAt(recorded)
	e := l2.Append(Event{Kind: EventText, Text: "new"})
	if e.Seq <= last {
		t.Fatalf("new event got seq %d, not after the client's cursor %d", e.Seq, last)
	}
	if got, err := l2.Since(last); err == nil {
		for _, ev := range got {
			if ev.Seq == e.Seq {
				return // the client with the cursor Last sees the new event
			}
		}
		t.Fatalf("client cursor %d silently misses event %d: %+v", last, e.Seq, got)
	}
	// a *GapError is fine too: the client reloads
}
