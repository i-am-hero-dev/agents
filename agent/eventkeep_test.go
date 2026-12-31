package agent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestKeptBeforeItIsSeen(t *testing.T) {
	l := NewEventLog(0, 0)
	var kept []int64
	l.Keep(func(_ context.Context, e Event) error {
		if seen, _ := l.Since(e.Seq - 1); len(seen) != 0 {
			t.Errorf("event %d is readable before the hook returned", e.Seq)
		}
		kept = append(kept, e.Seq)
		return nil
	}, 0, nil)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { l.Append(Event{Kind: EventText}) })
	}
	wg.Wait()
	if len(kept) != 20 {
		t.Fatalf("the hook saw %d events, want 20", len(kept))
	}
	for i, seq := range kept {
		if seq != int64(i+1) {
			t.Fatalf("hook saw %v, want the seqs in order", kept)
		}
	}
	events, err := l.Since(0)
	if err != nil || len(events) != 20 {
		t.Fatalf("log has %d events, err %v", len(events), err)
	}
}

func TestKeepTriesAgain(t *testing.T) {
	l := NewEventLog(0, 0)
	calls := 0
	l.Keep(func(context.Context, Event) error {
		if calls++; calls < 3 {
			return errors.New("disk full")
		}
		return nil
	}, 5*time.Second, nil)
	if e := l.Append(Event{Kind: EventText}); e.Seq != 1 || calls != 3 || l.Err() != nil {
		t.Fatalf("seq %d after %d calls, err %v", e.Seq, calls, l.Err())
	}
}

func TestNotKept(t *testing.T) {
	l := NewEventLog(0, 0)
	full := errors.New("disk full")
	fail, calls := false, 0
	lost := make(chan error, 2)
	l.Keep(func(context.Context, Event) error {
		calls++
		if fail {
			return full
		}
		return nil
	}, 50*time.Millisecond, func(err error) { lost <- err })
	l.Append(Event{Kind: EventText, Text: "kept"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	followed, err := l.Follow(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	fail = true
	if e := l.Append(Event{Kind: EventText, Text: "not kept"}); e.Seq != 0 {
		t.Fatalf("seq %d for an event that was not kept", e.Seq)
	}
	before := calls
	l.Append(Event{Kind: EventText, Text: "after"})
	if calls != before {
		t.Fatal("the hook is asked again after the log gave up")
	}
	var got []string
	for e := range followed {
		got = append(got, e.Text)
	}
	if len(got) != 1 || got[0] != "kept" || l.Last() != 1 || ctx.Err() != nil {
		t.Fatalf("followed %v, last %d, ctx %v", got, l.Last(), ctx.Err())
	}
	if _, err := l.Follow(ctx, 1); !errors.Is(err, ErrNotKept) {
		t.Fatalf("Follow with nothing left = %v", err)
	}
	if err := <-lost; !errors.Is(err, ErrNotKept) || !errors.Is(err, full) || !errors.Is(l.Err(), full) {
		t.Fatalf("lost with %v, Err %v", err, l.Err())
	}
}
