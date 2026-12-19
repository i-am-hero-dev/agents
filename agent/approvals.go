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
}

type waiting struct {
	a        Approval
	ctx      context.Context // Answer refuses once it is done
	ch       chan Decision   // buffered 1: Answer never blocks
	answered bool            // under Approvals.mu: Answer sent on ch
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
	w := &waiting{a: a, ctx: ctx, ch: make(chan Decision, 1)}
	p.mu.Lock()
	if p.pending == nil {
		p.pending = map[string]*waiting{}
	}
	if _, dup := p.pending[a.ID]; !dup {
		p.order = append(p.order, a.ID)
	}
	p.pending[a.ID] = w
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
