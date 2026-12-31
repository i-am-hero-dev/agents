package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestNotKept_ALateSuccess(t *testing.T) {
	l := NewEventLog(0, 0)
	l.Keep(func(context.Context, Event) error {
		time.Sleep(100 * time.Millisecond)
		return nil
	}, 20*time.Millisecond, nil)
	if e := l.Append(Event{Kind: EventText}); e.Seq != 0 || l.Last() != 0 || !errors.Is(l.Err(), ErrNotKept) {
		t.Fatalf("seq %d, last %d, err %v", e.Seq, l.Last(), l.Err())
	}
}

func TestNotKept_AHookThatHangs(t *testing.T) {
	l := NewEventLog(0, 0)
	hang, told := make(chan struct{}), make(chan struct{})
	defer close(hang)
	l.Keep(func(ctx context.Context, _ Event) error {
		context.AfterFunc(ctx, func() { close(told) })
		<-hang
		return nil
	}, 20*time.Millisecond, nil)
	start := time.Now()
	l.Append(Event{Kind: EventText})
	if !errors.Is(l.Err(), context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("after %s: %v", time.Since(start), l.Err())
	}
	select {
	case <-told:
	case <-time.After(time.Second):
		t.Fatal("the context of the hook did not end")
	}
}

func TestKeep_PatienceIsCapped(t *testing.T) {
	l := NewEventLog(0, 0)
	var left time.Duration
	l.Keep(func(ctx context.Context, _ Event) error {
		until, _ := ctx.Deadline()
		left = time.Until(until)
		return nil
	}, time.Hour, nil)
	l.Append(Event{Kind: EventText})
	if left <= 0 || left > time.Minute {
		t.Fatalf("patience %s", left)
	}
}

func TestKeep_ReservationTriesAgain(t *testing.T) {
	l := NewEventLog(0, 0)
	reserved := 0
	l.Reserve(1, func(int64) error {
		if reserved++; reserved == 2 {
			return errors.New("disk full")
		}
		return nil
	})
	var kept []int64
	l.Keep(func(_ context.Context, e Event) error { kept = append(kept, e.Seq); return nil }, 5*time.Second, nil)
	l.Append(Event{Kind: EventText})
	l.Append(Event{Kind: EventText})
	events, err := l.Since(0)
	if err != nil || len(events) != 2 || len(kept) != 2 || kept[1] != 2 || reserved != 3 {
		t.Fatalf("events %d, kept %v, reserved %d times, err %v", len(events), kept, reserved, err)
	}
}

func TestKeep_ReservationFails(t *testing.T) {
	l := NewEventLog(0, 0)
	full := errors.New("disk full")
	var fail error
	l.Reserve(1, func(int64) error { return fail })
	calls := 0
	l.Keep(func(context.Context, Event) error { calls++; return nil }, 50*time.Millisecond, nil)
	l.Append(Event{Kind: EventText})
	fail = full
	if e := l.Append(Event{Kind: EventText}); e.Seq != 0 || calls != 1 {
		t.Fatalf("seq %d, hook asked %d times", e.Seq, calls)
	}
	events, err := l.Since(0)
	if err != nil || len(events) != 1 || !errors.Is(l.Err(), ErrNotKept) || !errors.Is(l.Err(), full) {
		t.Fatalf("history %d, %v, Err %v", len(events), err, l.Err())
	}
}

func TestNotKept_AHookThatPanics(t *testing.T) {
	l := NewEventLog(0, 0)
	l.Keep(func(context.Context, Event) error { panic("boom") }, 20*time.Millisecond, nil)
	if e := l.Append(Event{Kind: EventText}); e.Seq != 0 || !errors.Is(l.Err(), ErrNotKept) {
		t.Fatalf("seq %d, err %v", e.Seq, l.Err())
	}
}

func TestKeepTime(t *testing.T) {
	log := NewEventLog(0, 0)
	var during time.Duration
	log.Keep(func(context.Context, Event) error {
		time.Sleep(20 * time.Millisecond)
		during = log.KeepTime()
		return nil
	}, 0, nil)
	log.Append(Event{Kind: EventText})
	after := log.KeepTime()
	time.Sleep(20 * time.Millisecond)
	if during < 20*time.Millisecond || after < during || log.KeepTime() != after {
		t.Fatalf("during %v, after %v, later %v", during, after, log.KeepTime())
	}
}
