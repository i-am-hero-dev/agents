package agent

import (
	"errors"
	"fmt"
	"time"
)

// ErrNotKept: the hook given to EventLog.Keep failed for longer than its
// patience. The log shows nothing any more and the session is over.
var ErrNotKept = errors.New("agent: an event could not be kept")

const (
	keepPatience  = time.Minute
	keepFirstWait = 100 * time.Millisecond
	keepMaxWait   = 5 * time.Second
)

type keeping struct {
	keep     func(Event) error
	patience time.Duration
	lost     func(error)
}

// Keep has keep see every event, numbered, before anybody can read it from
// the log, so a caller can write it somewhere durable. Call it before the
// first Append. Appends then run one at a time, each waiting for keep, so
// whatever produces the events waits with it. keep must not call the log or
// the session, and a call of it that never returns is not cut short.
//
// A failed call is tried again with the same event, so a hook that wrote it
// and still failed sees its Seq twice, and one that gave up may hold an event
// that was never shown. An event that Reserve drops never reaches the hook:
// the followers get a gap for it. After patience (0: one minute) of failures
// the log keeps and shows nothing more: that event and every later one are
// dropped, Err returns an error wrapping ErrNotKept, Follow channels close,
// Follow returns that error once nothing is left to read, and lost (if not
// nil) is called once, on its own goroutine.
func (l *EventLog) Keep(keep func(Event) error, patience time.Duration, lost func(error)) {
	if patience <= 0 {
		patience = keepPatience
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keeping = &keeping{keep: keep, patience: patience, lost: lost}
}

// Err is why the log stopped taking events (see Keep), nil while it takes them.
func (l *EventLog) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.notKept
}

func (l *EventLog) hook() *keeping {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.keeping
}

// keepLocked gives e to the hook, without mu meanwhile; false when e must not
// be shown. Callers hold mu and keepMu.
func (l *EventLog) keepLocked(k *keeping, e Event) bool {
	l.mu.Unlock()
	err := k.try(e)
	l.mu.Lock()
	if err == nil {
		return true
	}
	l.notKept = fmt.Errorf("%w: %w", ErrNotKept, err)
	l.cond.Broadcast()
	if k.lost != nil {
		go k.lost(l.notKept)
	}
	return false
}

func (k *keeping) try(e Event) error {
	deadline := time.Now().Add(k.patience)
	for wait := keepFirstWait; ; wait = min(2*wait, keepMaxWait) {
		err := k.keep(e)
		left := time.Until(deadline)
		if err == nil || left <= 0 {
			return err
		}
		time.Sleep(min(wait, left))
	}
}
