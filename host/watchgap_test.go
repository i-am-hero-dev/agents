package host

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A turn end that comes while the watcher recovers from a gap is still acted
// on: the cursor is taken before the snapshot, not after.
func TestWatcherSeesEventDuringGapRecovery(t *testing.T) {
	var gapOnce atomic.Bool
	var mu sync.Mutex
	var seen []Event
	testWatchGap = func() bool { return gapOnce.CompareAndSwap(false, true) }
	testAfterGapCursor = func(s Session) { // a turn ends meanwhile
		s.Log().Append(Event{Kind: EventTurnEnd, Text: "during recovery"})
	}
	testObserved = func(ev Event) {
		mu.Lock()
		seen = append(seen, ev)
		mu.Unlock()
	}
	defer func() { testWatchGap, testAfterGapCursor, testObserved = nil, nil, nil }()

	h, err := New(Config{Open: func(s Spec) (Session, error) { return newLogOnly(s.ID), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	if _, err := h.Create(Spec{ID: "a"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		got := false
		for _, ev := range seen {
			got = got || ev.Text == "during recovery"
		}
		mu.Unlock()
		if got {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn end during gap recovery was never observed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// logOnly is a Session with an event log and nothing else.
type logOnly struct {
	id  string
	log *EventLog
}

func newLogOnly(id string) *logOnly { return &logOnly{id: id, log: NewEventLog(0, 0)} }

func (s *logOnly) ID() string                              { return s.id }
func (s *logOnly) Capabilities() Capabilities              { return Capabilities{} }
func (s *logOnly) Send(context.Context, string) error      { return nil }
func (s *logOnly) SendParts(context.Context, []Part) error { return nil }
func (s *logOnly) Log() *EventLog                          { return s.log }
func (s *logOnly) Interrupt(context.Context) error         { return nil }
func (s *logOnly) SetModel(context.Context, string) error  { return nil }
func (s *logOnly) SetPermissionMode(context.Context, string) error {
	return nil
}
func (s *logOnly) Compact(context.Context) error                   { return nil }
func (s *logOnly) SpentUSD() float64                               { return 0 }
func (s *logOnly) Tasks() []Task                                   { return nil }
func (s *logOnly) StopTask(context.Context, string) error          { return nil }
func (s *logOnly) Approve(context.Context, string, Decision) error { return nil }
func (s *logOnly) Pending() []Approval                             { return nil }
func (s *logOnly) Stop(context.Context) error                      { return nil }
func (s *logOnly) Release(context.Context) error                   { return nil }
func (s *logOnly) Reacquire(context.Context) error                 { return nil }
func (s *logOnly) State() State                                    { return StateIdle }
func (s *logOnly) Close() error                                    { s.log.Close(); return nil }
func (s *logOnly) Events(ctx context.Context, after int64) (<-chan Event, error) {
	return s.log.Follow(ctx, after)
}
