package agent

import (
	"context"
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
	keep     func(context.Context, Event) error
	patience time.Duration
	lost     func(error)
}

// Keep has keep see every event, numbered, before anybody can read it from
// the log, so a caller can write it somewhere durable. Call it before the
// first Append. Appends then run one at a time, each waiting for keep, so
// whatever produces the events waits with it. keep must not call the log or
// the session.
//
// keep has patience (0 or more than a minute: one minute) for one event, the
// reservation of its seq included (see Reserve), and gets a context that ends
// with it. A call that has not returned by then is left to itself, and what it
// returns later counts for nothing.
//
// A failed call is tried again with the same event, so a hook that wrote it
// and still failed sees its Seq twice, and one that gave up may hold an event
// that was never shown. After patience of failures the log keeps and shows
// nothing more: that event and every later one are dropped, what it kept
// before stays, Err returns an error wrapping ErrNotKept, Follow channels close,
// Follow returns that error once nothing is left to read, and lost (if not
// nil) is called once, on its own goroutine.
func (l *EventLog) Keep(keep func(context.Context, Event) error, patience time.Duration, lost func(error)) {
	if patience <= 0 || patience > keepPatience {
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

// KeepTime is how long the log has spent keeping events, the one it keeps now
// included. A caller with a deadline for something that waits behind an Append
// can give it that time on top.
func (l *EventLog) KeepTime() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.keptSince.IsZero() {
		return l.kept
	}
	return l.kept + time.Since(l.keptSince)
}

// keepLocked reserves e's seq and gives e to the hook, without mu meanwhile;
// false when e must not be shown. Callers hold mu and keepMu.
func (l *EventLog) keepLocked(k *keeping, e Event) bool {
	l.keptSince = time.Now()
	l.mu.Unlock()
	err := k.try(func(ctx context.Context) error {
		if err := l.reserveKept(e.Seq); err != nil {
			return fmt.Errorf("reserve seq %d: %w", e.Seq, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return k.keep(ctx, e)
	})
	l.mu.Lock()
	l.kept, l.keptSince = l.kept+time.Since(l.keptSince), time.Time{}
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

// reserveKept is reserveLocked for a log with a hook, where keepMu lets one
// Append run at a time: a failure drops nothing, it is tried again.
func (l *EventLog) reserveKept(seq int64) error {
	l.mu.Lock()
	fn, bound, due := l.reserveFn, seq+l.block, l.reserveFn != nil && seq >= l.reserved
	l.mu.Unlock()
	if !due {
		return nil
	}
	if err := fn(bound); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reserved = max(l.reserved, bound)
	return nil
}

// try runs op until it succeeds, for at most the patience: it does not wait
// for a call that outlives it.
func (k *keeping) try(op func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), k.patience)
	defer cancel()
	var last error
	for wait := keepFirstWait; ; wait = min(2*wait, keepMaxWait) {
		done := make(chan error, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					done <- fmt.Errorf("the hook panicked: %v", r)
				}
			}()
			done <- op(ctx)
		}()
		select {
		case err := <-done:
			if err == nil && ctx.Err() == nil {
				return nil
			}
			last = errors.Join(err, ctx.Err())
		case <-ctx.Done():
			return errors.Join(last, ctx.Err())
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return last
		}
	}
}
