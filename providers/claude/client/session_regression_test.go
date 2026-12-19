package client

import (
	"context"
	"sync"
	"testing"
	"time"
)

func fakeConfig(t *testing.T) (Config, string) {
	bin, argLog, pidFile := fakeSession(t)
	return Config{Binary: bin, Env: []string{"ARGLOG=" + argLog, "PIDFILE=" + pidFile}, StderrFunc: func(string) {}}, pidFile
}

// A host that restarts the session from OnEvent when the process exits used
// to deadlock: the restart's EventStarted waited for the callback it ran in.
func TestSessionReacquireFromOnEvent(t *testing.T) {
	cfg, pidFile := fakeConfig(t)
	var s *Session
	var once sync.Once
	done := make(chan struct{})
	cfg.OnEvent = func(e Event) {
		if e.Kind == EventExited {
			once.Do(func() { _ = s.Reacquire(context.Background()); close(done) })
		}
	}
	s, err := OpenSession(SessionConfig{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { go s.Close() }()
	if _, err := s.Query(context.Background(), "one", nil); err != nil {
		t.Fatal(err)
	}
	killFake(t, pidFile)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: Reacquire from OnEvent(EventExited)")
	}
}

// EventStarted is always the first event of a process, before EventSent.
func TestSessionStartedComesFirst(t *testing.T) {
	for i := 0; i < 20; i++ {
		cfg, _ := fakeConfig(t)
		var mu sync.Mutex
		var kinds []EventKind
		cfg.OnEvent = func(e Event) { mu.Lock(); kinds = append(kinds, e.Kind); mu.Unlock() }
		s, err := OpenSession(SessionConfig{Config: cfg})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(context.Background(), "one"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "events", func() bool { mu.Lock(); defer mu.Unlock(); return len(kinds) >= 2 })
		mu.Lock()
		first := kinds[0]
		mu.Unlock()
		_ = s.Close()
		if first != EventStarted {
			t.Fatalf("run %d: first event %q", i, first)
		}
	}
}

// A result still waiting in the queue (slow OnEvent) belongs to the turn that
// ended before the Query began; the Query must not take it as its own.
func TestQuerySkipsEarlierTurnsResult(t *testing.T) {
	cfg, _ := fakeConfig(t)
	gate := make(chan struct{})
	var mu sync.Mutex
	results, first := 0, true
	cfg.OnEvent = func(e Event) {
		if e.Kind == EventSent && first {
			first = false
			<-gate // a slow consumer holds the queue
		}
		if e.Kind == EventStream && e.Stream.IsResult() {
			mu.Lock()
			results++
			mu.Unlock()
		}
	}
	c, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Send(context.Background(), "A"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "A's result read", func() bool { return !c.Busy() })
	go func() { time.Sleep(200 * time.Millisecond); close(gate) }()
	if _, err := c.Query(context.Background(), "B", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if results < 2 {
		t.Fatalf("Query(B) returned after %d results: it took A's", results)
	}
}
