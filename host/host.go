package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/budget"
	"github.com/i-am-hero-dev/agents/workspace"
)

// Spec describes a session to open. It is plain data (JSON) so a registry
// can keep it and open the session again after the host restarts.
type Spec struct {
	// ID is the session id. Empty asks the Opener to choose one.
	ID             string `json:"id"`
	WorkDir        string `json:"workdir,omitempty"`
	Model          string `json:"model,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	// Transport names how the agent runs (local, docker, ssh...); the
	// Opener decides what the names mean.
	Transport string `json:"transport,omitempty"`
	// Options are provider-specific settings.
	Options map[string]string `json:"options,omitempty"`
	// Existing is set by the host once the agent took a message
	// (EventAccepted): its conversation exists, so reopening must resume it.
	Existing bool `json:"existing,omitempty"`
	// MaxCostUSD caps what the session's turns may cost in total (0: no
	// cap). Once reached, Send and Compact are refused with a
	// *SpendCapError; a turn already running is not stopped.
	MaxCostUSD float64 `json:"max_cost_usd,omitempty"`
	// Worktree, when set, makes Create check out a git worktree for the
	// session and use it as WorkDir (see Worktree). Remove deletes it again
	// only if it holds no uncommitted changes and no commits of its own.
	Worktree *Worktree `json:"worktree,omitempty"`
	// Committed is the last event (by Source) a consumer handled for good
	// (Host.Commit), for a session whose agent outlives the host
	// (Capabilities.Keep): taken over after a host restart, it emits only
	// what follows (the Opener passes it on, e.g. claudehost.CommittedFrom).
	Committed *agent.Source `json:"committed,omitempty"`
	// CommittedAt is the host EventLog seq of the event Committed came
	// from. Log seqs only grow (across keepers and host restarts), so a
	// delayed commit of an older event never moves Committed back.
	CommittedAt int64 `json:"committed_at,omitempty"`
	// Counted is, per keeper, the journal seq of the last turn result whose
	// cost is in the record's SpentUSD (saved with it, from a Session that
	// has SpentMark). The Opener passes it on (claudehost Config.Counted) so
	// a result replayed after a restart is not counted twice.
	Counted map[string]int64 `json:"counted,omitempty"`
}

// Opener opens a session from its Spec without starting the agent (the
// first Send does). It is where the provider is chosen.
type Opener func(spec Spec) (Session, error)

// Config sets up a Host.
type Config struct {
	Open Opener
	// MaxLive caps the agent processes running at once (0: no cap). Starting
	// one more stops the least recently active session that has no turn
	// running; if every live session is busy, the start fails with
	// ErrTooManyLive.
	MaxLive int
	// IdleAfter stops a live session's process after this long with no
	// event and no Send (0: never). The session stays and reopens on the
	// next Send.
	IdleAfter time.Duration
	// Registry, when set, keeps every session on disk: New opens the ones
	// it finds (agents stopped; each resumes on its next Send), and the
	// host saves a session when it is created, sent to, or stopped.
	Registry *Registry
	// OnSaveError gets registry write failures after Create (Create itself
	// fails on one), from any goroutine. Nil drops them.
	OnSaveError func(id string, err error)
	// Budget, when set, gets every turn's cost (by session id), and once
	// it is exceeded the host refuses new turns in every session with a
	// *SpendCapError. A running turn is not stopped. Its warn/exceed
	// callbacks run on a goroutine of their own, so they may call the host.
	Budget *budget.Tracker
	// WorktreeDir is where Spec.Worktree checkouts go. Default: a
	// "<repo>-sessions" folder next to each repo.
	WorktreeDir string
	// MaxRecoveries caps how often one turn is resumed after its process
	// was lost (0: DefaultMaxRecoveries, negative: never). See Retry.
	MaxRecoveries int
	// RecoveryMessage builds the self-check message a lost turn is resumed
	// with (nil: agent.RecoveryMessage).
	RecoveryMessage func(agent.Recovery) string
	// StallAfter: a running turn with a live process and no model output or
	// tool start/end for this long gets one EventStalled (0: never).
	StallAfter time.Duration
}

// ErrSpendCap: a spend cap is reached; the host starts no new turn.
var ErrSpendCap = errors.New("host: spend cap reached")

// SpendCapError says which cap stopped a turn. errors.Is(err, ErrSpendCap).
type SpendCapError struct {
	ID       string
	SpentUSD float64 // the session's, or the host budget's when Host is true
	MaxUSD   float64
	Host     bool // the host-wide Budget, not the session's MaxCostUSD
}

func (e *SpendCapError) Error() string {
	who := "session " + e.ID
	if e.Host {
		who = "host budget"
	}
	return fmt.Sprintf("host: %s spent $%g of its $%g cap; no new turn starts", who, e.SpentUSD, e.MaxUSD)
}

func (e *SpendCapError) Is(target error) bool { return target == ErrSpendCap }

var (
	ErrNotFound    = errors.New("host: no such session")
	ErrExists      = errors.New("host: session already exists")
	ErrTooManyLive = errors.New("host: too many live sessions, all of them busy")
	ErrShutdown    = errors.New("host: shut down")
)

// Info is a session as List reports it.
type Info struct {
	Spec       Spec      `json:"spec"`
	State      State     `json:"state"`
	Created    time.Time `json:"created"`
	LastActive time.Time `json:"last_active"`
	LastSeq    int64     `json:"last_seq"`
	SpentUSD   float64   `json:"spent_usd"`
	// Tasks are the background tasks (sub-agents) running now.
	Tasks []Task `json:"tasks,omitempty"`
	// Capabilities are what the session's provider can do, for a UI to
	// offer only what works.
	Capabilities Capabilities `json:"capabilities"`
}

// Host keeps many sessions in one process. Safe for concurrent use.
type Host struct {
	cfg Config

	// startSem is the start lock (one start at a time, so MaxLive holds), a
	// channel so that waiting for it ends with the waiter's context
	// (lockStart).
	startSem chan struct{}

	mu       sync.Mutex
	sessions map[string]*entry
	shutdown bool
	quit     chan struct{}
	loop     sync.WaitGroup
	trimSig  chan struct{} // wakes trimLoop (buffered 1)
	loadErrs []error
}

type entry struct {
	spec    Spec
	s       Session
	created time.Time

	mu     sync.Mutex
	active time.Time // last Send/Reacquire through the host

	saveMu   sync.Mutex // one registry write per session at a time
	commitMu sync.Mutex // one Commit at a time
	// committedSaved: spec.Committed is in the registry (under mu).
	committedSaved bool
	stopWatch      func() // ends the watcher (see watch)

	// The host log seq the watcher has fully handled (observe returned),
	// under appliedMu; appliedCh is closed and replaced on every change.
	// watching is false before the watcher runs and after it ended: then
	// nothing is waited for.
	appliedMu sync.Mutex
	applied   int64
	watching  bool
	appliedCh chan struct{}

	// opMu is held while an operation that may start the agent or a turn
	// runs (start, change); eviction only stops a session whose opMu it
	// can take, so it never stops one a Send is starting a turn in.
	opMu sync.Mutex

	// Under mu: what turns cost before this Session object (from the
	// registry), and how much of s.SpentUSD() is booked in the host Budget.
	base, budgeted float64
	// removed is set by Remove (under opMu, saveMu and seqMu): nothing may
	// write the session's record or start its agent any more. Atomic, so the
	// seq reservation (called from inside an Append) reads it with no lock.
	removed atomic.Bool
	// seqMu orders seq reservations (EventLog.Reserve) with Remove. It is
	// never held while calling the Session, which may be appending.
	seqMu sync.Mutex

	// Under mu: the current turn's recovery state (saved in the record;
	// rec.SelfCheck is the self-check message on its way, whose acceptance
	// continues the turn), stopping (the agent is stopped on purpose),
	// lastProgress and stalled (see stallLoop).
	rec          agent.Recovery
	stopping     bool
	hostStop     bool   // the stop is Host.Shutdown's (the turn is still recovered)
	keeper       string // the keeper of the last event with a Source
	lastProgress time.Time
	stalled      bool
}

// seqBlock is how many event seqs one registry write reserves.
const seqBlock = 1000

func newEntry(spec Spec, s Session, created, active time.Time, spent float64) *entry {
	return &entry{spec: spec, s: s, created: created, active: active, base: spent}
}

// spent is what the session's turns cost so far, over every process.
func (e *entry) spent() float64 {
	cur := e.s.SpentUSD()
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.base + cur
}

// RestartReason is the message on an approval that was pending when the
// host stopped (or crashed): after the restart it is closed as cancelled.
const RestartReason = "the host restarted while this waited for an answer; the tool did not run"

// New returns a host; with IdleAfter set it checks for idle sessions in
// the background until Shutdown. With a Registry it first opens every
// session recorded there; records or sessions that fail are reported by
// LoadErrors, not fatal.
func New(cfg Config) (*Host, error) {
	if cfg.Open == nil {
		return nil, errors.New("host: Config.Open is required")
	}
	h := &Host{cfg: cfg, sessions: map[string]*entry{}, quit: make(chan struct{}), trimSig: make(chan struct{}, 1), startSem: make(chan struct{}, 1)}
	var lost, goneKept []*entry
	if cfg.Registry != nil {
		recs, errs := cfg.Registry.Load()
		h.loadErrs = errs
		for _, rec := range recs {
			s, err := cfg.Open(rec.Spec)
			if err != nil {
				h.loadErrs = append(h.loadErrs, fmt.Errorf("host: reopen %s: %w", rec.Spec.ID, err))
				continue
			}
			s.Log().ResumeAt(rec.NextSeq)
			kept := rec.Kept && s.Capabilities().Keep
			if kept {
				// The agent ran on behind its keeper: its approvals still
				// wait, and come again when it is taken over.
				rec.Pending = nil
			}
			for _, a := range rec.Pending {
				a.Outcome, a.Message = "cancelled", RestartReason
				s.Log().Append(Event{Kind: EventApprovalDone, Approval: &a})
			}
			e := newEntry(rec.Spec, s, rec.Created, rec.LastActive, rec.SpentUSD)
			if rec.Recovery != nil {
				e.rec = rec.Recovery.Clone()
			}
			loaded := e.rec.Clone()
			if !kept {
				e.rec.SelfCheck = "" // its process went with the old host
			}
			if len(rec.Pending) > 0 && len(e.rec.Blockers) == 0 {
				// An approval was open when the host stopped (saved before
				// the watcher saw it, or kept by Shutdown, which ends the
				// turn): the turn waited on a person.
				e.rec.Blockers, e.rec.Active = append([]Approval(nil), rec.Pending...), true
			}
			h.mu.Lock()
			h.sessions[rec.Spec.ID] = e
			h.mu.Unlock()
			if kept {
				// Watched first: the journal the take-over replays updates
				// the turn's state, and an agent that ended mid-turn while
				// no host was attached is recovered from its exit.
				h.watch(e)
				if k, ok := s.(agent.Keeper); ok {
					took, err := k.TakeOver(context.Background())
					if err != nil {
						h.loadErrs = append(h.loadErrs, fmt.Errorf("host: take over %s: %w", rec.Spec.ID, err))
					} else {
						// The journal tail is in the log; decide only once
						// the watcher has applied all of it, else defer.
						if !h.settledAfterTakeOver(e) {
							h.loadErrs = append(h.loadErrs, fmt.Errorf("host: take over %s: the journal was not applied, recovery deferred", rec.Spec.ID))
						} else if !took {
							goneKept = append(goneKept, e) // no keeper runs: the turn is lost
							e.mu.Lock()
							if e.rec.SelfCheck == loaded.SelfCheck && e.rec.Attempts == loaded.Attempts {
								e.rec.SelfCheck = "" // nobody decided since the record: it never arrived
							}
							e.mu.Unlock()
						}
					}
					e.mu.Lock()
					e.progress()
					e.mu.Unlock()
				}
			}
			if len(rec.Pending) > 0 {
				if err := h.save(e); err != nil {
					h.loadErrs = append(h.loadErrs, fmt.Errorf("host: save %s: %w", rec.Spec.ID, err))
				}
			}
			if !kept {
				h.watch(e)
				if r := e.recovery(); r.Active && r.Intervention == "" && r.Failed == "" {
					lost = append(lost, e) // its process went with the old host
				}
			}
		}
	}
	for _, e := range lost {
		h.recover(e, "the host restarted during the turn")
	}
	for _, e := range goneKept {
		h.recover(e, "the kept agent is gone") // a no-op if its exit already did
	}
	if cfg.StallAfter > 0 {
		h.loop.Add(1)
		go h.stallLoop()
	}
	if cfg.IdleAfter > 0 {
		h.loop.Add(1)
		go h.idleLoop()
	}
	if cfg.MaxLive > 0 {
		h.loop.Add(1)
		go h.trimLoop()
	}
	return h, nil
}

// lockStart takes the start lock, or gives up with ctx's error.
func (h *Host) lockStart(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case h.startSem <- struct{}{}:
		if err := ctx.Err(); err != nil { // both were ready: the end wins
			<-h.startSem
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Host) unlockStart() { <-h.startSem }

// quitCtx is a context that ends at Shutdown, for the host's own loops.
func (h *Host) quitCtx() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-h.quit:
		case <-ctx.Done():
		}
		cancel()
	}()
	return ctx, cancel
}

// LoadErrors lists what New could not restore from the registry.
func (h *Host) LoadErrors() []error { return h.loadErrs }

// save writes e's record, if there is a registry.
func (h *Host) save(e *entry) error { return h.saveWith(e, nil) }

// saveWith writes e's record with pending as its open approvals (nil: the
// session's own Pending).
func (h *Host) saveWith(e *entry, pending []Approval) error {
	if h.cfg.Registry == nil {
		return nil
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	if e.removed.Load() { // a late save must not bring a removed session back
		return nil
	}
	e.mu.Lock()
	spec := e.spec
	e.mu.Unlock()
	// The agent took a message at some point: its conversation exists. From
	// the log, not from an event the watcher may have missed.
	spec.Existing = spec.Existing || e.s.Log().Seen(EventAccepted)
	spent := e.spent()
	if sm, ok := e.s.(interface {
		SpentMark() (float64, map[string]int64)
	}); ok {
		// The cost and what it covers, read at once.
		v, counted := sm.SpentMark()
		e.mu.Lock()
		spent = e.base + v
		e.mu.Unlock()
		if len(counted) > 0 {
			spec.Counted = counted
		}
	}
	if pending == nil {
		pending = e.s.Pending()
	}
	var rec *agent.Recovery
	if r := e.recovery(); !r.IsZero() {
		rec = &r
	}
	return h.cfg.Registry.Save(Record{
		Spec: spec, State: e.s.State(), Created: e.created,
		LastActive: e.lastActive(), NextSeq: e.s.Log().Last() + 1,
		Pending: pending, SpentUSD: spent, Kept: e.s.Capabilities().Keep,
		Recovery: rec,
	})
}

// Commit records that a consumer handled the session's events up to seq
// (an EventLog seq) for good. For a session whose agent outlives the host
// (Capabilities.Keep) it saves that event's Source in the Spec, so after a
// host restart the agent, taken over, emits only the events after it; a
// consumer drops repeats by Source. Events without a Source change nothing.
//
// Commit waits (up to CommitWait) until the host's watcher has handled the
// event, so the saved record holds the cursor and the recovery state it
// implies together; CommitContext bounds the wait by a context instead.
func (h *Host) Commit(id string, seq int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), CommitWait)
	defer cancel()
	return h.CommitContext(ctx, id, seq)
}

// CommitWait is how long Commit waits for the watcher to handle the event.
const CommitWait = 10 * time.Second

// settleWait bounds settledAfterTakeOver (a var so tests can shorten it).
var settleWait = CommitWait

// settledAfterTakeOver waits until the watcher applied the whole log (the
// journal tail a take-over appended). If it did not in time, recovery must
// not decide on a half-applied turn: it says so in the log and reports
// false, and the next host start or a Retry decides.
func (h *Host) settledAfterTakeOver(e *entry) bool {
	ctx, cancel := h.quitCtx()
	defer cancel()
	ctx, cancel2 := context.WithTimeout(ctx, settleWait)
	defer cancel2()
	err := e.waitApplied(ctx, e.s.Log().Last())
	if err == nil {
		return true
	}
	e.s.Log().Append(Event{Kind: EventOther, Text: "recovery deferred: the replay was not applied", Err: err.Error()})
	return false
}

// CommitContext is Commit with the wait for the watcher bounded by ctx; on
// ctx's end nothing is saved and its error is returned. It never waits for
// a watcher that is not running (after Shutdown or Remove it just saves).
func (h *Host) CommitContext(ctx context.Context, id string, seq int64) error {
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	evs, err := e.s.Log().Since(seq - 1)
	if err != nil {
		return err
	}
	if len(evs) == 0 || evs[0].Seq != seq {
		return fmt.Errorf("host: %s: no event %d", id, seq)
	}
	src := evs[0].Source
	if src == nil {
		return nil
	}
	// The cursor must not outrun the recovery state: the record carries
	// both, so the watcher applies the event first.
	if err := e.waitApplied(ctx, seq); err != nil {
		return fmt.Errorf("host: %s: commit %d: the watcher has not handled it: %w", id, seq, err)
	}
	// One commit at a time; the watermark moves only once it is saved, so
	// a retry after a failed write writes again.
	e.commitMu.Lock()
	defer e.commitMu.Unlock()
	e.mu.Lock()
	prev, prevAt := e.spec.Committed, e.spec.CommittedAt
	if seq < prevAt || seq == prevAt && e.committedSaved {
		e.mu.Unlock()
		return nil // already past it (a late commit of an older event), or saved
	}
	if prev != nil && prev.Keeper == src.Keeper && (src.Seq < prev.Seq || src.Seq == prev.Seq && src.Part <= prev.Part) {
		// A later log event with an earlier Source (a pending approval
		// announced again at attach): the journal cursor never moves back.
		e.mu.Unlock()
		return nil
	}
	c := *src
	e.spec.Committed, e.spec.CommittedAt = &c, seq
	e.mu.Unlock()
	if err := h.save(e); err != nil {
		e.mu.Lock()
		e.spec.Committed, e.spec.CommittedAt, e.committedSaved = prev, prevAt, false
		e.mu.Unlock()
		return err
	}
	e.mu.Lock()
	e.committedSaved = true
	e.mu.Unlock()
	return nil
}

// markApplied records that the watcher handled the log through seq.
func (e *entry) markApplied(seq int64) {
	e.appliedMu.Lock()
	if seq > e.applied {
		e.applied = seq
	}
	e.notifyApplied()
	e.appliedMu.Unlock()
}

// setWatching sets whether a watcher runs (a stopped one waits for nobody).
func (e *entry) setWatching(on bool) {
	e.appliedMu.Lock()
	e.watching = on
	e.notifyApplied()
	e.appliedMu.Unlock()
}

// notifyApplied wakes the waiters; callers hold appliedMu.
func (e *entry) notifyApplied() {
	if e.appliedCh != nil {
		close(e.appliedCh)
	}
	e.appliedCh = make(chan struct{})
}

// waitApplied blocks until the watcher handled the log through seq. It fails
// when ctx ends (its error) or the watcher stopped below seq: nothing will
// apply the event, so it must not be certified.
func (e *entry) waitApplied(ctx context.Context, seq int64) error {
	for {
		e.appliedMu.Lock()
		if e.applied >= seq {
			e.appliedMu.Unlock()
			return nil
		}
		if !e.watching {
			e.appliedMu.Unlock()
			return fmt.Errorf("the watcher stopped at event %d, before %d", e.applied, seq)
		}
		if e.appliedCh == nil {
			e.appliedCh = make(chan struct{})
		}
		ch := e.appliedCh
		e.appliedMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// watch follows e's events for the session's life: it saves the record
// when the agent takes a message, an approval opens or settles, a turn ends
// or the agent exits, so the registry is current even if the host crashes,
// and passes turn costs on to the host Budget. It runs until e.stopWatch,
// which waits until the events already in the log are handled. Costs come
// from Session.SpentUSD, not from the events, so a watcher that falls
// behind loses none. With a registry it also makes the log reserve its
// seqs there (EventLog.Reserve), so a seq is never handed out twice.
func (h *Host) watch(e *entry) {
	if r := h.cfg.Registry; r != nil {
		id := e.spec.ID
		// Runs inside an Append, maybe under the session's own locks: it
		// takes only seqMu and calls nothing of the host or the session.
		e.s.Log().Reserve(seqBlock, func(next int64) error {
			e.seqMu.Lock()
			defer e.seqMu.Unlock()
			if e.removed.Load() {
				return nil
			}
			err := r.ReserveSeq(id, next)
			if err != nil && h.cfg.OnSaveError != nil {
				go h.cfg.OnSaveError(id, err) // it may call the host
			}
			return err
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.stopWatch = func() { cancel(); <-done }
	cursor := e.s.Log().Tail() // now, so no event after this call is missed
	e.appliedMu.Lock()
	e.applied = cursor
	e.appliedMu.Unlock()
	e.setWatching(true)
	go func() {
		defer close(done)
		defer e.setWatching(false)
		for ctx.Err() == nil {
			ch, err := e.s.Log().Follow(ctx, cursor)
			if testWatchGap != nil && testWatchGap() {
				err = &GapError{After: cursor}
			}
			switch {
			case errors.Is(err, ErrGap):
				// Fell behind: the events are gone, the state is not. Take
				// the cursor first, so an event after the snapshot is seen.
				cursor = e.s.Log().Tail()
				if testAfterGapCursor != nil {
					testAfterGapCursor(e.s)
				}
				// The skipped events never reached the turn's recovery
				// state: say so in the record, and only then move the
				// applied mark past them.
				e.mu.Lock()
				e.rec.Incomplete = true
				e.mu.Unlock()
				h.account(e)
				h.saved(e)
				e.markApplied(cursor)
				continue
			case err != nil:
				return // the log is closed
			}
			for ev := range ch {
				cursor = ev.Seq
				h.observe(e, ev)
				e.markApplied(ev.Seq)
			}
			// The channel ends on ctx, on a closed log, or when this watcher
			// fell behind; the next Follow tells which.
		}
		// Stopped: handle what is already in the log (Shutdown saves next).
		if evs, err := e.s.Log().Since(cursor); err == nil {
			for _, ev := range evs {
				h.observe(e, ev)
				e.markApplied(ev.Seq)
			}
		}
	}()
}

// Test hooks for the watcher's gap recovery (set only by tests, before the
// host starts): testWatchGap makes a Follow look like a gap, and
// testAfterGapCursor runs right after the cursor is taken; testObserved sees
// every event the watcher acts on.
var (
	testWatchGap       func() bool
	testAfterGapCursor func(Session)
	testObserved       func(Event)
	// testBeforeObserve runs before the watcher acts on an event (it may block).
	testBeforeObserve func(Event)
)

// observe acts on one event of e for the watcher.
func (h *Host) observe(e *entry, ev Event) {
	if testBeforeObserve != nil {
		testBeforeObserve(ev)
	}
	if testObserved != nil {
		testObserved(ev)
	}
	if save, lost := e.track(ev); lost {
		h.recover(e, "the agent's process ended ("+orUnknown(ev.Err)+")")
		return
	} else if ev.Kind == EventExited && ev.Detached {
		h.reattach(e) // re-attach: nothing is retried
	} else if save && ev.Kind != EventAccepted {
		h.saved(e)
	}
	switch ev.Kind {
	case EventAccepted:
		h.saved(e)
		e.mu.Lock()
		first := !e.spec.Existing
		e.spec.Existing = true
		e.mu.Unlock()
		if first {
			h.saved(e)
		}
	case EventApproval, EventApprovalDone, EventTurnEnd, EventExited:
		if ev.Kind == EventTurnEnd {
			h.account(e)
			h.wantTrim() // a session may be idle now: make room
		}
		h.saved(e)
	}
}

// account adds to the host Budget what e's turns cost since the last call.
func (h *Host) account(e *entry) {
	if h.cfg.Budget == nil {
		return
	}
	cur := e.s.SpentUSD()
	e.mu.Lock()
	d := cur - e.budgeted
	if d <= 0 {
		e.mu.Unlock()
		return
	}
	// Booked and marked in one step under e.mu, so a capErr (which accounts
	// first) never sees the cost in neither place, nor in both.
	fire := h.cfg.Budget.Book(e.spec.ID, d)
	e.budgeted += d
	e.mu.Unlock()
	// The Budget's callbacks on a goroutine of their own: account runs under
	// a Send's opMu too, and a callback may call the host (even send).
	go fire()
}

// capErr is the cap that forbids a new turn in e, if any.
func (h *Host) capErr(e *entry) error {
	if h.cfg.Budget != nil {
		// Every session's cost so far, not only what the watchers booked:
		// a watcher may not have reached a turn that already ended.
		for _, x := range h.entries() {
			h.account(x)
		}
	}
	h.account(e)
	spent := e.spent()
	e.mu.Lock()
	max := e.spec.MaxCostUSD
	e.mu.Unlock()
	if max > 0 && spent >= max {
		return &SpendCapError{ID: e.spec.ID, SpentUSD: spent, MaxUSD: max}
	}
	if b := h.cfg.Budget; b != nil && b.Exceeded() {
		return &SpendCapError{ID: e.spec.ID, SpentUSD: b.Spent(), MaxUSD: b.Max(), Host: true}
	}
	return nil
}

// SetMaxCost changes a session's spend cap (0: none) and records it.
func (h *Host) SetMaxCost(id string, usd float64) error {
	return h.change(id, func(e *entry) error {
		e.mu.Lock()
		e.spec.MaxCostUSD = usd
		e.mu.Unlock()
		return nil
	})
}

// saved is save for after Create: a failure goes to OnSaveError.
func (h *Host) saved(e *entry) {
	if err := h.save(e); err != nil && h.cfg.OnSaveError != nil {
		h.cfg.OnSaveError(e.spec.ID, err)
	}
}

// Create opens a session (its agent starts on the first Send) and keeps it.
func (h *Host) Create(spec Spec) (Session, error) {
	h.mu.Lock()
	if h.shutdown {
		h.mu.Unlock()
		return nil, ErrShutdown
	}
	if _, ok := h.sessions[spec.ID]; ok && spec.ID != "" {
		h.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrExists, spec.ID)
	}
	h.mu.Unlock()

	undo := func() {}
	if spec.Worktree != nil {
		var err error
		if spec, undo, err = addWorktree(context.Background(), h.cfg.WorktreeDir, spec); err != nil {
			return nil, err
		}
	}
	s, err := h.cfg.Open(spec)
	if err != nil {
		undo()
		return nil, err
	}
	spec.ID = s.ID()
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.sessions[spec.ID]; ok || h.shutdown {
		_ = s.Close()
		undo()
		if h.shutdown {
			return nil, ErrShutdown
		}
		return nil, fmt.Errorf("%w: %s", ErrExists, spec.ID)
	}
	e := newEntry(spec, s, now, now, 0)
	if err := h.save(e); err != nil {
		_ = s.Close()
		undo()
		return nil, fmt.Errorf("host: save %s: %w", spec.ID, err)
	}
	h.sessions[spec.ID] = e
	h.watch(e)
	return s, nil
}

// Get returns a session by id.
func (h *Host) Get(id string) (Session, error) {
	e, err := h.entry(id)
	if err != nil {
		return nil, err
	}
	return e.s, nil
}

func (h *Host) entry(id string) (*entry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.sessions[id]
	if e == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return e, nil
}

func (h *Host) entries() []*entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*entry, 0, len(h.sessions))
	for _, e := range h.sessions {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b *entry) int { return a.created.Compare(b.created) })
	return out
}

// List reports every session, oldest first.
func (h *Host) List() []Info {
	var out []Info
	for _, e := range h.entries() {
		e.mu.Lock()
		spec := e.spec
		e.mu.Unlock()
		spent := e.spent()
		out = append(out, Info{
			SpentUSD: spent,
			Spec:     spec, State: e.state(), Created: e.created,
			LastActive: e.lastActive(), LastSeq: e.s.Log().Last(),
			Tasks: e.s.Tasks(), Capabilities: e.s.Capabilities(),
		})
	}
	return out
}

// lastActive is the later of the last host call and the last event.
func (e *entry) lastActive() time.Time {
	e.mu.Lock()
	t := e.active
	e.mu.Unlock()
	if evs, err := e.s.Log().Since(e.s.Log().Last() - 1); err == nil && len(evs) == 1 && evs[0].Time.After(t) {
		t = evs[0].Time
	}
	return t
}

func (e *entry) touch() {
	e.mu.Lock()
	e.active = time.Now()
	e.mu.Unlock()
}

func live(st State) bool { return st == StateLive || st == StateBusy }

// Send writes a message to a session, starting its agent if needed (and
// making room under MaxLive first).
func (h *Host) Send(ctx context.Context, id, text string) error {
	return h.personSends(ctx, id, func(s Session) error { return s.Send(ctx, text) })
}

// SendParts is Send for a message with images and file references (see
// Session.SendParts).
func (h *Host) SendParts(ctx context.Context, id string, parts []Part) error {
	return h.personSends(ctx, id, func(s Session) error { return s.SendParts(ctx, parts) })
}

// Reacquire takes a released session back (see Session.Reacquire), making
// room under MaxLive first.
func (h *Host) Reacquire(ctx context.Context, id string) error {
	return h.start(ctx, id, func(s Session) error { return s.Reacquire(ctx) }, false)
}

func (h *Host) start(ctx context.Context, id string, do func(Session) error, sends bool) error {
	h.mu.Lock()
	down := h.shutdown
	h.mu.Unlock()
	if down {
		return ErrShutdown
	}
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	e.touch()
	wasLive, err := h.startLocked(ctx, e, do, sends)
	if err == nil && wasLive {
		// Its agent may have died after the look and been started again by
		// do, past MaxLive: let trimLoop check.
		h.wantTrim()
	}
	return err
}

// startLocked is start under e.opMu. wasLive: the agent was running when
// it looked, so no room was made for it.
func (h *Host) startLocked(ctx context.Context, e *entry, do func(Session) error, sends bool) (wasLive bool, err error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	// Again under opMu: Shutdown and Remove take it before they stop the
	// agent, so after this no start can follow them.
	h.mu.Lock()
	down := h.shutdown
	h.mu.Unlock()
	switch {
	case down:
		return false, ErrShutdown
	case e.removed.Load():
		return false, fmt.Errorf("%w: %s", ErrNotFound, e.spec.ID)
	}
	if sends {
		if err := h.capErr(e); err != nil {
			return false, err
		}
	}
	wasLive = live(e.s.State())
	if !wasLive {
		if err := h.lockStart(ctx); err != nil {
			return false, err
		}
		defer h.unlockStart()
		if err := h.makeRoom(ctx, e); err != nil {
			return false, err
		}
	}
	// Existing is set by the watcher once the agent takes the message: a
	// write the agent never read leaves no conversation to resume.
	err = do(e.s)
	h.saved(e)
	return wasLive, err
}

// wantTrim asks trimLoop to check MaxLive; it never waits.
func (h *Host) wantTrim() {
	if h.cfg.MaxLive <= 0 {
		return
	}
	select {
	case h.trimSig <- struct{}{}:
	default: // one is pending already
	}
}

// trimLoop stops idle sessions while more agents run than MaxLive: after a
// start that found its agent live (it may have died and been started again
// past the cap) and at every turn end (a busy session may be idle now). It
// is its own goroutine, so the callers (the watcher among them, which
// Remove and Shutdown wait for) never wait for a Stop. While the host is
// over the cap and every live session is busy, it looks again every
// trimRetry. It ends at Shutdown.
func (h *Host) trimLoop() {
	defer h.loop.Done()
	ctx, cancel := h.quitCtx()
	defer cancel()
	for {
		select {
		case <-h.quit:
			return
		case <-h.trimSig:
		}
		for h.overCap() {
			if h.lockStart(ctx) != nil {
				return // shut down
			}
			// Bounded, so a slow Stop does not hold the start lock for good.
			attempt, done := context.WithTimeout(ctx, trimAttempt)
			err := h.makeRoom(attempt, nil)
			done()
			h.unlockStart()
			if err == nil {
				break
			}
			select { // all busy (or stopping one failed): look again later
			case <-h.quit:
				return
			case <-time.After(trimRetry):
			}
		}
	}
}

// trimRetry is how often trimLoop looks again while it cannot get under
// MaxLive; trimAttempt bounds one try (the Stops it makes).
var trimRetry, trimAttempt = 200 * time.Millisecond, 30 * time.Second

// overCap reports whether more agents run than MaxLive.
func (h *Host) overCap() bool {
	n := 0
	for _, o := range h.entries() {
		if live(o.s.State()) {
			n++
		}
	}
	return n > h.cfg.MaxLive
}

// makeRoom stops the least recently active live, not busy session while
// starting e would exceed MaxLive. Callers hold the start lock (lockStart).
func (h *Host) makeRoom(ctx context.Context, e *entry) error {
	if h.cfg.MaxLive <= 0 {
		return nil
	}
	for {
		var running []*entry
		var victim *entry
		for _, o := range h.entries() {
			if o == e {
				continue
			}
			st := o.s.State()
			if !live(st) {
				continue
			}
			running = append(running, o)
			if st == StateLive && (victim == nil || o.lastActive().Before(victim.lastActive())) {
				victim = o
			}
		}
		limit := h.cfg.MaxLive // room for e: the others stay below the cap
		if e == nil {
			limit++ // no new one: all of them may reach it
		}
		if len(running) < limit {
			return nil
		}
		if victim == nil {
			return fmt.Errorf("%w (%d live)", ErrTooManyLive, len(running))
		}
		if !victim.opMu.TryLock() {
			// An operation is starting a turn there: it is busy, not idle.
			// Wait a moment and look again.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		var err error
		if victim.s.State() == StateLive { // still idle now that we hold it
			err = victim.s.Stop(ctx)
		}
		victim.opMu.Unlock()
		h.saved(victim)
		if err != nil {
			return fmt.Errorf("host: stop %s to make room: %w", victim.spec.ID, err)
		}
	}
}

func (h *Host) idleLoop() {
	defer h.loop.Done()
	ctx, cancel := h.quitCtx()
	defer cancel()
	tick := max(h.cfg.IdleAfter/4, 10*time.Millisecond)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-h.quit:
			return
		case <-t.C:
			h.stopIdle(ctx)
		}
	}
}

// stopIdle stops every live session idle for IdleAfter or longer. ctx ends
// at Shutdown.
func (h *Host) stopIdle(ctx context.Context) {
	for _, e := range h.entries() {
		if e.s.State() == StateLive && time.Since(e.lastActive()) >= h.cfg.IdleAfter {
			if h.lockStart(ctx) != nil { // not while a start is choosing who to stop
				return
			}
			if e.opMu.TryLock() { // and not while an operation runs on it
				if e.s.State() == StateLive && time.Since(e.lastActive()) >= h.cfg.IdleAfter {
					_ = e.s.Stop(ctx)
					h.saved(e)
				}
				e.opMu.Unlock()
			}
			h.unlockStart()
		}
	}
}

// SetModel changes a session's model (see Session.SetModel) and records it
// in its Spec.
func (h *Host) SetModel(ctx context.Context, id, model string) error {
	return h.change(id, func(e *entry) error {
		if err := e.s.SetModel(ctx, model); err != nil {
			return err
		}
		e.mu.Lock()
		e.spec.Model = model
		e.mu.Unlock()
		return nil
	})
}

// SetPermissionMode changes a session's permission mode (see
// Session.SetPermissionMode) and records it in its Spec.
func (h *Host) SetPermissionMode(ctx context.Context, id, mode string) error {
	return h.change(id, func(e *entry) error {
		if err := e.s.SetPermissionMode(ctx, mode); err != nil {
			return err
		}
		e.mu.Lock()
		e.spec.PermissionMode = mode
		e.mu.Unlock()
		return nil
	})
}

// change runs f on a session's entry under its opMu, then saves it. f takes
// e.mu itself to change the spec, and never holds it while calling the
// Session (which may be appending to its log, which may be reserving seqs).
func (h *Host) change(id string, f func(*entry) error) error {
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	e.opMu.Lock()
	err = f(e)
	e.opMu.Unlock()
	if err != nil {
		return err
	}
	h.saved(e)
	return nil
}

// Compact compacts a session's conversation, starting its agent if needed
// (making room under MaxLive first).
func (h *Host) Compact(ctx context.Context, id string) error {
	return h.start(ctx, id, func(s Session) error { return s.Compact(ctx) }, true)
}

// StopTask stops one background task (a sub-agent) of a session. A session
// whose agent is not running has none: that is not an error.
func (h *Host) StopTask(ctx context.Context, id, taskID string) error {
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	e.touch()
	return e.s.StopTask(ctx, taskID)
}

// Remove closes a session for good and forgets it. The id stays taken (and
// the agent counted under MaxLive) until the session is closed and its
// record deleted.
func (h *Host) Remove(id string) error {
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	// After the operations running on it; with every lock that writes its
	// record or reserves its seqs, so no such write follows the delete.
	e.opMu.Lock()
	defer e.opMu.Unlock()
	e.saveMu.Lock()
	e.seqMu.Lock()
	gone := e.removed.Swap(true)
	e.seqMu.Unlock()
	e.saveMu.Unlock()
	if gone {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	defer func() {
		h.mu.Lock()
		if h.sessions[id] == e {
			delete(h.sessions, id)
		}
		h.mu.Unlock()
	}()
	e.stopWatch()
	err = e.s.Close()
	if h.cfg.Registry != nil {
		err = errors.Join(err, h.cfg.Registry.Delete(id))
	}
	if w := e.spec.Worktree; w != nil {
		ctx := context.Background()
		if why := worktreeBusy(ctx, w); why != "" {
			err = errors.Join(err, &WorktreeKeptError{Dir: w.Dir, Branch: w.Branch, Reason: why})
		} else {
			git := workspace.New("", nil)
			if _, e := git.RunGit(ctx, w.Repo, "worktree", "remove", w.Dir); e != nil {
				err = errors.Join(err, e)
			} else if _, e := git.RunGit(ctx, w.Repo, "branch", "-d", w.Branch); e != nil {
				err = errors.Join(err, e)
			}
		}
	}
	return err
}

// ErrWorktreeKept: Remove removed the session but left its worktree,
// because the worktree holds work (see WorktreeKeptError).
var ErrWorktreeKept = errors.New("host: worktree kept")

// WorktreeKeptError says which worktree Remove left and why.
type WorktreeKeptError struct {
	Dir, Branch, Reason string
}

func (e *WorktreeKeptError) Error() string {
	return fmt.Sprintf("host: worktree %s (branch %s) kept: %s", e.Dir, e.Branch, e.Reason)
}

func (e *WorktreeKeptError) Is(target error) bool { return target == ErrWorktreeKept }

// Shutdown stops every session's agent (a running turn is interrupted and
// ends cleanly) in parallel, keeping the sessions themselves so they can be
// opened again after a restart. Approvals still pending are recorded, so
// the next host closes them with RestartReason. It waits until all have
// stopped or ctx ends. After Shutdown the host takes no new sessions or
// sends.
func (h *Host) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	if h.shutdown {
		h.mu.Unlock()
		return nil
	}
	h.shutdown = true
	close(h.quit)
	h.mu.Unlock()

	// The host's loops end at quit, but one may be in a Stop that does not
	// heed a context: waiting for them counts against ctx too. A Stop they
	// run holds the session's opMu, so the stop below follows it.
	es := h.entries()
	errs := make([]error, len(es))
	var wg sync.WaitGroup
	for i, e := range es {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Under opMu: a start that is running ends first, and none
			// follows (it sees shutdown under opMu).
			e.opMu.Lock()
			defer e.opMu.Unlock()
			e.mu.Lock()
			e.hostStop = true // this stop leaves a running turn to be recovered
			e.mu.Unlock()
			pending := e.s.Pending() // Stop withdraws them; keep the list
			var stopErr error
			if k, ok := e.s.(agent.Keeper); ok && e.s.Capabilities().Keep {
				stopErr = k.Detach(ctx) // the agent runs on; the next host takes it over
			} else {
				stopErr = e.s.Stop(ctx)
			}
			if stopErr != nil {
				errs[i] = fmt.Errorf("%s: %w", e.spec.ID, stopErr)
			}
			// After Stop: the interrupted turn's cost is in SpentUSD.
			e.stopWatch()
			h.account(e)
			if err := h.saveWith(e, pending); err != nil {
				errs[i] = errors.Join(errs[i], fmt.Errorf("%s: save: %w", e.spec.ID, err))
			} else if r := h.cfg.Registry; r != nil && stopErr == nil {
				// Stopped cleanly: the record's NextSeq is exact, so a UI's
				// cursor carries on after the restart without a gap.
				e.seqMu.Lock()
				if err := r.ClearSeq(e.spec.ID); err != nil {
					errs[i] = errors.Join(errs[i], fmt.Errorf("%s: %w", e.spec.ID, err))
				}
				e.seqMu.Unlock()
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); h.loop.Wait(); close(done) }()
	select {
	case <-done:
		return errors.Join(errs...)
	case <-ctx.Done():
		return fmt.Errorf("host: shutdown: %w", ctx.Err())
	}
}

// personSends runs a person's own message: once the session took it, it
// ends an intervention or a failure (it begins a turn of its own). A send
// that is refused changes nothing: the hold stays, in memory and on disk.
func (h *Host) personSends(ctx context.Context, id string, send func(Session) error) error {
	e, _ := h.entry(id) // start reports an unknown id
	return h.start(ctx, id, func(s Session) error {
		if err := send(s); err != nil {
			return err
		}
		if e != nil {
			e.mu.Lock()
			e.rec.Intervention, e.rec.Failed = "", ""
			e.mu.Unlock() // start saves the record next
		}
		return nil
	}, true)
}

func orUnknown(s string) string {
	if s == "" {
		return "no error reported"
	}
	return s
}

// state is the session's state as the host shows it: intervention or
// failed while recovery holds it and no agent runs.
func (e *entry) state() State {
	st := e.s.State()
	if held := e.heldState(); held != "" && !live(st) {
		return held
	}
	return st
}
