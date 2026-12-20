package agent

import (
	"context"
	"sync"
)

// Approvals holds the approvals a session waits on, by id. An agent's
// permission callback calls Wait; the host's Approve calls Answer. Safe for
// concurrent use; the zero value is ready.
type Approvals struct {
	mu      sync.Mutex
	pending map[string]*waiting
	order   []string
	early   map[string]*waiting // Open'ed, answered before anyone waited
}

type waiting struct {
	a        Approval
	ctx      context.Context // Answer refuses once it is done
	ch       chan Decision   // buffered 1: Answer never blocks
	answered bool            // under Approvals.mu: Answer sent on ch
	waited   bool            // under Approvals.mu: a Wait holds it (false: only Open'ed)
}

// Open registers a before anyone waits on it, for a provider whose
// approval event comes from a durable record (a keeper's journal) ahead of
// its permission callback: Answer finds it at once, and the callback's
// Wait (with a nil opened) takes it over, an earlier answer included. An
// id that is already registered is left alone.
func (p *Approvals) Open(a Approval) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending == nil {
		p.pending = map[string]*waiting{}
	}
	if _, ok := p.pending[a.ID]; ok {
		return
	}
	if _, ok := p.early[a.ID]; ok {
		return
	}
	p.pending[a.ID] = &waiting{a: a, ctx: context.Background(), ch: make(chan Decision, 1)}
	p.order = append(p.order, a.ID)
}

// Drop forgets an Open'ed approval nobody waits on (the request was settled
// elsewhere, or the agent is gone).
func (p *Approvals) Drop(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w := p.pending[id]; w != nil && !w.waited {
		p.removeLocked(id)
	}
	delete(p.early, id)
}

// DropOpened forgets every Open'ed approval nobody waits on.
func (p *Approvals) DropOpened() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range append([]string(nil), p.order...) {
		if !p.pending[id].waited {
			p.removeLocked(id)
		}
	}
	p.early = nil
}

// Wait registers a, calls opened (if set) once Answer can find it, and
// blocks until it is answered or ctx ends (the agent withdrew the request,
// the session closed, the approval timed out). Publish the approval to the
// UI from opened, so an answer can never arrive before the wait. On ctx end
// Wait returns ctx's cause; the caller must treat that as a deny, never as
// an allow. Answer and the end of ctx settle it once: whichever comes
// first wins, and Answer reports which (ErrUnknownApproval after ctx
// ended). An id that is already pending is replaced.
func (p *Approvals) Wait(ctx context.Context, a Approval, opened func()) (Decision, error) {
	w := &waiting{a: a, ctx: ctx, ch: make(chan Decision, 1), waited: true}
	p.mu.Lock()
	if e := p.early[a.ID]; e != nil { // Open'ed and answered already
		delete(p.early, a.ID)
		p.mu.Unlock()
		return <-e.ch, nil
	}
	if p.pending == nil {
		p.pending = map[string]*waiting{}
	}
	if o := p.pending[a.ID]; o != nil && !o.waited {
		o.ctx, o.waited = ctx, true // take over the Open'ed one
		w = o
	} else {
		if o == nil {
			p.order = append(p.order, a.ID)
		}
		p.pending[a.ID] = w
	}
	p.mu.Unlock()
	defer p.remove(a.ID, w)
	if opened != nil {
		opened()
	}
	select {
	case d := <-w.ch:
		return d, nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	answered := w.answered // Answer took it before ctx ended
	if !answered && p.pending[a.ID] == w {
		p.removeLocked(a.ID) // (a replacement under the same id stays)
	}
	p.mu.Unlock()
	if answered {
		return <-w.ch, nil
	}
	return Decision{}, context.Cause(ctx)
}

// Answer settles a pending approval. ErrUnknownApproval if id is not
// pending.
func (p *Approvals) Answer(id string, d Decision) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.pending[id]
	if w == nil {
		return ErrUnknownApproval
	}
	if w.ctx.Err() != nil { // withdrawn or timed out: Wait removes it
		return ErrUnknownApproval
	}
	p.removeLocked(id)
	w.answered = true
	w.ch <- d
	if !w.waited { // Open'ed: its Wait comes later and takes the answer
		if p.early == nil {
			p.early = map[string]*waiting{}
		}
		p.early[id] = w
	}
	return nil
}

// List returns the pending approvals, oldest first.
func (p *Approvals) List() []Approval {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Approval, 0, len(p.order))
	for _, id := range p.order {
		out = append(out, p.pending[id].a)
	}
	return out
}

func (p *Approvals) remove(id string, w *waiting) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending[id] == w {
		p.removeLocked(id)
	}
}

func (p *Approvals) removeLocked(id string) {
	delete(p.pending, id)
	for i, o := range p.order {
		if o == id {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
}
