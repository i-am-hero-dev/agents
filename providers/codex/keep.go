package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// notKept ends a session whose events cannot be kept: nobody would see what
// its turn does.
func (s *Session) notKept(error) {
	s.ops.Lock()
	defer s.ops.Unlock()
	_ = s.endLost() // Stop and Close return it
}

// endLost ends the session and stops the turn of its thread, once. It returns
// why the session ended. Callers hold ops.
func (s *Session) endLost() error {
	if !s.ended {
		s.ended = true
		s.mu.Lock()
		threadID, state := s.threadID, s.state
		s.mu.Unlock()
		if state != agent.StateClosed {
			s.disconnect(agent.StateFailed)
		}
		if threadID != "" {
			s.interruptErr = s.interruptThread(threadID)
		}
	}
	return errors.Join(s.log.Err(), s.interruptErr)
}

// interruptThread stops the running turn of a thread on a connection of its
// own: the session's one may be gone, after a call that timed out while the
// hook held up its answer.
func (s *Session) interruptThread(threadID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := dialSocket(ctx, s.config.Socket)
	if err != nil {
		return fmt.Errorf("codex: connect to interrupt: %w", err)
	}
	c := newRPC(conn, func(message, json.RawMessage) {}, func(error) {})
	defer func() {
		_ = conn.Close()
		<-c.done
	}()
	if err := c.initialize(ctx); err != nil {
		return err
	}
	var running string
	err = c.call(ctx, "thread/resume", map[string]any{"threadId": threadID}, func(raw json.RawMessage) error {
		var response struct{ Thread struct{ Turns []turn } }
		if err := json.Unmarshal(raw, &response); err != nil {
			return err
		}
		for _, t := range response.Thread.Turns {
			if t.Status == "inProgress" {
				running = t.ID
			}
		}
		return nil
	})
	if err != nil || running == "" {
		return err
	}
	return c.call(ctx, "turn/interrupt", map[string]string{"threadId": threadID, "turnId": running}, nil)
}

func (c *rpc) initialize(ctx context.Context) error {
	if err := c.call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "agents", "version": Version},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, nil); err != nil {
		return err
	}
	return c.write(ctx, map[string]string{"method": "initialized"})
}
