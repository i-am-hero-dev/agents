package pi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/internal/keptdir"
	"github.com/i-am-hero-dev/agents/transport"
)

var errEnded = errors.New("the agent process ended or the connection to its keeper was lost")

const (
	startTimeout = 30 * time.Second
	stopWait     = 10 * time.Second
)

// run is one agent process as this host reads it.
type run struct {
	p      process
	dir    string
	keeper string
	epoch  int64
	nextID atomic.Int64

	replay int64         // the journal's last line at the attach
	skip   int64         // lines up to here were emitted or committed before
	ready  chan struct{} // closed once the replay is applied
	done   chan struct{} // closed once the last event is in the log

	waitMu  sync.Mutex
	waiting map[string]chan response

	// The rest is under Session.mu.
	pending    map[string]bool  // prompts and compactions with no response yet
	inputs     map[int64]string // journal seq of a prompt's line → its id
	starting   bool             // a prompt was taken, its run has not begun
	running    bool             // between agent_start and agent_settled
	compacting bool
	aborting   string // the abort command that has no response yet
	dialogs    []*dialog
	turn       turn
	stopping   bool
	ended      bool
}

func (r *run) busy() bool {
	return r.running || r.starting || r.compacting || len(r.pending) > 0
}

func (r *run) dialog(id string) *dialog {
	for _, d := range r.dialogs {
		if d.id == id {
			return d
		}
	}
	return nil
}

// read starts reading p. dir is its keeper directory.
func (s *Session) read(p process, dir string) *run {
	r := &run{
		p: p, dir: dir, keeper: keptdir.ID(dir),
		ready: make(chan struct{}), done: make(chan struct{}),
		waiting: map[string]chan response{}, pending: map[string]bool{}, inputs: map[int64]string{},
	}
	if k, ok := p.(*transport.KeeperProcess); ok {
		r.epoch, r.replay = k.Epoch(), k.Snapshot().LastSeq
	}
	s.mu.Lock()
	r.skip = s.delivered[r.keeper]
	if c := s.cfg.Committed; c != nil && c.Keeper == r.keeper {
		r.skip = max(r.skip, c.Seq-1) // the consumer drops repeated parts
	}
	s.mu.Unlock()
	go s.pump(r)
	return r
}

// pump applies the journal, line by line, until the agent or the connection
// ends.
func (s *Session) pump(r *run) {
	defer close(r.done)
	if r.replay == 0 {
		if _, live := r.p.(*transport.KeeperProcess); live {
			s.replayed(r)
		}
	}
	for {
		l, err := r.p.NextLine(context.Background())
		if err != nil {
			s.finish(r)
			return
		}
		s.mu.Lock()
		events := s.apply(r, l)
		if l.Seq > r.skip {
			s.delivered[r.keeper] = l.Seq
		} else {
			events = nil
		}
		s.mu.Unlock()
		for i, e := range events {
			e.Source = &agent.Source{Keeper: r.keeper, Seq: l.Seq, Part: i}
			s.log.Append(e)
		}
		select {
		case <-r.ready:
			s.cancelDialogs(r)
		default:
			if l.Seq >= r.replay && r.replay > 0 {
				s.replayed(r)
			}
		}
	}
}

// replayed ends the replay: the approvals that are still open and were not
// emitted by it are shown again, since this host has to answer them.
func (s *Session) replayed(r *run) {
	s.mu.Lock()
	var events []agent.Event
	for _, d := range r.dialogs {
		if d.approval != nil && d.seq <= r.skip {
			a := *d.approval
			events = append(events, agent.Event{Kind: agent.EventApproval, Approval: &a, Raw: d.raw, Source: &agent.Source{Keeper: r.keeper, Seq: d.seq}})
		}
	}
	s.mu.Unlock()
	for _, e := range events {
		s.log.Append(e)
	}
	close(r.ready)
	s.cancelDialogs(r)
}

// cancelDialogs closes the dialogs nobody will answer: those of other
// extensions, and all of them during an abort, which waits for them.
func (s *Session) cancelDialogs(r *run) {
	s.mu.Lock()
	var ids []string
	for _, d := range r.dialogs {
		if !d.answered && (d.approval == nil || r.aborting != "") {
			d.answered = true
			ids = append(ids, d.id)
		}
	}
	s.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	go func() { // the reader must not wait for a write
		for _, id := range ids {
			_ = r.write(command{Type: "extension_ui_response", ID: id, Cancelled: true})
		}
	}()
}

// finish reports the end of the process, or of the connection to it.
func (s *Session) finish(r *run) {
	k, live := r.p.(*transport.KeeperProcess)
	detached := live && k.AgentRuns()
	err := r.p.Wait()
	s.mu.Lock()
	var events []agent.Event
	if !detached {
		for _, d := range r.dialogs {
			if d.approval != nil { // nobody is left to ask
				a := *d.approval
				a.Outcome = "cancelled"
				events = append(events, agent.Event{Kind: agent.EventApprovalDone, Approval: &a})
			}
		}
	}
	r.dialogs, r.ended = nil, true
	exit := agent.Event{Kind: agent.EventExited, Detached: detached}
	if err != nil && !r.stopping {
		exit.Err = err.Error()
	}
	if detached {
		s.taken = false // the agent may run on: attach again, start no second one
	}
	s.mu.Unlock()
	for _, e := range append(events, exit) {
		s.log.Append(e)
	}
	select {
	case <-r.ready:
	default:
		close(r.ready)
	}
}

// ensure returns the running agent: the current one, one an earlier host left
// running, or a new one. Callers hold s.ops.
func (s *Session) ensure(ctx context.Context) (*run, error) {
	r, err := s.attach(ctx)
	if err == nil && r == nil {
		r, err = s.start(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held, s.failed = errors.Is(err, agent.ErrHeld), err != nil && !errors.Is(err, agent.ErrHeld) && !errors.Is(err, ErrClosed)
	if err == nil {
		s.released = false
	}
	return r, err
}

// attach returns the current agent or takes over one that runs; nil when none
// does. Callers hold s.ops.
func (s *Session) attach(ctx context.Context) (*run, error) {
	s.mu.Lock()
	r, closed, taken := s.live(), s.closed, s.taken
	s.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	if r != nil {
		return r, nil
	}
	if err := s.lockDir(); err != nil {
		return nil, err
	}
	if taken {
		return nil, nil
	}
	dirs, err := keptdir.Retire(s.cfg.Keeper.Dir, s.committedKeeper())
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		r, err := s.recover(ctx, dir)
		if err != nil || r != nil {
			return r, err
		}
		if !s.cfg.Commits {
			_ = os.RemoveAll(dir) // delivered, and nobody commits
		}
	}
	s.mu.Lock()
	s.taken = true
	s.mu.Unlock()
	return nil, nil
}

// recover reads one keeper directory: attached when its keeper answers, from
// the journal file when the keeper is gone. It returns the agent if it runs.
func (s *Session) recover(ctx context.Context, dir string) (*run, error) {
	if keptdir.ID(dir) == "" {
		return nil, nil // never started
	}
	var p process
	k, err := s.cfg.Keeper.Reattach(ctx, dir, 0)
	switch {
	case err == nil:
		p = k
	case ctx.Err() == nil && keptdir.Gone(err):
		j, err := transport.OpenJournal(dir)
		if err != nil {
			return nil, err
		}
		p = j
	default:
		return nil, err
	}
	s.log.Append(agent.Event{Kind: agent.EventStarted, Resumed: true, Text: "reattached"})
	r := s.read(p, dir)
	runs := k != nil && k.Snapshot().Running
	wait := r.done
	if runs {
		wait = r.ready
	}
	select {
	case <-wait:
	case <-ctx.Done():
		if k != nil {
			_ = k.Detach()
		}
		return nil, ctx.Err()
	}
	if !runs {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taken = true
	if r.ended { // just now
		return nil, nil
	}
	s.cur = r
	return r, nil
}

// start runs a new agent. Callers hold s.ops.
func (s *Session) start(ctx context.Context) (*run, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	dir, err := keptdir.Next(s.cfg.Keeper.Dir, s.cfg.Commits, s.committedKeeper())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	model, existing := s.model, s.existing
	s.mu.Unlock()
	args, err := s.cfg.args(model)
	if err != nil {
		return nil, err
	}
	k := s.cfg.Keeper
	k.Dir = dir
	started, err := k.Start(ctx, args, transport.CommandOpts{WorkDir: s.cfg.WorkDir, Env: s.cfg.Env}, transport.Stdio{})
	if err != nil {
		return nil, err
	}
	// The start is reported only once the agent answers, and the reader
	// reports its exit: on a failure below both are in the log.
	s.log.Append(agent.Event{Kind: agent.EventStarted, Resumed: existing})
	r := s.read(started.(*transport.KeeperProcess), dir)
	fail := func(err error) (*run, error) {
		s.mu.Lock()
		r.stopping = true
		s.mu.Unlock()
		r.p.Stop(time.Second, r.done)
		<-r.done
		return nil, err
	}
	data, err := r.call(ctx, command{Type: "get_state"})
	if err != nil {
		if tail := stderrTail(dir); tail != "" {
			err = errors.New(err.Error() + ": " + tail)
		}
		return fail(err)
	}
	var st struct {
		SessionID    string
		MessageCount int
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return fail(err)
	}
	if st.SessionID != s.cfg.ID {
		return fail(errors.New("pi: opened session " + st.SessionID + ", not " + s.cfg.ID))
	}
	if existing && st.MessageCount == 0 {
		return fail(ErrNoConversation)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = r
	return r, nil
}

// stderrTail is the end of what the agent wrote to stderr, to explain a start
// that failed.
func stderrTail(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "stderr.log"))
	return strings.TrimSpace(string(b[max(0, len(b)-500):]))
}
