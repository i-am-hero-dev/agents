// Package codex implements agent.Session over the local Codex app-server.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

const Version = "0.179.0"

var (
	// ErrNoRollout identifies a thread with no saved conversation. The caller
	// may explicitly create a new conversation after inspecting its state.
	ErrNoRollout  = errors.New("codex: thread has no saved rollout")
	ErrHistoryGap = errors.New("codex: events may have been lost while disconnected")
	ErrClosed     = errors.New("codex: session closed")
)

type Config struct {
	ID             string
	Socket         string
	Cwd            string
	ThreadID       string
	Model          string
	ApprovalPolicy string
	Sandbox        string
	// MCPServers are added to the servers of CODEX_HOME for a new thread. The
	// app-server keeps them while the thread is loaded, so a resume sends none.
	MCPServers map[string]MCPServer
	// Keep, when set, sees every event of the session before the log shows it
	// (see agent.EventLog.Keep). While it runs or fails, the session takes no
	// further message of the daemon and its calls wait. After KeepPatience (0 or
	// more than a minute: one minute) it interrupts the turn and ends, StateFailed, with an error
	// wrapping agent.ErrNotKept.
	Keep         func(context.Context, agent.Event) error `json:"-"`
	KeepPatience time.Duration
}

type Session struct {
	config Config
	log    *agent.EventLog

	ops           sync.Mutex
	mu            sync.Mutex
	rpc           *rpc
	state         agent.State
	threadID      string
	turnID        string
	turnText      string
	textItems     map[string]bool
	pending       map[string]*approval
	approvalOrder []string

	// Under ops, see endLost.
	ended        bool
	interruptErr error
}

var _ agent.Session = (*Session)(nil)

func Open(config Config) (*Session, error) {
	if config.ID == "" || !filepath.IsAbs(config.Socket) || !filepath.IsAbs(config.Cwd) {
		return nil, errors.New("codex: ID and absolute socket and workspace paths are required")
	}
	if err := checkMCPServers(config.MCPServers); err != nil {
		return nil, err
	}
	if cwd, err := filepath.EvalSymlinks(config.Cwd); err == nil {
		config.Cwd = cwd
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	s := &Session{
		config: config, log: agent.NewEventLog(0, 0), state: agent.StateIdle,
		threadID: config.ThreadID, pending: make(map[string]*approval), textItems: make(map[string]bool),
	}
	if config.Keep != nil {
		s.log.Keep(config.Keep, config.KeepPatience, s.notKept)
	}
	return s, nil
}

func (s *Session) ID() string { return s.config.ID }
func (s *Session) Capabilities() agent.Capabilities {
	return agent.Capabilities{Resume: true, Steer: true, Approvals: true, Images: true}
}
func (s *Session) Log() *agent.EventLog { return s.log }
func (s *Session) Events(ctx context.Context, after int64) (<-chan agent.Event, error) {
	return s.log.Follow(ctx, after)
}
func (s *Session) State() agent.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}
func (s *Session) ThreadID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadID
}

// Attach starts a thread or resumes Config.ThreadID on the app-server.
func (s *Session) Attach(ctx context.Context) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	return s.attach(ctx)
}

func (s *Session) attach(ctx context.Context) error {
	s.mu.Lock()
	state, current, id := s.state, s.rpc, s.threadID
	s.mu.Unlock()
	if state == agent.StateClosed {
		return ErrClosed
	}
	if err := s.log.Err(); err != nil {
		return err
	}
	if current != nil {
		if err := current.settle(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		// A late reply may have refused the thread or ended the subscription.
		attached := s.rpc == current && s.state != agent.StateIdle && !current.revoked.Load()
		s.mu.Unlock()
		if attached {
			return nil
		}
		s.disconnect(agent.StateIdle)
		<-current.done
	}
	var opts []func(*rpc)
	dial, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if s.config.Keep == nil {
		ctx = dial // one limit for the whole attach
	} else {
		// The hook may take longer than that; each call still limits the daemon.
		opts = append(opts, func(c *rpc) {
			c.keeps, c.lost, c.heldUp = true, func() bool { return s.log.Err() != nil }, s.log.KeepTime
		})
	}
	conn, err := dialSocket(dial, s.config.Socket)
	if err != nil {
		return fmt.Errorf("codex: connect: %w", err)
	}
	s.mu.Lock()
	c := newRPC(conn, s.handle, s.disconnected, opts...)
	s.rpc = c
	s.mu.Unlock()
	// ok also when the caller gave up and the reply is still to be applied.
	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
			<-c.done
		}
	}()
	if err = c.initialize(ctx); err != nil {
		return err
	}
	method, params := "thread/start", map[string]any{"cwd": s.config.Cwd}
	if id != "" {
		method = "thread/resume"
		params = map[string]any{"threadId": id}
	} else {
		if s.config.Model != "" {
			params["model"] = s.config.Model
		}
		if s.config.ApprovalPolicy != "" {
			params["approvalPolicy"] = s.config.ApprovalPolicy
		}
		if s.config.Sandbox != "" {
			params["sandbox"] = s.config.Sandbox
		}
		if len(s.config.MCPServers) > 0 {
			params["config"] = mcpConfig(s.config.MCPServers)
		}
	}
	apply := func(raw json.RawMessage) error {
		var response struct {
			Thread struct {
				ID     string
				Cwd    string
				Status struct{ Type string }
				Turns  []turn
			}
		}
		if err := json.Unmarshal(raw, &response); err != nil {
			return err
		}
		thread := response.Thread
		if thread.ID == "" || (id != "" && thread.ID != id) {
			return errors.New("codex: unexpected thread ID")
		}
		if thread.Cwd != "" && filepath.Clean(thread.Cwd) != filepath.Clean(s.config.Cwd) {
			return errors.New("codex: thread workspace differs from configured workspace")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.rpc != c {
			return errRevoked
		}
		s.state, s.threadID = agent.StateLive, thread.ID
		s.turnID = ""
		s.turnText = ""
		clear(s.textItems)
		for _, t := range thread.Turns {
			if t.Status == "inProgress" {
				s.state, s.turnID = agent.StateBusy, t.ID
			}
		}
		if thread.Status.Type == "active" {
			s.state = agent.StateBusy
		}
		if id != "" {
			s.log.Append(agent.Event{Kind: agent.EventOther, Err: ErrHistoryGap.Error(), Raw: raw})
		}
		s.log.Append(agent.Event{Kind: agent.EventStarted, Resumed: id != ""})
		return nil
	}
	err = c.call(ctx, method, params, apply)
	if err != nil {
		// Only a call that was given up leaves left set: its reply is still applied.
		ok = c.left != nil
		var rpcErr *rpcError
		if id != "" && errors.As(err, &rpcErr) && rpcErr.Code == -32600 &&
			strings.HasPrefix(rpcErr.Message, "no rollout found for thread id ") {
			return fmt.Errorf("%w: %s", ErrNoRollout, id)
		}
		return errors.Join(s.log.Err(), err)
	}
	if err := s.log.Err(); err != nil {
		return err
	}
	ok = true
	return nil
}

func (s *Session) Send(ctx context.Context, text string) error {
	return s.SendParts(ctx, []agent.Part{{Text: text}})
}

func (s *Session) SendParts(ctx context.Context, parts []agent.Part) error {
	input, text, err := convertParts(parts)
	if err != nil {
		return err
	}
	s.ops.Lock()
	defer s.ops.Unlock()
	if err := s.attach(ctx); err != nil {
		return err
	}
	// The reader waits for mu, so nothing it reads can change the turn while the
	// message is kept and shown.
	s.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.mu.Unlock()
		}
	}()
	c, threadID, turnID, state := s.rpc, s.threadID, s.turnID, s.state
	if c == nil {
		return errors.New("codex: disconnected before send")
	}
	method := "turn/start"
	if state == agent.StateBusy {
		if turnID == "" {
			return errors.New("codex: active turn ID unavailable")
		}
		method = "turn/steer"
	}
	c.gate.Lock()
	s.log.Append(agent.Event{Kind: agent.EventSent, Text: text})
	c.gate.Unlock()
	if err := s.log.Err(); err != nil {
		return err // a message that nobody can see is not sent
	}
	s.mu.Unlock()
	locked = false
	err = s.deliver(ctx, c, method, threadID, turnID, input, text)
	if err != nil && method == "turn/steer" && s.turnOver(ctx, c, turnID, err) {
		// It ended while the message was kept, before the reader could say so.
		err = s.deliver(ctx, c, "turn/start", threadID, "", input, text)
	}
	if err != nil {
		return errors.Join(s.log.Err(), err)
	}
	return nil
}

// turnOver: the daemon refused a steer and the turn it was for is not running any more.
// The turn's end may come just after the refusal, as for interrupt.
func (s *Session) turnOver(ctx context.Context, c *rpc, turnID string, err error) bool {
	var rejected *rpcError
	if s.config.Keep == nil || !errors.As(err, &rejected) || rejected.Code != -32600 {
		return false
	}
	start, held := time.Now(), c.heldUp()
	for {
		// The reader keeps the turn's end under mu, so here it is kept or lost.
		s.mu.Lock()
		same := s.rpc == c && s.turnID == turnID
		over := s.rpc == c && s.state == agent.StateLive && s.log.Err() == nil
		s.mu.Unlock()
		if !same {
			return over
		}
		if time.Since(start)-(c.heldUp()-held) > steerWait {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// steerWait is how long a refused steer waits to hear that its turn ended.
var steerWait = 5 * time.Second

// closeLimit is how long Close gives the daemon to end the turn and the subscription.
var closeLimit = 5 * time.Second

// deliver asks the daemon to take a message, as a new turn or into turnID.
func (s *Session) deliver(ctx context.Context, c *rpc, method, threadID, turnID string, input []map[string]any, text string) error {
	params := map[string]any{"threadId": threadID, "input": input}
	if method == "turn/steer" {
		params["expectedTurnId"] = turnID
	}
	return c.call(ctx, method, params, func(raw json.RawMessage) error {
		var response struct {
			Turn   turn
			TurnID string
		}
		if err := json.Unmarshal(raw, &response); err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.rpc != c {
			return errRevoked // Detach or Close came before the reply
		}
		if method == "turn/start" {
			if response.Turn.ID == "" {
				return errors.New("codex: turn/start omitted turn ID")
			}
			s.turnID, s.state = response.Turn.ID, agent.StateBusy
		}
		s.log.Append(agent.Event{Kind: agent.EventAccepted, Text: text, Steer: method == "turn/steer"})
		return s.log.Err()
	})
}

func (s *Session) Interrupt(ctx context.Context) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	if err := s.settle(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	c, threadID, turnID, state := s.rpc, s.threadID, s.turnID, s.state
	s.mu.Unlock()
	if state == agent.StateClosed {
		return ErrClosed
	}
	if state != agent.StateBusy {
		return nil
	}
	if c == nil || turnID == "" {
		return errors.New("codex: active turn unavailable")
	}
	if err := s.interrupt(ctx, c, threadID, turnID); err != nil {
		return errors.Join(s.log.Err(), err)
	}
	return nil
}

// settle waits for the reply of a call that its caller gave up on. Callers hold ops.
func (s *Session) settle(ctx context.Context) error {
	s.mu.Lock()
	c := s.rpc
	s.mu.Unlock()
	return c.settle(ctx)
}

// A newly accepted turn may become interruptible just after the RPC
// acknowledgment; a completed turn may send its terminal event just after
// the same error. Retry only the explicit rejection for this same turn.
func (s *Session) interrupt(ctx context.Context, c *rpc, threadID, turnID string) error {
	if s.config.Keep == nil { // one limit for the calls and the retries
		limited, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ctx = limited
	}
	var giveUp <-chan time.Time // from the first rejection on
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	params := map[string]string{"threadId": threadID, "turnId": turnID}
	for {
		err := c.call(ctx, "turn/interrupt", params, nil)
		var rejected *rpcError
		if !errors.As(err, &rejected) || rejected.Code != -32600 || rejected.Message != "no active turn to interrupt" {
			return err
		}
		s.mu.Lock()
		sameTurn := s.rpc == c && s.turnID == turnID
		s.mu.Unlock()
		if !sameTurn {
			return nil
		}
		if giveUp == nil {
			giveUp = time.After(5 * time.Second)
		}
		select {
		case <-ctx.Done():
			return err
		case <-giveUp:
			return err
		case <-tick.C:
		}
	}
}

// Detach closes only the client connection, so another host can attach to
// the same daemon and thread. It revokes this Session's approval controls.
func (s *Session) Detach() {
	s.ops.Lock()
	defer s.ops.Unlock()
	state := agent.StateIdle
	if s.log.Err() != nil {
		state = agent.StateFailed // the session is over, not free for the next host
	}
	s.disconnect(state)
}

func (s *Session) disconnect(state agent.State) {
	s.mu.Lock()
	c := s.rpc
	s.rpc = nil
	s.clearConnection(state)
	s.mu.Unlock()
	if c != nil {
		_ = c.s.Close()
		<-c.done
	}
}

func (s *Session) disconnected(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rpc == nil {
		return
	}
	attached := s.state == agent.StateLive || s.state == agent.StateBusy
	s.rpc = nil
	s.clearConnection(agent.StateIdle)
	if attached {
		s.log.Append(agent.Event{Kind: agent.EventExited, Err: err.Error()})
	}
}

func (s *Session) Stop(ctx context.Context) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	return s.stop(ctx)
}

func (s *Session) stop(ctx context.Context) error {
	err := s.stopAttached(ctx)
	if err != nil && s.log.Err() != nil { // lost while it stopped
		return errors.Join(s.endLost(), err)
	}
	return err
}

func (s *Session) stopAttached(ctx context.Context) error {
	if err := s.settle(ctx); err != nil && s.log.Err() == nil {
		return err
	}
	s.mu.Lock()
	c, id, turnID, state := s.rpc, s.threadID, s.turnID, s.state
	s.mu.Unlock()
	if state == agent.StateClosed {
		return ErrClosed
	}
	if s.log.Err() != nil {
		return s.endLost()
	}
	if c == nil {
		return nil
	}
	if state == agent.StateIdle {
		// No subscription to end: the attach was refused, or an unsubscribe was agreed to
		// after its caller gave up.
		s.disconnect(agent.StateIdle)
		return s.log.Err()
	}
	params := map[string]string{"threadId": id}
	if state == agent.StateBusy {
		if turnID == "" {
			return errors.New("codex: active turn ID unavailable")
		}
		eventsCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		events, err := s.Events(eventsCtx, s.log.Last())
		if err != nil {
			return err
		}
		if err := s.interrupt(ctx, c, id, turnID); err != nil {
			return err
		}
		for s.State() == agent.StateBusy {
			select {
			case _, open := <-events:
				if !open {
					if s.log.Err() != nil {
						return s.endLost()
					}
					return errors.New("codex: event stream closed awaiting interruption")
				}
			case <-eventsCtx.Done():
				return eventsCtx.Err()
			}
		}
	}
	// Applied also when it comes after the caller gave up: the daemon sends nothing more.
	err := c.call(ctx, "thread/unsubscribe", params, func(json.RawMessage) error {
		c.revoked.Store(true)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.rpc == c {
			s.clearConnection(agent.StateIdle)
			s.log.Append(agent.Event{Kind: agent.EventStopped})
			s.log.Append(agent.Event{Kind: agent.EventExited})
		}
		return nil
	})
	// Once the daemon agreed, the two events are kept whatever became of the caller's time.
	if err != nil && !c.revoked.Load() {
		return err
	}
	<-c.done
	s.disconnect(agent.StateIdle)
	return s.log.Err()
}

var errRevoked = errors.New("codex: the connection was given up")

// clearConnection forgets what the connection was for. Callers hold mu.
func (s *Session) clearConnection(state agent.State) {
	s.state = state
	s.turnID = ""
	s.turnText = ""
	clear(s.textItems)
	clear(s.pending)
	s.approvalOrder = nil
}

func (s *Session) Close() error {
	s.ops.Lock()
	defer s.ops.Unlock()
	// Wait out a hook that is being retried, so that the time below is for the daemon.
	s.mu.Lock()
	s.mu.Unlock() //nolint:staticcheck // the lock is only waited for
	ctx, cancel := context.WithTimeout(context.Background(), closeLimit)
	defer cancel()
	err := s.stop(ctx)
	s.disconnect(agent.StateClosed)
	s.log.Close()
	if errors.Is(err, ErrClosed) {
		return nil
	}
	return err
}

func (s *Session) SetModel(context.Context, string) error          { return agent.ErrUnsupported }
func (s *Session) SetPermissionMode(context.Context, string) error { return agent.ErrUnsupported }
func (s *Session) Compact(context.Context) error                   { return agent.ErrUnsupported }
func (s *Session) StopTask(context.Context, string) error          { return agent.ErrUnsupported }
func (s *Session) Release(context.Context) error                   { return agent.ErrUnsupported }
func (s *Session) Reacquire(context.Context) error                 { return agent.ErrUnsupported }
func (s *Session) Tasks() []agent.Task                             { return nil }
func (s *Session) SpentUSD() float64                               { return 0 }
