package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrGap: the events after the asked seq are no longer in the log. The UI
// should reload the conversation (history from the transcript) and follow
// from EventLog.Last.
var ErrGap = errors.New("agent: events are gone from the log")

// GapError says which events are gone. errors.Is(err, ErrGap) is true.
type GapError struct {
	After  int64 // the seq asked for
	Oldest int64 // the oldest seq still in the log
}

func (e *GapError) Error() string {
	return fmt.Sprintf("agent: events after seq %d are gone, the log starts at %d", e.After, e.Oldest)
}

func (e *GapError) Is(target error) bool { return target == ErrGap }

// ErrLogClosed is returned by Follow on a closed log.
var ErrLogClosed = errors.New("agent: event log is closed")

// EventLog numbers a session's events and keeps the newest of them, bounded
// by count and by size, so a UI that reconnects can catch up from the last
// seq it saw. Safe for concurrent use.
type EventLog struct {
	maxCount int
	maxBytes int

	mu     sync.Mutex
	cond   *sync.Cond // broadcast on Append and Close
	events []Event    // oldest first
	sizes  []int
	bytes  int
	next   int64 // seq of the next event
	closed bool
	seen   map[EventKind]bool // every kind ever appended (Seen)

	// Reserve: seqs below reserved are recorded as taken (see Reserve).
	reserveFn func(next int64) error
	block     int64
	reserved  int64
	reserving bool  // a reserveFn call runs (mu is released meanwhile)
	lastPub   int64 // seq of the newest event ever published (0: none)
	skipped   bool  // a seq was skipped after a failed reservation

	// Keep (eventkeep.go): keepMu makes the hook see events in seq order.
	keepMu  sync.Mutex
	keeping *keeping
	notKept error
	// The time spent keeping, see KeepTime.
	kept      time.Duration
	keptSince time.Time
}

// NewEventLog keeps at most maxCount events and about maxBytes of them
// (the newest event is always kept). Zero means a default: 10000 events,
// 8 MiB.
func NewEventLog(maxCount, maxBytes int) *EventLog {
	if maxCount <= 0 {
		maxCount = 10000
	}
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	l := &EventLog{maxCount: maxCount, maxBytes: maxBytes, next: 1}
	l.cond = sync.NewCond(&l.mu)
	return l
}

// ResumeAt makes the next event get seq next. A host that reloads a session
// after its own restart calls it before the first Append, so seqs a UI saw
// before are not reused. It does nothing once events were appended.
func (l *EventLog) ResumeAt(next int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.events) == 0 && next > l.next {
		l.next = next
	}
}

// Reserve makes the log record its seqs before it hands them out, so they
// are never handed out twice, even after a crash: before an event would get
// a seq at or past the last bound recorded, Append calls fn(next) with a new
// bound block seqs ahead, and a host that reloads the session resumes at
// that bound (ResumeAt). fn runs without the log's lock but holds up the
// Append, so it must not wait on whatever called Append; it runs once per
// block events. When fn fails the event is dropped, not numbered (a seq that
// is not recorded could be handed out again after a crash), and the log
// skips that seq and forgets what it kept, at once and under the same lock:
// every cursor from before gets a *GapError (a follower's channel closes)
// and the UI reloads history instead of missing the event without knowing.
// The next Append tries to reserve again. A log with a hook (Keep) drops and
// forgets nothing: the reservation is tried again like the hook.
func (l *EventLog) Reserve(block int64, fn func(next int64) error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reserveFn, l.block, l.reserved = fn, max(block, 1), 0
}

// reserveLocked records a new bound when the next seq reaches the last one;
// false when that failed. Callers hold mu; it may release and retake it.
func (l *EventLog) reserveLocked() bool {
	for l.reserveFn != nil && l.next >= l.reserved && !l.closed {
		if l.reserving { // another Append records it: wait for that
			l.cond.Wait()
			continue
		}
		l.reserving = true
		fn, bound := l.reserveFn, l.next+l.block
		l.mu.Unlock()
		err := fn(bound)
		l.mu.Lock()
		l.reserving = false
		l.cond.Broadcast()
		if err != nil {
			return false
		}
		l.reserved = max(l.reserved, bound)
	}
	return true
}

// Append numbers e, stores it and wakes the followers. It returns e with Seq
// (and Time, if it was zero) set. Appending to a closed log drops e. An event
// that was not kept (see Keep) is dropped too and returns with Seq 0.
func (l *EventLog) Append(e Event) Event {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	k := l.hook()
	if k != nil {
		l.keepMu.Lock()
		defer l.keepMu.Unlock()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.notKept != nil {
		return e
	}
	if k == nil && !l.reserveLocked() {
		// Seq stays 0: e is not published. Skip its seq (never handed out,
		// so no reservation is needed) and drop what the log keeps, so
		// every cursor from before is a gap now, with or without a later
		// Append, and wake the followers to see it.
		l.next++
		l.skipped = true
		l.events, l.sizes, l.bytes = nil, nil, 0
		l.cond.Broadcast()
		return e
	}
	if l.closed {
		return e
	}
	e.Seq = l.next
	if k != nil && !l.keepLocked(k, e) {
		e.Seq = 0
		return e
	}
	l.next++
	l.lastPub, l.skipped = e.Seq, false
	if l.seen == nil {
		l.seen = map[EventKind]bool{}
	}
	l.seen[e.Kind] = true
	n := e.size()
	l.events = append(l.events, e)
	l.sizes = append(l.sizes, n)
	l.bytes += n
	drop := 0
	for len(l.events)-drop > 1 && (len(l.events)-drop > l.maxCount || l.bytes > l.maxBytes) {
		l.bytes -= l.sizes[drop]
		drop++
	}
	if drop > 0 {
		l.events = append([]Event(nil), l.events[drop:]...)
		l.sizes = append([]int(nil), l.sizes[drop:]...)
	}
	l.cond.Broadcast()
	return e
}

// Seen reports whether an event of this kind was ever appended, also one
// the log no longer keeps.
func (l *EventLog) Seen(kind EventKind) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seen[kind]
}

// Last is the seq of the newest event, 0 when there is none yet. It is the
// cursor to hand to a client: after a failed reservation it stays at the
// newest published event, never at a skipped seq that a restart could give
// to a new event. (A client that follows from it gets a *GapError until an
// event is published again, so it reloads.)
func (l *EventLog) Last() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.skipped {
		return l.lastPub
	}
	return l.next - 1
}

// Tail is the cursor the log itself can follow from right now: the seq
// before the next one, a skipped seq included. For a host's own watcher,
// which never hands it out to a client.
func (l *EventLog) Tail() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.next - 1
}

// Since returns the events with Seq > after, oldest first. after = 0 asks
// for everything since the start; a *GapError means some of those events
// were dropped.
func (l *EventLog) Since(after int64) ([]Event, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sinceLocked(after)
}

func (l *EventLog) sinceLocked(after int64) ([]Event, error) {
	if after >= l.next-1 {
		return nil, nil
	}
	oldest := l.next - int64(len(l.events))
	if after+1 < oldest {
		return nil, &GapError{After: after, Oldest: oldest}
	}
	i := int(after + 1 - oldest)
	return append([]Event(nil), l.events[i:]...), nil
}

// Follow replays the events after seq after, then streams new ones as they
// are appended. The channel closes when ctx ends, the log closes or stops
// taking events (see Keep), or the
// reader fell so far behind that the next event is gone: then call Follow
// again with the last seq read, which returns the *GapError. A gap at the
// start is returned at once.
func (l *EventLog) Follow(ctx context.Context, after int64) (<-chan Event, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, ErrLogClosed
	}
	if l.notKept != nil && after >= l.next-1 {
		l.mu.Unlock()
		return nil, l.notKept // nothing is left and nothing comes
	}
	if _, err := l.sinceLocked(after); err != nil {
		l.mu.Unlock()
		return nil, err
	}
	l.mu.Unlock()

	ch := make(chan Event)
	stop := context.AfterFunc(ctx, func() {
		l.mu.Lock()
		l.cond.Broadcast()
		l.mu.Unlock()
	})
	go func() {
		defer close(ch)
		defer stop()
		cursor := after
		for {
			l.mu.Lock()
			for cursor >= l.next-1 && !l.closed && l.notKept == nil && ctx.Err() == nil {
				l.cond.Wait()
			}
			batch, err := l.sinceLocked(cursor)
			closed := l.closed || l.notKept != nil
			l.mu.Unlock()
			if err != nil || ctx.Err() != nil {
				return
			}
			for _, e := range batch {
				select {
				case ch <- e:
					cursor = e.Seq
				case <-ctx.Done():
					return
				}
			}
			if closed && len(batch) == 0 {
				return
			}
		}
	}()
	return ch, nil
}

// Close ends every Follow (after it has sent what is already in the log) and
// makes later Appends no-ops.
func (l *EventLog) Close() {
	l.mu.Lock()
	l.closed = true
	l.cond.Broadcast()
	l.mu.Unlock()
}
