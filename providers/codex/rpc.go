package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("codex RPC %d: %s", e.Code, e.Message) }

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

// The session serializes outbound operations. The reader applies RPC results
// inline so replay and events cannot overtake the attachment snapshot.
type rpc struct {
	s       *socket
	done    chan struct{}
	mu      sync.Mutex
	next    int
	pending map[string]func(message) error
	// For a session with a hook (Config.Keep), which holds up the reader.
	keeps bool
	lost  func() bool   // the log stopped taking events: dispatch nothing more
	spent time.Duration // dispatching, without the dispatch that runs now
	since time.Time     // start of the dispatch that runs now, zero between them
	// left is closed once the call that its caller gave up on is over, see settle.
	left chan struct{}
}

// callLimit is how long the daemon has to answer.
var callLimit = 30 * time.Second

func newRPC(s *socket, read func(message, json.RawMessage), closed func(error), opts ...func(*rpc)) *rpc {
	c := &rpc{s: s, done: make(chan struct{}), pending: make(map[string]func(message) error)}
	for _, o := range opts {
		o(c)
	}
	go func() {
		defer close(c.done)
		defer c.s.Close()
		for {
			raw, err := c.s.read()
			if err != nil {
				closed(err)
				return
			}
			var msg message
			if err := json.Unmarshal(raw, &msg); err != nil {
				closed(err)
				return
			}
			if c.lost != nil && c.lost() {
				return
			}
			c.mu.Lock()
			c.since = time.Now()
			c.mu.Unlock()
			c.dispatch(msg, raw, read)
			c.mu.Lock()
			c.spent += time.Since(c.since)
			c.since = time.Time{}
			c.mu.Unlock()
			if c.lost != nil && c.lost() { // it was lost on this one: close now, not at the next
				return
			}
		}
	}()
	return c
}

func (c *rpc) dispatch(msg message, raw json.RawMessage, read func(message, json.RawMessage)) {
	if msg.Method != "" {
		read(msg, raw)
		return
	}
	c.mu.Lock()
	f := c.pending[string(msg.ID)]
	delete(c.pending, string(msg.ID))
	c.mu.Unlock()
	if f != nil {
		_ = f(msg)
	}
}

// heldUp is how long the reader has spent on what it read; 0 without a hook.
func (c *rpc) heldUp() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.keeps {
		return 0
	}
	if c.since.IsZero() {
		return c.spent
	}
	return c.spent + time.Since(c.since)
}

func (c *rpc) call(ctx context.Context, method string, params any, apply func(json.RawMessage) error) error {
	c.next++
	key := fmt.Sprint(c.next)
	done := make(chan error, 1)
	c.mu.Lock()
	c.pending[key] = func(msg message) error {
		var err error
		if msg.Error != nil {
			err = msg.Error
		} else if apply != nil {
			err = apply(msg.Result)
		}
		done <- err
		return err
	}
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}
	writing, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	start, held := time.Now(), c.heldUp()
	if err := c.write(writing, map[string]any{"id": c.next, "method": method, "params": params}); err != nil {
		if !c.keeps || !errors.Is(err, errNotSent) {
			_ = c.s.Close()
		}
		forget()
		return err
	}
	err, over := c.await(ctx.Done(), method, done, start, held)
	switch {
	case over:
		forget()
		return err
	case !c.keeps:
		_ = c.s.Close() // outcome may be unknown; recover through a snapshot
		forget()
	default:
		// The reply is still applied when it comes, and the daemon's time still runs.
		left := make(chan struct{})
		c.left = left
		go func() {
			defer close(left)
			defer forget()
			c.await(nil, method, done, start, held)
		}()
	}
	return ctx.Err()
}

// settle waits for the reply of a call that was given up, so that the state is what the
// daemon's is. Callers make one call at a time.
func (c *rpc) settle(ctx context.Context) error {
	if c == nil || c.left == nil {
		return nil
	}
	select {
	case <-c.left:
		c.left = nil
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// await waits for a reply until the daemon's time is over, which closes the connection;
// over is false when stop came first. Time that the hook holds the reader is not counted.
func (c *rpc) await(stop <-chan struct{}, method string, done <-chan error, start time.Time, held time.Duration) (err error, over bool) {
	limit := time.NewTimer(callLimit)
	defer limit.Stop()
	for {
		select {
		case err := <-done:
			return err, true
		case <-limit.C:
			if left := callLimit - time.Since(start) + c.heldUp() - held; left > 0 {
				limit.Reset(left)
				continue
			}
			_ = c.s.Close() // outcome may be unknown; recover through a snapshot
			return context.DeadlineExceeded, true
		case <-stop:
			return nil, false
		case <-c.done:
			return fmt.Errorf("codex: connection lost awaiting %s", method), true
		}
	}
}

func (c *rpc) write(ctx context.Context, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return c.s.write(ctx, 1, b)
}
