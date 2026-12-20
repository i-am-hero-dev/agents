package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// Recovery: what the host does when a session's agent process is lost
// during a turn.
//
// The rule: a kept session (Capabilities.Keep: the agent runs behind a
// keeper and outlives the host) is NEVER resumed automatically. If its turn
// may be lost or its state is in doubt (the process exited, a take-over
// found no agent or failed), it goes to intervention and a person calls
// Host.Retry: Retry first takes the agent over, and if one runs it only
// lifts the hold; if none runs it sends the self-check message.
//
// An ordinary session (one host, one process, the watcher sees every event)
// is recovered by itself:
//
//   - If the turn waited on a person (an approval, a question, a user stop),
//     or its state is Incomplete (the watcher skipped events), the session
//     enters intervention and nothing runs; the old approval is closed, and
//     a retry makes the agent ask again under a new id.
//   - Otherwise the conversation is resumed with a self-check message
//     (Config.RecoveryMessage), at most MaxRecoveries times per turn; after
//     that the session is failed.
//
// What counts as "waited on a person": an approval event (EventApproval).
// claudehost reports a question (AskUserQuestion) as an approval, so it is
// covered. There is no event for a wait on a secret: a provider that waits
// on a secret must report it as an approval to be treated as person-blocked.
//
// The turn's state (agent.Recovery) is saved in the registry before
// anything is resumed, so the count holds across host restarts. If that
// save fails nothing is resumed: the turn is failed in memory (a Retry may
// try again). A resume that cannot start for a definite reason (a spend
// cap, a provider error) fails the turn; one cut short by Shutdown or by
// ErrTooManyLive leaves the saved decision as it is, so the next host (or
// a Retry) recovers it.
//
// A deliberate stop (EventStopped then EventExited: Release, Remove, Close,
// idle, a person's Stop) that ends no turn clears Active: nothing is
// recovered after it. A stop by Host.Shutdown keeps Active, and the next
// host recovers the turn (a kept one goes to intervention).
//
// A turn waits on a person while any approval is open (Recovery.Blockers).
// Only the self-check message the host sent (the exact text) continues the
// turn; any other accepted message begins a new one, resets the turn's
// state and forgets a pending self-check.
//
// Kept sessions: events whose Source is at or before Spec.Committed of the
// same keeper are not counted again (a journal replay after a take-over),
// except approvals, which come again on purpose; an EventExited from a
// keeper other than the one last seen is ignored.

// DefaultMaxRecoveries is MaxRecoveries when Config leaves it 0.
const DefaultMaxRecoveries = 3

func (h *Host) maxRecoveries() int {
	if h.cfg.MaxRecoveries == 0 {
		return DefaultMaxRecoveries
	}
	return max(h.cfg.MaxRecoveries, 0)
}

func (h *Host) recoveryMessage(r agent.Recovery) string {
	if h.cfg.RecoveryMessage != nil {
		return h.cfg.RecoveryMessage(r)
	}
	return agent.RecoveryMessage(r)
}

// track updates e's Recovery from one event. save: the record should be
// written; lost: the process ended during a turn, not on purpose.
func (e *entry) track(ev Event) (save, lost bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := &e.rec
	if e.replayed(ev) {
		return false, false
	}
	switch ev.Kind {
	case EventAccepted:
		if !ev.Steer {
			if r.SelfCheck != "" && ev.Text == r.SelfCheck {
				r.SelfCheck = "" // the self-check message: the same turn
			} else {
				// A person's message: a turn of its own, observed from its start.
				r.Turn++
				r.Attempts = 0
				r.SelfCheck, r.Incomplete, r.UserStop = "", false, false
				r.Blockers, r.InFlight = nil, nil
			}
		}
		r.Active, r.UserStop, r.Intervention, r.Failed = true, false, "", ""
		e.progress()
		return true, false
	case EventToolUse:
		if ev.Agent == nil && ev.Tool != nil {
			t := *ev.Tool
			r.InFlight = &t
		}
		e.progress()
		return true, false
	case EventToolResult:
		if ev.Agent == nil && ev.Tool != nil && r.InFlight != nil && r.InFlight.ID == ev.Tool.ID {
			r.InFlight = nil
		}
		e.progress()
		return true, false
	case EventText:
		e.progress()
	case EventApproval:
		if r.Active && ev.Approval != nil {
			a := *ev.Approval
			if i := blockerIndex(r.Blockers, a.ID); i >= 0 {
				r.Blockers[i] = a
			} else {
				r.Blockers = append(r.Blockers, a)
			}
		}
	case EventApprovalDone:
		// Cancelled is no decision (the process went, or the turn was
		// interrupted and ends next): the turn still waited on a person,
		// unless a sub-agent asked (it is gone, the main turn is not held).
		if ev.Approval != nil {
			if i := blockerIndex(r.Blockers, ev.Approval.ID); i >= 0 {
				cancelled := ev.Approval.Outcome == "cancelled"
				if !cancelled || r.Blockers[i].AgentID != "" || ev.Approval.AgentID != "" {
					r.Blockers = append(r.Blockers[:i:i], r.Blockers[i+1:]...)
					if len(r.Blockers) == 0 {
						r.Blockers = nil
					}
					if !cancelled {
						e.progress()
					}
				}
			}
		}
	case EventTurnEnd:
		r.Active, r.InFlight, r.Blockers, r.UserStop = false, nil, nil, false
		e.stalled = false
	case EventStopped:
		e.stopping = true
	case EventStarted:
		e.stopping = false
	case EventExited:
		if e.stopping && !e.hostStop && !ev.Detached && r.Active {
			// Stopped on purpose with no turn end: not a loss, nothing to
			// recover (Host.Shutdown is the exception, see above).
			r.Active, r.InFlight, r.Blockers, r.UserStop = false, nil, nil, false
			e.stopping = false
			return true, false
		}
		lost = r.Active && !e.stopping && !ev.Detached && r.Intervention == "" && r.Failed == ""
		if !ev.Detached {
			e.stopping = false // reattach reads it for a detached exit
		}
		return lost, lost
	}
	return false, false
}

func blockerIndex(bs []Approval, id string) int {
	for i := range bs {
		if bs[i].ID == id {
			return i
		}
	}
	return -1
}

// replayed reports whether ev repeats something already handled (see the
// package comment). Callers hold e.mu.
func (e *entry) replayed(ev Event) bool {
	src := ev.Source
	if src == nil {
		return false
	}
	if ev.Kind == EventExited {
		return e.keeper != "" && src.Keeper != e.keeper
	}
	if c := e.spec.Committed; c != nil && c.Keeper == src.Keeper && ev.Kind != EventApproval &&
		(src.Seq < c.Seq || src.Seq == c.Seq && src.Part <= c.Part) {
		return true
	}
	e.keeper = src.Keeper
	return false
}

// progress marks meaningful progress of the turn. Callers hold e.mu.
func (e *entry) progress() {
	e.lastProgress = time.Now()
	e.stalled = false
}

// recovery returns a copy of e's Recovery.
func (e *entry) recovery() agent.Recovery {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rec.Clone()
}

// recover decides what a lost turn gets (see the package comment above),
// saves that decision, then acts on it: why says how the process was lost.
func (h *Host) recover(e *entry, why string) {
	kept := e.s.Capabilities().Keep // before e.mu: the session may call back under its own locks
	e.mu.Lock()
	r := &e.rec
	if !r.Active || r.Intervention != "" || r.Failed != "" || (r.SelfCheck != "" && !kept && !r.Incomplete) {
		e.mu.Unlock() // already decided (an exit and a take-over both report it)
		return
	}
	var msg string
	var kind EventKind
	switch {
	case r.Incomplete:
		r.Intervention = why + ": recovery state incomplete (events were skipped)"
		kind = agent.EventIntervention
	case len(r.Blockers) > 0:
		b := r.Blockers[0]
		r.Intervention = fmt.Sprintf("%s while the turn waited for a decision on %s (%s); its request is closed, a retry asks again", why, b.Tool, b.ID)
		r.Blockers = nil
		kind = agent.EventIntervention
	case r.UserStop:
		r.Intervention = why + " after a person stopped the turn"
		kind = agent.EventIntervention
	case kept:
		r.Intervention = why + "; a kept agent is not resumed automatically, Retry resumes it"
		kind = agent.EventIntervention
	case r.Attempts >= h.maxRecoveries():
		r.Failed = fmt.Sprintf("%s; gave up after %d recoveries of this turn", why, r.Attempts)
		kind = agent.EventIntervention
	default:
		r.Attempts++
		msg = h.recoveryMessage(r.Clone())
		r.SelfCheck = msg
		kind = agent.EventRecovered
	}
	if r.Intervention != "" {
		r.SelfCheck = ""
	}
	text := r.Intervention + r.Failed
	e.mu.Unlock()
	// The decision is on disk before anything runs.
	if err := h.save(e); err != nil {
		if h.cfg.OnSaveError != nil {
			go h.cfg.OnSaveError(e.spec.ID, err)
		}
		if msg != "" {
			// Not saved: a resume could not be counted across a restart.
			text = fmt.Sprintf("could not save the recovery decision: %v", err)
			e.mu.Lock()
			e.rec.SelfCheck = ""
			e.rec.Failed = text
			e.mu.Unlock()
			e.s.Log().Append(Event{Kind: agent.EventIntervention, Text: text})
			return
		}
	}
	if msg == "" {
		e.s.Log().Append(Event{Kind: kind, Text: text})
		return
	}
	e.s.Log().Append(Event{Kind: kind, Text: msg})
	go func() {
		ctx, cancel := h.quitCtx()
		defer cancel()
		err := h.start(ctx, e.spec.ID, func(s Session) error { return s.Send(ctx, msg) }, true)
		if err == nil {
			return
		}
		// Shutdown (or too many live agents) cut the resume short: the
		// decision on disk stays, the next host recovers the turn.
		postponed := errors.Is(err, ErrShutdown) || errors.Is(err, ErrTooManyLive) || ctx.Err() != nil
		e.mu.Lock()
		e.rec.SelfCheck = ""
		if !postponed {
			e.rec.Failed = fmt.Sprintf("resume failed: %v", err)
		}
		e.mu.Unlock()
		if postponed {
			e.s.Log().Append(Event{Kind: EventOther, Text: "recovery postponed", Err: err.Error()})
			return
		}
		h.saved(e) // not Active with no hold: a person decides
		e.s.Log().Append(Event{Kind: EventOther, Text: "recovery failed", Err: err.Error()})
	}()
}

// Retry is a person's go-ahead for a session in intervention (or failed).
// For a kept session whose agent still runs it only lifts the hold; else
// the conversation is resumed with the self-check message, and anything
// the agent needs approved it asks for again, under a new id. A person's
// go-ahead is a fresh start for the cap: Attempts is reset to 0 before this
// attempt is counted (so it becomes 1). If the start fails, the hold, the
// attempt count and the record are put back as they were.
func (h *Host) Retry(ctx context.Context, id string) error {
	if h.isDown() {
		return ErrShutdown
	}
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	e.retryMu.Lock() // one Retry at a time; the hold is read under it
	defer e.retryMu.Unlock()
	e.mu.Lock()
	held := e.rec.Intervention != "" || e.rec.Failed != ""
	hold0 := e.rec.Intervention + "\x00" + e.rec.Failed
	turn0 := e.rec.Turn
	e.mu.Unlock()
	if !held {
		return fmt.Errorf("host: %s: nothing to retry", id)
	}
	if k, ok := e.s.(agent.Keeper); ok && e.s.Capabilities().Keep {
		// A kept agent may still run: take it over, and only lift the hold.
		took, err := k.TakeOver(ctx)
		if err != nil {
			return err
		}
		if !took {
			// TakeOver may have replayed the journal: if the turn ended
			// there, nothing is left to check.
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := e.waitApplied(wctx, e.s.Log().Last())
			cancel()
			if err != nil {
				return fmt.Errorf("host: %s: retry: %w", id, err)
			}
			e.mu.Lock()
			took = !e.rec.Active
			e.mu.Unlock()
			if took {
				return h.liftIfSame(ctx, e, nil, hold0, turn0, "retry: the turn had already ended")
			}
		} else {
			return h.liftIfSame(ctx, e, k, hold0, turn0, "retry: the kept agent is still running")
		}
	}
	// The last step is atomic with respect to Send (which lifts a hold under
	// opMu): if a person's new turn lifted the hold while we waited above,
	// nothing is sent.
	e.touch()
	e.opMu.Lock()
	defer e.opMu.Unlock()
	e.mu.Lock()
	r := &e.rec
	if r.Intervention+"\x00"+r.Failed != hold0 || r.Turn != turn0 || hold0 == "\x00" {
		e.mu.Unlock()
		return fmt.Errorf("host: %s: nothing to retry", id)
	}
	prev := *r
	r.Intervention, r.Failed = "", ""
	r.Attempts = 1
	msg := h.recoveryMessage(r.Clone())
	r.SelfCheck = msg
	staged := *r
	e.mu.Unlock()
	if testAfterLift != nil {
		testAfterLift()
	}
	if err := h.save(e); err != nil {
		e.restoreIfUntouched(prev, staged)
		return err
	}
	e.s.Log().Append(Event{Kind: agent.EventRecovered, Text: msg})
	wasLive, err := h.startHeld(ctx, e, func(s Session) error { return s.Send(ctx, msg) }, true)
	if err != nil {
		e.restoreIfUntouched(prev, staged)
		h.saved(e)
	} else if wasLive {
		h.wantTrim()
	}
	return err
}

// liftIfSame ends a hold-only Retry. Under opMu (Send, Shutdown and the
// self-check branch of Retry take it too) it looks again: if the host is
// down, a keeper TakeOver attached is let go (k may be nil); if the hold or
// the turn is not the one Retry started from, a person's Send got there
// first and the newer hold is left alone ("nothing to retry"; an attached
// keeper stays, it is the live agent of the newer turn too). A hold that is
// gone already (a replayed journal began a turn) is not an error. Else the
// hold is lifted.
func (h *Host) liftIfSame(ctx context.Context, e *entry, k agent.Keeper, startHold string, startTurn int64, note string) error {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if h.isDown() {
		if k == nil {
			return ErrShutdown
		}
		return errors.Join(ErrShutdown, k.Detach(ctx))
	}
	e.mu.Lock()
	now := e.rec.Intervention + "\x00" + e.rec.Failed
	if now == "\x00" {
		e.mu.Unlock()
		return nil // already lifted (the replayed journal began a turn): nothing to lift
	}
	if now != startHold || e.rec.Turn != startTurn {
		e.mu.Unlock()
		return fmt.Errorf("host: %s: nothing to retry", e.spec.ID)
	}
	// Compare and clear in one critical section: the watcher (no opMu) must
	// not slip a newer turn's hold in between.
	prev := e.rec
	e.rec.Intervention, e.rec.Failed = "", ""
	staged := e.rec
	e.mu.Unlock()
	if testAfterLift != nil {
		testAfterLift()
	}
	h.wantTrim() // the agent may run past MaxLive now, as after a start
	if err := h.save(e); err != nil {
		e.restoreIfUntouched(prev, staged)
		return err
	}
	e.s.Log().Append(Event{Kind: EventOther, Text: note})
	return nil
}

// restoreIfUntouched puts back the hold, attempts and self-check of prev
// after a failed save or start, but only if the record is still exactly as
// we left it. Accepting a self-check clears its text without changing Turn.
func (e *entry) restoreIfUntouched(prev, staged agent.Recovery) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.rec; r.Turn != staged.Turn || r.Intervention != staged.Intervention || r.Failed != staged.Failed ||
		r.Attempts != staged.Attempts || r.SelfCheck != staged.SelfCheck {
		return
	}
	e.rec.Intervention, e.rec.Failed, e.rec.Attempts, e.rec.SelfCheck = prev.Intervention, prev.Failed, prev.Attempts, prev.SelfCheck
}

// testAfterLift runs after a hold is cleared, before it is saved.
var testAfterLift func()

// Interrupt stops the session's running turn on a person's behalf: if its
// process is lost before the turn ends, the turn is not resumed.
func (h *Host) Interrupt(ctx context.Context, id string) error {
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.rec.UserStop = e.rec.Active
	e.mu.Unlock()
	h.saved(e)
	return e.s.Interrupt(ctx)
}

// heldState is the state recovery holds a session in, if any.
func (e *entry) heldState() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.rec.Failed != "":
		return StateFailed
	case e.rec.Intervention != "":
		return agent.StateIntervention
	}
	return ""
}

// stallLoop emits EventStalled for a turn with a live process that made no
// meaningful progress for StallAfter, once per episode.
func (h *Host) stallLoop() {
	defer h.loop.Done()
	tick := time.NewTicker(max(h.cfg.StallAfter/4, 10*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-h.quit:
			return
		case now := <-tick.C:
			for _, e := range h.entries() {
				h.checkStall(e, now)
			}
		}
	}
}

func (h *Host) checkStall(e *entry, now time.Time) {
	st := e.s.State() // before e.mu: the session may append (and so call back) under its own locks
	e.mu.Lock()
	r := e.rec
	due := r.Active && len(r.Blockers) == 0 && !e.stalled && live(st) &&
		!e.lastProgress.IsZero() && now.Sub(e.lastProgress) >= h.cfg.StallAfter
	if due {
		e.stalled = true
	}
	since := now.Sub(e.lastProgress).Round(time.Second)
	e.mu.Unlock()
	if due {
		e.s.Log().Append(Event{Kind: agent.EventStalled, Text: fmt.Sprintf("no progress for %s", since)})
	}
}

// reattach takes a kept agent over again after only the host's connection
// to it ended (EventExited.Detached) during a turn, unless the host is
// stopping it: the turn goes on, nothing is retried. If the take-over finds
// no agent or fails (not because another host holds the session) the turn
// goes to intervention, a person decides (Retry).
func (h *Host) reattach(e *entry) {
	e.mu.Lock()
	want := e.rec.Active && !e.stopping
	e.stopping = false
	if want {
		e.progress() // stall detection counts from the take-over
	}
	e.mu.Unlock()
	k, ok := e.s.(agent.Keeper)
	if !want || !ok {
		return
	}
	go func() {
		ctx, cancel := h.quitCtx()
		defer cancel()
		took, err := k.TakeOver(ctx)
		if took && err == nil {
			return
		}
		if err != nil {
			e.s.Log().Append(Event{Kind: EventOther, Text: "re-attach failed", Err: err.Error()})
		}
		if !errors.Is(err, agent.ErrHeld) && ctx.Err() == nil {
			h.recover(e, "the kept agent could not be taken over again")
		}
	}()
}
