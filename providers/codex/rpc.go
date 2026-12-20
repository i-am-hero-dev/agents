package codex

import (
	"context"
	"encoding/json"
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
}

func newRPC(s *socket, read func(message, json.RawMessage), closed func(error)) *rpc {
	c := &rpc{s: s, done: make(chan struct{}), pending: make(map[string]func(message) error)}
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
			if msg.Method != "" {
				read(msg, raw)
				continue
			}
			c.mu.Lock()
			f := c.pending[string(msg.ID)]
			delete(c.pending, string(msg.ID))
			c.mu.Unlock()
			if f != nil {
				_ = f(msg)
			}
		}
	}()
	return c
}

func (c *rpc) call(ctx context.Context, method string, params any, apply func(json.RawMessage) error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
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
	defer func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}()
	if err := c.write(ctx, map[string]any{"id": c.next, "method": method, "params": params}); err != nil {
		_ = c.s.Close()
		return err
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = c.s.Close() // outcome may be unknown; recover through a snapshot
		return ctx.Err()
	case <-c.done:
		return fmt.Errorf("codex: connection lost awaiting %s", method)
	}
}

func (c *rpc) write(ctx context.Context, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return c.s.write(ctx, 1, b)
}
