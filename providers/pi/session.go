package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/transport"
)

// Session is a Pi conversation behind agent.Session.
type Session struct {
	cfg Config
	log *agent.EventLog

	// ops serializes what starts, stops or writes a message. It is held
	// while a process starts, never while a turn runs.
	ops sync.Mutex

	mu        sync.Mutex
	cur       *run // the newest agent process; it may have ended
	lock      *os.File
	taken     bool // no earlier agent runs that this session is not attached to
	delivered map[string]int64
	counted   map[string]int64
	spent     float64
	model     string
	existing  bool
	released  bool
	held      bool
	failed    bool
	closed    bool
}

var (
	_ agent.Session = (*Session)(nil)
	_ agent.Keeper  = (*Session)(nil)
)

// Open creates the session. The agent starts on the first Send or Reacquire.
func Open(cfg Config) (*Session, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	counted := maps.Clone(cfg.Counted)
	if counted == nil {
		counted = map[string]int64{}
	}
	return &Session{
		cfg: cfg, log: agent.NewEventLog(cfg.LogEvents, cfg.LogBytes),
		delivered: map[string]int64{}, counted: counted, model: cfg.Model, existing: cfg.Existing,
	}, nil
}

func (s *Session) ID() string { return s.cfg.ID }

// Capabilities: see docs/pi-rpc.md. Pi has no permission modes, background
// tasks or file references, and the goal calls are not implemented.
func (s *Session) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		Resume: true, Release: true, Images: true, Steer: true, SetModel: true, Compact: true,
		Approvals: !s.cfg.NoApprovals, Cost: true, Keep: true,
	}
}

func (s *Session) Log() *agent.EventLog { return s.log }

func (s *Session) Events(ctx context.Context, after int64) (<-chan agent.Event, error) {
	return s.log.Follow(ctx, after)
}

// live is the current agent if it has not ended. Callers hold s.mu.
func (s *Session) live() *run {
	if s.cur == nil || s.cur.ended {
		return nil
	}
	return s.cur
}

func (s *Session) State() agent.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.live()
	switch {
	case s.closed:
		return agent.StateClosed
	case r != nil && r.busy():
		return agent.StateBusy
	case r != nil:
		return agent.StateLive
	case s.held:
		return agent.StateHeld
	case s.failed:
		return agent.StateFailed
	case s.released:
		return agent.StateReleased
	}
	return agent.StateIdle
}

func (s *Session) Send(ctx context.Context, text string) error {
	return s.SendParts(ctx, []agent.Part{{Text: text}})
}

// SendParts sends a message and returns once Pi took or refused it. During a
// turn it joins that turn, before the next model call.
func (s *Session) SendParts(ctx context.Context, parts []agent.Part) error {
	text, images, err := convert(parts)
	if err != nil {
		return err
	}
	s.ops.Lock()
	r, err := s.ensure(ctx)
	if err != nil {
		s.ops.Unlock()
		return err
	}
	return s.work(ctx, r, command{Type: "prompt", Message: text, Images: images, Behavior: "steer"})
}

// work sends a command that keeps the session busy until its response. It
// releases s.ops, which the caller holds: a stop need not wait for the agent.
func (s *Session) work(ctx context.Context, r *run, c command) error {
	c.ID = r.newID()
	s.mu.Lock()
	r.pending[c.ID] = true // busy from here on
	s.mu.Unlock()
	s.ops.Unlock()
	_, err := r.call(ctx, c)
	if errors.Is(err, errNotSent) {
		s.mu.Lock()
		delete(r.pending, c.ID)
		s.mu.Unlock()
	}
	return err
}

// Interrupt stops the running turn and returns once it ended. Messages that
// were sent and not yet accepted are dropped with it.
func (s *Session) Interrupt(ctx context.Context) error {
	s.mu.Lock()
	r := s.live()
	s.mu.Unlock()
	if r == nil {
		return nil
	}
	return s.interrupt(ctx, r)
}

func (s *Session) interrupt(ctx context.Context, r *run) error {
	// A message Pi is just taking starts a run that an abort sent now would
	// miss: wait until it runs.
	for {
		s.mu.Lock()
		busy, runs := r.busy() && !r.ended, r.running || r.compacting
		s.mu.Unlock()
		if !busy {
			return nil
		}
		if runs {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	// A queued message would survive the abort and join the next turn.
	if _, err := r.call(ctx, command{Type: "clear_queue"}); err != nil {
		return err
	}
	// The reader cancels the open dialogs once it sees this command.
	_, err := r.call(ctx, command{Type: "abort"})
	return err
}

// SetModel takes "provider/model-id".
func (s *Session) SetModel(ctx context.Context, model string) error {
	provider, id, err := splitModel(model)
	if err != nil {
		return err
	}
	s.ops.Lock()
	defer s.ops.Unlock()
	s.mu.Lock()
	r := s.live()
	s.mu.Unlock()
	if r != nil {
		if _, err := r.call(ctx, command{Type: "set_model", Provider: provider, ModelID: id}); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.model = model
	s.mu.Unlock()
	return nil
}

func (s *Session) SetPermissionMode(context.Context, string) error {
	return &agent.UnsupportedError{Transport: "pi", What: "set a permission mode"}
}

// Compact shrinks the conversation. Pi refuses it for a short one.
func (s *Session) Compact(ctx context.Context) error {
	s.ops.Lock()
	r, err := s.ensure(ctx)
	if err == nil {
		s.mu.Lock()
		if r.busy() {
			err = errors.New("pi: a turn is running")
		}
		s.mu.Unlock()
	}
	if err != nil {
		s.ops.Unlock()
		return err
	}
	return s.work(ctx, r, command{Type: "compact"})
}

func (s *Session) SpentUSD() float64 {
	v, _ := s.SpentMark()
	return v
}

// SpentMark is SpentUSD together with, per keeper, the seq of the last turn
// end it counts, for Config.Counted of a later Session.
func (s *Session) SpentMark() (float64, map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spent, maps.Clone(s.counted)
}

func (s *Session) Tasks() []agent.Task { return nil }

func (s *Session) StopTask(context.Context, string) error {
	return &agent.UnsupportedError{Transport: "pi", What: "run background tasks"}
}

func (s *Session) Pending() []agent.Approval {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []agent.Approval
	if r := s.live(); r != nil {
		for _, d := range r.dialogs {
			if d.approval != nil && !d.answered {
				a := *d.approval
				a.Input = slices.Clone(a.Input)
				out = append(out, a)
			}
		}
	}
	return out
}

func (s *Session) Approve(ctx context.Context, id string, d agent.Decision) error {
	s.mu.Lock()
	r := s.live()
	s.mu.Unlock()
	if r == nil {
		return agent.ErrUnknownApproval
	}
	select { // during a replay the answer may be further down the journal
	case <-r.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	value, err := json.Marshal(d)
	if err != nil {
		return err
	}
	s.mu.Lock()
	q := r.dialog(id)
	if q == nil || q.approval == nil || q.answered {
		s.mu.Unlock()
		return agent.ErrUnknownApproval
	}
	q.answered = true
	s.mu.Unlock()
	return r.write(command{Type: "extension_ui_response", ID: id, Value: string(value)})
}

// Stop ends the agent and keeps the conversation.
func (s *Session) Stop(ctx context.Context) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	return s.stop(ctx, "stop")
}

// Release stops the agent and drops the session's lock, so another holder can
// open the conversation.
func (s *Session) Release(ctx context.Context) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	if err := s.stop(ctx, "release"); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	return nil
}

func (s *Session) Reacquire(ctx context.Context) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	_, err := s.ensure(ctx)
	return err
}

func (s *Session) Close() error {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil
	}
	err := s.stop(context.Background(), "close")
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.log.Close()
	return err
}

// stop interrupts a running turn, closes the agent's stdin and waits until
// its last event is in the log. Callers hold s.ops.
func (s *Session) stop(ctx context.Context, why string) error {
	defer s.unlockDir()
	s.mu.Lock()
	r := s.live()
	s.mu.Unlock()
	if r == nil {
		return nil
	}
	ictx, cancel := context.WithTimeout(ctx, stopWait)
	_ = s.interrupt(ictx, r) // on failure the turn is cut by the end of stdin
	cancel()
	s.mu.Lock()
	r.stopping = true
	s.mu.Unlock()
	s.log.Append(agent.Event{Kind: agent.EventStopped, Text: why})
	if err := r.p.Stdin().Close(); err == nil {
		select {
		case <-r.done:
			return nil
		case <-ctx.Done():
		case <-time.After(stopWait):
		}
	}
	r.p.Stop(5*time.Second, r.done)
	select {
	case <-r.done:
		return nil
	case <-time.After(stopWait):
		return errors.New("pi: the agent did not end")
	}
}

// TakeOver attaches to the agent an earlier host left running (agent.Keeper).
func (s *Session) TakeOver(ctx context.Context) (bool, error) {
	s.ops.Lock()
	defer s.ops.Unlock()
	r, err := s.attach(ctx)
	if r == nil {
		s.unlockDir()
	}
	return r != nil, err
}

// Detach leaves the agent running for a later host (agent.Keeper).
func (s *Session) Detach(ctx context.Context) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	defer s.unlockDir()
	s.mu.Lock()
	r := s.live()
	if r != nil {
		r.stopping = true
	}
	s.mu.Unlock()
	if r == nil {
		return nil
	}
	s.log.Append(agent.Event{Kind: agent.EventStopped, Text: "detach"})
	err := r.p.(*transport.KeeperProcess).Detach()
	select {
	case <-r.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Session) committedKeeper() string {
	if s.cfg.Committed == nil {
		return ""
	}
	return s.cfg.Committed.Keeper
}

// lockDir takes the session's lock, a flock in the keeper base directory that
// dies with this process. Pi itself locks nothing.
func (s *Session) lockDir() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock != nil {
		return nil
	}
	if err := os.MkdirAll(s.cfg.Keeper.Dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.cfg.Keeper.Dir, "session.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("pi: session %s: %w", s.cfg.ID, agent.ErrHeld)
		}
		return err
	}
	s.lock = f
	return nil
}

func (s *Session) unlockDir() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock != nil {
		// Not only Close: a program being started has a copy of the open file
		// until it execs, and that would keep the lock.
		_ = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN)
		_ = s.lock.Close()
		s.lock = nil
	}
}
