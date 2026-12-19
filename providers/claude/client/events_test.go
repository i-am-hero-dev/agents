package client

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSlow answers each user line after a pause, so a second Send can land
// while the first turn is still running. It exits on a line containing EXIT3.
func fakeSlow(t *testing.T, pause string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake binary uses /bin/sh")
	}
	path := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *control_request*) continue ;;
    *EXIT3*) echo "boom" >&2; exit 3 ;;
  esac
  sleep ` + pause + `
  printf '%s\n' '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"ack"}]}}'
  printf '%s\n' '{"type":"result","subtype":"success","session_id":"s","result":"R"}'
done
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

type eventLog struct {
	mu  sync.Mutex
	evs []Event
}

func (l *eventLog) add(e Event) { l.mu.Lock(); l.evs = append(l.evs, e); l.mu.Unlock() }
func (l *eventLog) kinds() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var b []string
	for _, e := range l.evs {
		k := string(e.Kind)
		if e.Kind == EventStream {
			k = e.Stream.Type
		}
		if e.Steer {
			k += "!"
		}
		b = append(b, k)
	}
	return strings.Join(b, " ")
}
func (l *eventLog) wait(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(l.kinds(), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("events %q never contained %q", l.kinds(), want)
}

func TestSendStreamsToOnEvent(t *testing.T) {
	var log eventLog
	c, err := New(context.Background(), Config{Binary: fakeSlow(t, "0"), OnEvent: log.add})
	if err != nil {
		t.Fatal(err)
	}
	// Many turns with nobody calling Query must not stall the stream.
	for i := 0; i < 100; i++ {
		if err := c.Send(context.Background(), "hi"); err != nil {
			t.Fatal(err)
		}
	}
	log.wait(t, strings.TrimSpace(strings.Repeat("assistant result ", 1)))
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(log.kinds(), "result") < 100 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := strings.Count(log.kinds(), "result"); n != 100 {
		t.Fatalf("results = %d, want 100", n)
	}
	if c.Busy() {
		t.Error("Busy after the last result")
	}
	// A Query still gets only its own turn.
	turn, err := c.Query(context.Background(), "q", nil)
	if err != nil || turn.Text != "R" || len(turn.Events) != 2 {
		t.Fatalf("Query = %+v, %v", turn, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	log.wait(t, "exited")
	if err := c.Send(context.Background(), "late"); err == nil {
		t.Error("Send after Close: want error")
	}
}

func TestSendWhileTurnRunsIsSteer(t *testing.T) {
	var log eventLog
	c, err := New(context.Background(), Config{Binary: fakeSlow(t, "0.5"), OnEvent: log.add})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Send(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if !c.Busy() {
		t.Error("not Busy after Send")
	}
	if err := c.Send(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	log.wait(t, "sent sent!")
	// Query while a Send turn runs returns at the next result.
	if _, err := c.Query(context.Background(), "c", nil); err != nil {
		t.Fatal(err)
	}
	log.mu.Lock()
	var texts []string
	for _, e := range log.evs {
		if e.Kind == EventSent {
			texts = append(texts, e.Text)
			if e.Time.IsZero() {
				t.Error("event without time")
			}
		}
	}
	log.mu.Unlock()
	if strings.Join(texts, ",") != "a,b,c" {
		t.Errorf("sent = %v", texts)
	}
}

func TestExitedEventCarriesError(t *testing.T) {
	var log eventLog
	c, err := New(context.Background(), Config{Binary: fakeSlow(t, "0"), OnEvent: log.add, StderrFunc: func(string) {}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Query(context.Background(), "EXIT3", nil)
	if err == nil || !strings.Contains(err.Error(), "ended before result") {
		t.Fatalf("Query err = %v", err)
	}
	log.wait(t, "exited")
	log.mu.Lock()
	last := log.evs[len(log.evs)-1]
	log.mu.Unlock()
	if last.Kind != EventExited || last.Err == nil || !strings.Contains(last.Err.Error(), "boom") {
		t.Errorf("last = %+v", last)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Send(ctx, "x"); err == nil {
		t.Error("Send with cancelled ctx: want error")
	}
	_ = c.Close()
}
