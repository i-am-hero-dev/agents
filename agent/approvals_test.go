package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestApprovals(t *testing.T) {
	var p Approvals
	if err := p.Answer("x", Decision{}); !errors.Is(err, ErrUnknownApproval) {
		t.Fatal(err)
	}
	got := make(chan Decision, 2)
	for _, id := range []string{"a", "b"} {
		opened := make(chan struct{})
		go func() {
			d, err := p.Wait(context.Background(), Approval{ID: id}, func() { close(opened) })
			if err != nil {
				t.Error(err)
			}
			got <- d
		}()
		<-opened
	}
	if l := p.List(); len(l) != 2 || l[0].ID != "a" || l[1].ID != "b" {
		t.Fatalf("list = %+v", l)
	}
	if err := p.Answer("b", Decision{Allow: true, Message: "b"}); err != nil {
		t.Fatal(err)
	}
	if d := <-got; d.Message != "b" || !d.Allow {
		t.Fatal(d)
	}
	if l := p.List(); len(l) != 1 || l[0].ID != "a" {
		t.Fatalf("list = %+v", l)
	}

	// ctx end: an error (to be treated as a deny), and the entry is gone.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.Wait(ctx, Approval{ID: "c"}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := p.Answer("c", Decision{}); !errors.Is(err, ErrUnknownApproval) {
		t.Fatal("timed-out approval still pending")
	}
	_ = p.Answer("a", Decision{})
	<-got
}

// An answer that comes after the wait ended (withdrawn, timed out) is
// refused, even before Wait has cleaned up; one that came first wins.
func TestApprovalsAnswerAfterCancel(t *testing.T) {
	var p Approvals
	ctx, cancel := context.WithCancel(context.Background())
	var answerErr error
	_, err := p.Wait(ctx, Approval{ID: "a"}, func() {
		cancel()
		answerErr = p.Answer("a", Decision{Allow: true})
	})
	if !errors.Is(answerErr, ErrUnknownApproval) || !errors.Is(err, context.Canceled) {
		t.Fatalf("answer after cancel: Answer %v, Wait %v", answerErr, err)
	}
	if len(p.List()) != 0 {
		t.Fatal("still pending")
	}

	// Answered, then cancelled before Wait looked: the answer stands.
	ctx, cancel = context.WithCancel(context.Background())
	d, err := p.Wait(ctx, Approval{ID: "b"}, func() {
		if err := p.Answer("b", Decision{Allow: true}); err != nil {
			t.Error(err)
		}
		cancel()
	})
	if err != nil || !d.Allow {
		t.Fatalf("answered first: %+v %v", d, err)
	}
}

// A wait replaced under the same id, then cancelled, ends; the replacement
// stays pending and can still be answered.
func TestApprovalsReplacedThenCancelled(t *testing.T) {
	var p Approvals
	ctx1, cancel1 := context.WithCancel(context.Background())
	first := make(chan error, 1)
	opened := make(chan struct{})
	go func() {
		_, err := p.Wait(ctx1, Approval{ID: "a"}, func() { close(opened) })
		first <- err
	}()
	<-opened
	second := make(chan Decision, 1)
	opened2 := make(chan struct{})
	go func() {
		d, _ := p.Wait(context.Background(), Approval{ID: "a"}, func() { close(opened2) })
		second <- d
	}()
	<-opened2
	cancel1()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("first wait: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the replaced wait hangs after its cancel")
	}
	if err := p.Answer("a", Decision{Allow: true}); err != nil {
		t.Fatal(err)
	}
	if d := <-second; !d.Allow {
		t.Fatal("the replacement did not get the answer")
	}
}

// An Open'ed approval is pending before anyone waits; an answer given then
// reaches the Wait that comes later; Drop and DropOpened forget what nobody
// waits on, never a Wait's.
func TestApprovalsOpen(t *testing.T) {
	var p Approvals
	p.Open(Approval{ID: "a", Tool: "Bash"})
	p.Open(Approval{ID: "a", Tool: "other"}) // already there: kept
	if l := p.List(); len(l) != 1 || l[0].Tool != "Bash" {
		t.Fatalf("list %+v", l)
	}
	// Answered before the callback waits: the Wait gets it.
	if err := p.Answer("a", Decision{Allow: true}); err != nil {
		t.Fatal(err)
	}
	p.Open(Approval{ID: "a"}) // answered and not yet taken: not opened again
	if len(p.List()) != 0 {
		t.Fatalf("an answered approval is still listed: %+v", p.List())
	}
	d, err := p.Wait(context.Background(), Approval{ID: "a"}, nil)
	if err != nil || !d.Allow {
		t.Fatalf("wait after an early answer: %+v %v", d, err)
	}

	// Open'ed, then the callback waits and takes it over; the answer comes
	// after.
	p.Open(Approval{ID: "b"})
	got := make(chan Decision, 1)
	go func() {
		d, _ := p.Wait(context.Background(), Approval{ID: "b"}, nil)
		got <- d
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		w := p.pending["b"]
		waited := w != nil && w.waited
		p.mu.Unlock()
		if waited {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	p.Drop("b") // a Wait holds it: kept
	p.DropOpened()
	if err := p.Answer("b", Decision{Message: "no"}); err != nil {
		t.Fatal(err)
	}
	if d := <-got; d.Message != "no" {
		t.Fatalf("decision %+v", d)
	}

	// Open'ed and never waited on: Drop and DropOpened forget it.
	p.Open(Approval{ID: "c"})
	p.Open(Approval{ID: "d"})
	p.Drop("c")
	if l := p.List(); len(l) != 1 || l[0].ID != "d" {
		t.Fatalf("after drop: %+v", l)
	}
	p.Open(Approval{ID: "e"})
	_ = p.Answer("e", Decision{}) // answered early, never waited on
	p.DropOpened()
	if len(p.List()) != 0 || len(p.early) != 0 {
		t.Fatalf("after drop opened: %+v %v", p.List(), p.early)
	}
}
