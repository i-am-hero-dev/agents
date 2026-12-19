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
