package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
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
	keeps  bool
	lost   func() bool          // the log stopped taking events: take nothing more
	heldUp func() time.Duration // the time spent keeping so far
	// gate is held while another goroutine keeps an event: the reader then takes no further
	// message. One that it was already reading is applied after that, under the session lock.
	gate    sync.Mutex
	taken   atomic.Int64 // messages taken off the connection
	revoked atomic.Bool  // the daemon sends nothing more on it: the reader ends
	// left is closed once the call that its caller gave up on is over, see settle.
	left chan struct{}
}

// callLimit is how long the daemon has to answer.
var callLimit = 30 * time.Second

func newRPC(s *socket, read func(message, json.RawMessage), closed func(error), opts ...func(*rpc)) *rpc {
	c := &rpc{s: s, done: make(chan struct{}), pending: make(map[string]func(message) error),
		lost: func() bool { return false }, heldUp: func() time.Duration { return 0 }}
	for _, o := range opts {
		o(c)
	}
	go func() {
		defer close(c.done)
		defer c.s.Close()
		for {
			// Wait for a message without taking it, then for whoever keeps an event.
			if _, err := c.s.reader.Peek(1); err != nil {
				closed(err)
				return
			}
			c.gate.Lock()
			c.gate.Unlock() //nolint:staticcheck // the gate is only waited for
			if c.lost() {
				return
			}
			raw, err := c.s.read()
			if err != nil {
				closed(err)
				return
			}
			c.taken.Add(1)
			var msg message
			if err := json.Unmarshal(raw, &msg); err != nil {
				closed(err)
				return
			}
			if c.lost() {
				return
			}
			c.dispatch(msg, raw, read)
			if c.lost() || c.revoked.Load() { // close now, not at the next message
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
			if err, _ := c.await(nil, method, done, start, held); errors.Is(err, context.DeadlineExceeded) {
				<-c.done // so that whoever settles finds the connection gone
			}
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
// over is false when stop came first. The one limit runs from start; keeping is not counted.
func (c *rpc) await(stop <-chan struct{}, method string, done <-chan error, start time.Time, held time.Duration) (err error, over bool) {
	rest := func() time.Duration { return callLimit - time.Since(start) + c.heldUp() - held }
	limit := time.NewTimer(rest())
	defer limit.Stop()
	for {
		select {
		case err := <-done:
			return err, true
		case <-limit.C:
			if left := rest(); left > 0 {
				limit.Reset(left)
				continue
			}
			_ = c.s.Close() // outcome may be unknown; recover through a snapshot
			return context.DeadlineExceeded, true
		case <-stop:
			return nil, false
		case <-c.done:
			select {
			case err := <-done: // the reply that ended the reader
				return err, true
			default:
				return fmt.Errorf("codex: connection lost awaiting %s", method), true
			}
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
