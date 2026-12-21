package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
	"github.com/i-am-hero-dev/agents/providers/claude/sessions"
	"github.com/i-am-hero-dev/agents/transport"
)

// SessionConfig configures a Session: the Config of every claude process it
// starts, plus the session's identity and lifecycle.
type SessionConfig struct {
	// Config is used for each process. SessionID, Resume and ForkSession must
	// be empty: the Session sets them. Config.OnEvent receives the events of
	// every process of the session plus EventStarted / EventStopped, one at a
	// time, in order per process.
	Config

	// ID is the session id (a UUID). Empty: NewSessionID().
	ID string
	// Existing says ID already has a transcript (a session started earlier,
	// e.g. before the host restarted): the first process opens it with
	// --resume instead of --session-id.
	Existing bool

	// IdleTimeout stops the process once no turn has run for this long; the
	// next Send starts it again with --resume. 0: never. The session keeps
	// its lock while idle.
	IdleTimeout time.Duration

	// LockDir is where the session's lock file lives (see LockSession);
	// ProjectDir(WorkDir) puts it next to the transcript. Empty: no lock, and
	// nothing stops a second process from opening the same session.
	LockDir string
	// Holder is written into the lock file for whoever finds it held.
	// Default "agents pid <pid>".
	Holder string

	// Keeper, when set, runs each process through a keeper, so the agent
	// outlives this host. Keeper.Dir is a base directory: each process gets
	// its own numbered one under it (1, 2, ...), whose journal stays until
	// it is retired. Keeper.Inner is replaced by Config.Transport.
	// DockerSandbox uses a dedicated name derived from ID. Detach leaves
	// its containers and network running. Stop and Close remove them.
	// Use Engine.RemoveKeptSandbox with ID for orphaned resources.
	//
	// Detach leaves the agent running. The first start (TakeOver, Send,
	// Reacquire) of a later Session with the same Keeper.Dir delivers what
	// the journals hold after Committed, oldest first: a running agent is
	// attached to, the journal of one that ended is read from its file.
	Keeper *transport.Keeper
	// Committed is the last event the consumer handled for good: the
	// KeeperID and journal seq of its line (see Event.Keeper, Event.Seq).
	// Journals of older keepers are retired (deleted) only at the next start
	// after the commit moved past them. Nil: events count as handled once
	// delivered, and a journal is retired once this Session delivered it.
	Committed func() (keeperID string, seq int64)

	// Goal, when set, lets the session take a goal (Session.SetGoal) and is
	// the one it starts with: the zero GoalState for none yet, or what
	// Session.Goal said before the host restarted. It adds a
	// UserPromptSubmit hook to every process. A launch with a goal needs
	// claude 2.1.257 or later.
	Goal *agent.GoalState
}

// Session is a long-lived conversation that a host keeps open across many
// turns and across claude processes. It starts a process on first use, and
// again with --resume after the process died (crash, OOM, kill) or was
// stopped for being idle. Release hands it to someone else (a person in a
// terminal); the next Send or Reacquire takes it back. Methods are safe for
// concurrent use.
type Session struct {
	cfg     SessionConfig
	onEvent func(Event)
	emitMu  sync.Mutex

	mu     sync.Mutex
	cur    atomic.Pointer[Client] // written under mu; read freely
	lock   *SessionLock
	closed bool
	idle   *time.Timer

	commandMu sync.Mutex
	keptTaken bool // under mu: the journals in Keeper.Dir were delivered (take-over done)
	// delivered: per keeper, the last journal seq this Session emitted
	// (written by emit, read by recover).
	deliveredMu sync.Mutex
	delivered   map[string]int64

	hasTranscript atomic.Bool
	lastActive    atomic.Int64 // unix nanos of the last event or Send
	procs         int          // processes started; under mu
}

// OpenSession prepares a session. It starts no process and takes no lock;
// the first Send (or Reacquire) does.
func OpenSession(cfg SessionConfig) (*Session, error) {
	if cfg.SessionID != "" || cfg.Resume != "" || cfg.ForkSession {
		return nil, errors.New("client: SessionConfig manages SessionID/Resume/ForkSession; set ID (and Existing) instead")
	}
	if cfg.ID == "" {
		cfg.ID = NewSessionID()
	}
	if !uuidRe.MatchString(cfg.ID) {
		return nil, fmt.Errorf("client: session ID %q is not a UUID", cfg.ID)
	}
	if cfg.Keeper != nil {
		var err error
		cfg.Transport, err = transport.KeeperTransport(cfg.Transport, cfg.ID, cfg.Keeper.Dir)
		if err != nil {
			return nil, err
		}
	}
	if cfg.Holder == "" {
		cfg.Holder = fmt.Sprintf("agents pid %d", os.Getpid())
	}
	if cfg.Goal != nil {
		var err error
		if cfg.goal, err = newGoalKeeper(*cfg.Goal); err != nil {
			return nil, err
		}
	}
	s := &Session{cfg: cfg, onEvent: cfg.OnEvent}
	s.hasTranscript.Store(cfg.Existing)
	return s, nil
}

// ID is the session id.
func (s *Session) ID() string { return s.cfg.ID }

// Busy reports whether a turn is running.
func (s *Session) Busy() bool {
	c := s.cur.Load()
	return c != nil && c.Busy()
}

// Active reports whether the agent is doing anything: a turn runs, a
// message waits, or a background task (a sub-agent) runs (Client.Active).
// The idle timer never stops an active session.
func (s *Session) Active() bool {
	c := s.cur.Load()
	return c != nil && !isDone(c) && c.Active()
}

// Tasks returns the background tasks of the running process
// (Client.Tasks); none when no process runs.
func (s *Session) Tasks() []claudecli.TaskEvent {
	c := s.cur.Load()
	if c == nil || isDone(c) {
		return nil
	}
	return c.Tasks()
}

// StopTask stops one background task of the running process
// (Client.StopTask). With no process running there is nothing to stop.
func (s *Session) StopTask(ctx context.Context, taskID string) error {
	c := s.cur.Load()
	if c == nil || isDone(c) {
		return nil
	}
	return c.StopTask(ctx, taskID)
}

// Running reports whether a claude process is up.
func (s *Session) Running() bool {
	c := s.cur.Load()
	return c != nil && !isDone(c)
}

func isDone(c *Client) bool {
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

// emit hands one event to the caller's OnEvent, never two at once.
func (s *Session) emit(e Event) {
	if e.Seq > 0 && e.Keeper != "" {
		s.deliveredMu.Lock()
		if s.delivered == nil {
			s.delivered = map[string]int64{}
		}
		s.delivered[e.Keeper] = max(s.delivered[e.Keeper], e.Seq)
		s.deliveredMu.Unlock()
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	s.lastActive.Store(e.Time.UnixNano())
	if e.Kind == EventStream && e.Stream.IsResult() {
		s.armIdle()
	}
	if s.onEvent == nil {
		return
	}
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	s.onEvent(e)
}

// sawLine runs on the read loop for every line, before OnEvent: once the CLI
// has taken a message the transcript exists, so a restart must resume it
// rather than start a new one. Recorded here, not in emit, so a dead process
// whose last events still wait for a slow OnEvent is restarted right.
func (s *Session) sawLine(ev *claudecli.StreamEvent) {
	switch ev.Type {
	case "user", "assistant", "result":
		s.hasTranscript.Store(true)
	}
}

// ensure returns a live process, starting one (taking the lock first) when
// there is none. Callers hold s.mu.
func (s *Session) ensure(ctx context.Context) (*Client, error) {
	if s.closed {
		return nil, errors.New("client: session is closed")
	}
	if c := s.cur.Load(); c != nil {
		if !isDone(c) {
			return c, nil
		}
		s.dropDead(c)
	}
	locked := false // this call took the lock: drop it again if New fails
	if s.cfg.LockDir != "" && s.lock == nil {
		l, err := LockSession(s.cfg.LockDir, s.cfg.ID, s.cfg.Holder)
		if err != nil {
			return nil, err
		}
		s.lock, locked = l, true
	}
	cfg := s.cfg.Config
	if s.cfg.Keeper != nil {
		c, err := s.takeOver(ctx)
		if err != nil || c != nil {
			if err != nil && locked {
				_ = s.lock.Unlock()
				s.lock = nil
			}
			return c, err
		}
		dir, err := s.newKeeperDir()
		if err != nil {
			if locked {
				_ = s.lock.Unlock()
				s.lock = nil
			}
			return nil, err
		}
		kp := *s.cfg.Keeper
		kp.Dir = dir
		kp.Inner = cfg.Transport
		cfg.Transport = kp
	}
	if cfg.goal != nil {
		cfg = withGoal(cfg, cfg.goal.get().Desired)
	}
	resumed := s.hasTranscript.Load()
	if resumed {
		cfg.Resume = s.cfg.ID
	} else {
		cfg.SessionID = s.cfg.ID
	}
	proc := s.procs + 1 // counted once it started: a failed start has no events
	cfg.OnEvent = func(e Event) { e.Proc = proc; s.emit(e) }
	cfg.onRead = s.sawLine
	cfg.startEvent = &Event{Kind: EventStarted, Resumed: resumed}
	c, err := New(ctx, cfg)
	if err != nil {
		if locked {
			_ = s.lock.Unlock()
			s.lock = nil
		}
		return nil, err
	}
	s.procs = proc
	s.cur.Store(c)
	return c, nil
}

// Send starts the process if needed (see Session) and writes a user message
// without waiting for the reply (Client.Send). While someone else holds the
// session's lock it returns a *HeldError and starts nothing.
func (s *Session) Send(ctx context.Context, prompt string) error {
	return s.sendWith(ctx, func(c *Client) error { return c.Send(ctx, prompt) })
}

// sendWith starts the process if needed and writes one message with send.
func (s *Session) sendWith(ctx context.Context, send func(*Client) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.ensure(ctx)
	if err != nil {
		return err
	}
	if err := send(c); err != nil {
		if !isDone(c) {
			return err
		}
		// The process died between the check and the write: once more.
		if c, err = s.ensure(ctx); err != nil {
			return err
		}
		if err := send(c); err != nil {
			return err
		}
	}
	s.lastActive.Store(time.Now().UnixNano())
	s.armIdleLocked()
	return nil
}

// SendParts is Send for a message with images and file references
// (Client.SendParts). Parts are checked before the process is started.
func (s *Session) SendParts(ctx context.Context, parts []Part) error {
	if _, _, err := blocks(parts); err != nil {
		return err
	}
	return s.sendWith(ctx, func(c *Client) error { return c.SendParts(ctx, parts) })
}

// Query is Send plus a wait for the turn's result (Client.Query).
func (s *Session) Query(ctx context.Context, prompt string, onEvent func(claudecli.StreamEvent)) (*Turn, error) {
	s.mu.Lock()
	c, err := s.ensure(ctx)
	// Before unlocking, so an idle check cannot stop the process in between.
	s.lastActive.Store(time.Now().UnixNano())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	defer s.armIdle()
	return c.Query(ctx, prompt, onEvent)
}

// History returns the session's conversation from its transcript, for a UI
// that connects late (sessions.History). It reads where a local CLI run with
// Config.Env writes (transport.LocalProjectsDir: CLAUDE_CONFIG_DIR or HOME,
// from Env first, then this process), so it sees a session run by the Local
// transport, not one inside a container or on another host. A session that
// has not taken a message yet has no transcript: History then returns an
// empty list.
func (s *Session) History(opt sessions.HistoryOptions) ([]sessions.Message, error) {
	root := transport.LocalProjectsDir(s.cfg.Env, s.cfg.WorkDir)
	if root == "" {
		return nil, errors.New("client: no HOME to find the transcript under")
	}
	p, err := sessions.TranscriptPath(root, s.cfg.WorkDir, s.cfg.ID)
	if err != nil {
		return nil, err
	}
	msgs, err := sessions.History(p, opt)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return msgs, err
}

// SetModel switches the model: at once in a running process (Client.SetModel),
// and for every process started later.
func (s *Session) SetModel(ctx context.Context, model string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.cur.Load(); c != nil && !isDone(c) {
		if err := c.SetModel(ctx, model); err != nil {
			return err
		}
	}
	s.cfg.Model = model
	return nil
}

// SetPermissionMode switches the permission mode: at once in a running
// process (Client.SetPermissionMode), and for every process started later.
// With no process running, the mode is not checked until the next start.
func (s *Session) SetPermissionMode(ctx context.Context, mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.cur.Load(); c != nil && !isDone(c) {
		if err := c.SetPermissionMode(ctx, mode); err != nil {
			return err
		}
	}
	s.cfg.PermissionMode = mode
	return nil
}

// Compact compacts the conversation (starting the process if needed) and
// waits until it is done.
func (s *Session) Compact(ctx context.Context) error {
	_, err := s.Query(ctx, "/compact", nil)
	return err
}

// Interrupt stops the running turn, if any.
func (s *Session) Interrupt(ctx context.Context) error {
	c := s.cur.Load()
	if c == nil || isDone(c) {
		return nil
	}
	return c.Interrupt(ctx)
}

// Release hands the session over: it interrupts a running turn, closes the
// process cleanly (stdin EOF, so the CLI flushes the transcript) and drops
// the lock. A terminal can then take the lock and run claude --resume <id>.
// The next Send or Reacquire takes the session back.
func (s *Session) Release(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stop(ctx, "release")
}

// Reacquire takes the session back after Release: it takes the lock and
// starts the process with --resume. It returns a *HeldError while someone
// else holds the lock.
func (s *Session) Reacquire(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.ensure(ctx); err != nil {
		return err
	}
	// A process nobody sends to must still stop after IdleTimeout.
	s.lastActive.Store(time.Now().UnixNano())
	s.armIdleLocked()
	return nil
}

// Stop ends the process now, as IdleTimeout would (interrupting a running
// turn first), and keeps the session: the next Send or Query starts it again
// with --resume. A host uses it to cap how many processes run at once.
func (s *Session) Stop(ctx context.Context) error {
	_, err := s.StopProc(ctx)
	return err
}

// StopProc is Stop that also says which process it stopped: the newest
// one (Event.Proc; 0 when none ever started), read under the same lock, so
// a start in between cannot mix them up. Its EventExited is its last event.
func (s *Session) StopProc(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The newest process even when it has gone already (it died, or an
	// earlier Stop gave up waiting): its last events may still be on their
	// way, and the caller can wait for its EventExited.
	return s.procs, s.stop(ctx, "stop")
}

// Close stops the process and drops the lock for good.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	err := s.stop(context.Background(), "close")
	s.closed = true
	if s.idle != nil {
		s.idle.Stop()
	}
	return err
}

// interruptWait bounds how long stop waits for an interrupted turn to end.
var interruptWait = 10 * time.Second

// stop ends the process (interrupting a turn first) and drops the lock.
// Callers hold s.mu.
func (s *Session) stop(ctx context.Context, why string) error {
	c := s.cur.Swap(nil)
	var err error
	if c != nil && !isDone(c) {
		// Interrupt a running turn, and background tasks too: with stdin
		// closed the CLI would wait for every task (and the turn it starts
		// after them) before it exits; interrupted, it kills them and exits
		// at once (verified on 2.1.352).
		interrupted := c.Active()
		if interrupted {
			ictx, cancel := context.WithTimeout(ctx, interruptWait)
			if c.Interrupt(ictx) == nil {
				for c.Active() && ictx.Err() == nil {
					time.Sleep(20 * time.Millisecond)
				}
			}
			cancel()
		}
		c.enqueue(Event{Kind: EventStopped, Text: why}) // in order, before EventExited
		err = c.Close()
		// The CLI exits 1 after an interrupted turn (verified on 2.1.352):
		// that is the stop working, not a failure.
		var exit *exec.ExitError
		if interrupted && errors.As(err, &exit) {
			err = nil
		}
	} else if c != nil {
		_ = c.Close()
	}
	if why != "detach" {
		if cleanupErr := s.cleanupSandbox(c); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}
	if uerr := s.lock.Unlock(); uerr != nil && err == nil {
		err = uerr
	}
	s.lock = nil
	return err
}

// Keep the writer lock through teardown. A fenced controller must
// leave the new controller's sandbox alone.
func (s *Session) cleanupSandbox(c *Client) error {
	d, ok := s.cfg.Transport.(transport.DockerSandbox)
	if !ok || s.cfg.Keeper == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if c == nil {
		// TakeOver releases the lock when it finds only completed journals.
		// Reacquire it before looking for resources left by that process.
		if s.cfg.LockDir != "" && s.lock == nil {
			lock, err := LockSession(s.cfg.LockDir, s.cfg.ID, s.cfg.Holder)
			if err != nil {
				return err
			}
			defer lock.Unlock()
		}
		return d.Engine.RemoveIdleKeptSandbox(ctx, s.cfg.ID)
	}
	if p, ok := c.proc.(interface{ AgentRuns() bool }); ok && p.AgentRuns() {
		return nil
	}
	return d.Down(ctx)
}

// armIdle (re)starts the idle timer.
func (s *Session) armIdle() {
	if s.cfg.IdleTimeout <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armIdleLocked()
}

// armIdleLocked is armIdle for callers that hold s.mu.
func (s *Session) armIdleLocked() {
	d := s.cfg.IdleTimeout
	if d <= 0 || s.closed {
		return
	}
	if s.idle == nil {
		s.idle = time.AfterFunc(d, s.idleCheck)
		return
	}
	s.idle.Reset(d)
}

// idleCheck stops the process when no turn runs and nothing happened for
// IdleTimeout; otherwise it looks again when that much time has passed.
func (s *Session) idleCheck() {
	d := s.cfg.IdleTimeout
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cur.Load()
	if s.closed || c == nil || isDone(c) {
		return
	}
	quiet := time.Since(time.Unix(0, s.lastActive.Load()))
	if c.Active() || quiet < d {
		wait := d - quiet
		if c.Active() || wait <= 0 {
			wait = d
		}
		s.idle.Reset(wait)
		return
	}
	s.cur.Store(nil)
	c.enqueue(Event{Kind: EventStopped, Text: "idle"})
	_ = c.Close()
	_ = s.cleanupSandbox(c)
}

// takeOver delivers what the keeper journals in Keeper.Dir hold after
// Committed, oldest first, once per Session (again after Detach). It
// returns the client of an agent that still runs; nil when none does. A
// failure that may pass (a cancelled ctx, a keeper that does not answer)
// is returned and deletes nothing: the next start tries again. Callers
// hold s.mu.
func (s *Session) takeOver(ctx context.Context) (*Client, error) {
	if s.keptTaken {
		return nil, nil
	}
	dirs, err := s.retire()
	if err != nil {
		return nil, err
	}
	for _, d := range dirs {
		c, running, err := s.recover(ctx, d)
		if err != nil {
			return nil, err
		}
		if running {
			s.keptTaken = true
			return c, nil
		}
		if s.cfg.Committed == nil {
			_ = os.RemoveAll(d) // delivered, and nobody commits
		}
	}
	s.keptTaken = true
	return nil, nil
}

// recover delivers one keeper directory: attached when its keeper
// answers, read from the journal file when the keeper is gone.
func (s *Session) recover(ctx context.Context, dir string) (*Client, bool, error) {
	id := KeeperID(dir)
	if id == "" {
		return nil, false, nil // never started
	}
	var proc transport.Process
	p, err := transport.Reattach(ctx, dir, 0)
	switch {
	case err == nil:
		proc = p
	case ctx.Err() != nil:
		return nil, false, err
	case keeperGone(err):
		j, jerr := transport.OpenJournal(dir)
		if jerr != nil {
			return nil, false, jerr
		}
		proc = j
	default:
		return nil, false, err
	}
	cfg := s.cfg.Config
	cfg.Process = proc
	if s.cfg.Committed != nil {
		if kid, seq := s.cfg.Committed(); kid == id {
			cfg.Committed = seq
		}
	}
	// What this Session already emitted from that journal (an earlier
	// connection, lost) is not emitted again.
	s.deliveredMu.Lock()
	cfg.Committed = max(cfg.Committed, s.delivered[id])
	s.deliveredMu.Unlock()
	n := s.procs + 1
	cfg.OnEvent = func(e Event) { e.Proc = n; s.emit(e) }
	cfg.onRead = s.sawLine
	cfg.startEvent = &Event{Kind: EventStarted, Resumed: true, Text: "reattached"}
	c, err := New(ctx, cfg)
	if err != nil {
		if p != nil {
			_ = p.Detach()
		}
		return nil, false, err
	}
	s.procs = n
	s.hasTranscript.Store(true) // its conversation exists
	if p != nil && p.Snapshot().Running {
		s.cur.Store(c)
		return c, true, nil
	}
	select { // ended: deliver the rest of its journal, to the last event
	case <-c.pumped:
	case <-ctx.Done():
		_ = c.Close()
		return nil, false, ctx.Err()
	}
	_ = c.Close()
	return nil, false, nil
}

// keeperGone: nothing serves the keeper directory any more (the socket is
// gone or refuses), or its keeper refuses for good (a broken journal; it
// ended its agent).
func keeperGone(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) || errors.Is(err, keeper.ErrBroken)
}

// keeperDirs lists the numbered keeper directories under base, oldest
// first.
func keeperDirs(base string) ([]string, []int, error) {
	ents, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var ns []int
	for _, e := range ents {
		if n, err := strconv.Atoi(e.Name()); err == nil && e.IsDir() && n > 0 {
			ns = append(ns, n)
		}
	}
	sort.Ints(ns)
	dirs := make([]string, len(ns))
	for i, n := range ns {
		dirs[i] = filepath.Join(base, strconv.Itoa(n))
	}
	return dirs, ns, nil
}

// retire deletes the journals the consumer is done with: every keeper
// directory older than the one Committed names (events go in order, so it
// handled them all), and directories where no keeper ever started. It
// returns the rest, oldest first.
func (s *Session) retire() ([]string, error) {
	dirs, _, err := keeperDirs(s.cfg.Keeper.Dir)
	if err != nil {
		return nil, err
	}
	from := 0
	if s.cfg.Committed != nil {
		if kid, _ := s.cfg.Committed(); kid != "" {
			for i, d := range dirs {
				if KeeperID(d) == kid {
					from = i
				}
			}
		}
	}
	var rest []string
	for i, d := range dirs {
		if i < from || KeeperID(d) == "" && i < len(dirs)-1 {
			if err := os.RemoveAll(d); err != nil {
				return nil, err
			}
			continue
		}
		rest = append(rest, d)
	}
	return rest, nil
}

// newKeeperDir retires what it can and names the directory for a new
// keeper: one past the newest. Without Committed, the journals this Session
// already delivered go.
func (s *Session) newKeeperDir() (string, error) {
	base := s.cfg.Keeper.Dir
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	if s.cfg.Committed == nil {
		dirs, _, err := keeperDirs(base)
		if err != nil {
			return "", err
		}
		for _, d := range dirs {
			if err := os.RemoveAll(d); err != nil {
				return "", err
			}
		}
	} else if _, err := s.retire(); err != nil {
		return "", err
	}
	_, ns, err := keeperDirs(base)
	if err != nil {
		return "", err
	}
	next := 1
	if len(ns) > 0 {
		next = ns[len(ns)-1] + 1
	}
	return filepath.Join(base, strconv.Itoa(next)), nil
}

// Detach leaves a kept process (SessionConfig.Keeper) running and lets go
// of it and of the session lock: a later Session with the same Keeper.Dir
// takes it over. Without a running kept process it is Stop.
func (s *Session) Detach(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cur.Load()
	if s.cfg.Keeper == nil || c == nil || isDone(c) {
		return s.stop(ctx, "detach")
	}
	s.cur.Store(nil)
	c.enqueue(Event{Kind: EventStopped, Text: "detach"}) // on purpose: in order, before EventExited
	err := c.Detach()
	if uerr := s.lock.Unlock(); uerr != nil && err == nil {
		err = uerr
	}
	s.lock = nil
	s.keptTaken = false // the next start takes it over again
	return err
}

// TakeOver attaches to a kept process an earlier host left running in
// Keeper.Dir (see SessionConfig.Keeper) and reports whether one runs now.
// Unlike Send or Reacquire it never starts a new process. A host calls it
// at start, so approvals the agent asked for meanwhile reach it.
func (s *Session) TakeOver(ctx context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, errors.New("client: session is closed")
	}
	if c := s.cur.Load(); c != nil {
		if !isDone(c) {
			return true, nil
		}
		s.dropDead(c)
	}
	if s.cfg.Keeper == nil || s.keptTaken {
		return false, nil
	}
	locked := false
	if s.cfg.LockDir != "" && s.lock == nil {
		l, err := LockSession(s.cfg.LockDir, s.cfg.ID, s.cfg.Holder)
		if err != nil {
			return false, err
		}
		s.lock, locked = l, true
	}
	c, err := s.takeOver(ctx)
	if c == nil && locked {
		_ = s.lock.Unlock()
		s.lock = nil
	}
	if c != nil {
		s.lastActive.Store(time.Now().UnixNano())
		s.armIdleLocked()
	}
	return c != nil, err
}

// dropDead reaps a Client that ended. Callers hold s.mu. A kept Client ends
// when its agent exits or when only its connection to the keeper was lost
// (fenced, fell behind): the agent may run on, so the journals are taken
// over again; a new keeper starts only once every earlier agent is seen to
// have ended.
func (s *Session) dropDead(c *Client) {
	_ = c.Close() // its exit was already reported
	s.cur.Store(nil)
	if s.cfg.Keeper != nil {
		s.keptTaken = false
	}
}
