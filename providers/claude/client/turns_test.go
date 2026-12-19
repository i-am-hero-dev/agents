package client

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
)

// fakeEcho is a claude that echoes every user message the way
// --replay-user-messages does (isReplay, when it takes the message) and logs
// each message's text to $MSGLOG.
//   - "LATE x": a turn whose result ("x") comes 300 ms after its echo; a
//     message written meanwhile is taken only after that result (a new turn).
//   - "TOOL x": a turn that calls a tool and, at its next step, takes the
//     next message into the same turn (steer); one result "both" for both.
//   - anything else: echo and result at once, result = the text.
func fakeEcho(t *testing.T) (bin, msgLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake binary uses /bin/sh")
	}
	dir := t.TempDir()
	bin = filepath.Join(dir, "claude")
	msgLog = filepath.Join(dir, "msgs.log")
	script := `#!/bin/sh
text() { printf '%s' "$1" | sed -n 's/.*"content":"\([^"]*\)".*/\1/p'; }
echo_msg() { printf '%s\n' "{\"type\":\"user\",\"isReplay\":true,\"message\":{\"role\":\"user\",\"content\":\"$1\"}}"; printf '%s\n' "$1" >> "$MSGLOG"; }
result() { printf '%s\n' "{\"type\":\"result\",\"subtype\":\"success\",\"session_id\":\"s\",\"result\":\"$1\"}"; }
while IFS= read -r line; do
  case "$line" in *control_request*) continue ;; esac
  m=$(text "$line")
  echo_msg "$m"
  case "$m" in
    LATE*) sleep 0.3; result "${m#LATE }" ;;
    TOOL*)
      printf '%s\n' '{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}]}}'
      IFS= read -r next
      echo_msg "$(text "$next")"
      result "both" ;;
    *) result "$m" ;;
  esac
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, msgLog
}

func newEchoClient(t *testing.T) (*Client, *eventLog, string) {
	t.Helper()
	bin, msgLog := fakeEcho(t)
	var log eventLog
	c, err := New(context.Background(), Config{
		Binary: bin, Env: []string{"MSGLOG=" + msgLog},
		StderrFunc: func(string) {}, OnEvent: log.add,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, &log, msgLog
}

func (l *eventLog) accepted() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Event
	for _, e := range l.evs {
		if e.Kind == EventAccepted {
			out = append(out, e)
		}
	}
	return out
}

func TestReplayUserMessagesFlag(t *testing.T) {
	if !strings.Contains(strings.Join(buildClientArgs(Config{}), " "), "--replay-user-messages") {
		t.Fatal("client does not ask the CLI to echo user messages")
	}
}

// A message written while the CLI has already printed the previous turn's
// result (or is about to) starts a turn of its own; the Query for it must not
// take the earlier result as its answer.
func TestQueryAfterSendGetsItsOwnTurn(t *testing.T) {
	c, log, _ := newEchoClient(t)
	ctx := context.Background()
	if err := c.Send(ctx, "LATE A"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "A taken", func() bool { return len(log.accepted()) == 1 })
	turn, err := c.Query(ctx, "B", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Text != "B" {
		t.Fatalf("Query(B) answered with %q: it took the earlier turn's result", turn.Text)
	}
	acc := log.accepted()
	if len(acc) != 2 || acc[0].Text != "LATE A" || acc[1].Text != "B" || acc[0].Steer || acc[1].Steer {
		t.Fatalf("accepted = %+v", acc)
	}
	if c.Busy() {
		t.Error("busy after the last result")
	}
}

// Busy stays true across a result while a written message waits for its
// turn, and a message taken while no turn is open starts one (not a steer).
func TestAccountTurns(t *testing.T) {
	c := &Client{}
	echo := func() Event { return c.account(&claudecli.StreamEvent{Type: "user", IsReplay: true}) }
	result := func() { c.account(&claudecli.StreamEvent{Type: "result"}) }
	c.sent = 2 // A and B written
	if e := echo(); e.Kind != EventAccepted || e.Steer {
		t.Fatalf("A: %+v", e)
	}
	result() // A's result, B not taken yet
	if !c.Busy() {
		t.Fatal("not busy while B waits")
	}
	if e := echo(); e.Steer {
		t.Fatal("B taken after a result counted as a steer")
	}
	c.sent = 3 // C written during B's turn
	if e := echo(); !e.Steer {
		t.Fatal("C taken into B's open turn is not a steer")
	}
	result()
	if c.Busy() {
		t.Fatal("busy after the last result")
	}
	// Without echoes a result ends the busy state, as before.
	legacy := &Client{}
	legacy.sent = 2
	legacy.account(&claudecli.StreamEvent{Type: "result"})
	if legacy.Busy() {
		t.Fatal("legacy: busy after a result")
	}
}

func TestEventOrderWithAWaitingMessage(t *testing.T) {
	c, log, _ := newEchoClient(t)
	ctx := context.Background()
	if err := c.Send(ctx, "LATE A"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "A taken", func() bool { return len(log.accepted()) == 1 })
	if err := c.Send(ctx, "LATE B"); err != nil {
		t.Fatal(err)
	}
	want := "sent accepted sent! result accepted result"
	waitFor(t, want, func() bool { return log.kinds() == want })
	if c.Busy() {
		t.Error("busy after both results")
	}
}

func TestSteeredMessageIsAccepted(t *testing.T) {
	c, log, _ := newEchoClient(t)
	ctx := context.Background()
	if err := c.Send(ctx, "TOOL A"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "tool call", func() bool { return strings.Contains(log.kinds(), "assistant") })
	turn, err := c.Query(ctx, "B", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Text != "both" {
		t.Fatalf("turn = %q", turn.Text)
	}
	acc := log.accepted()
	if len(acc) != 2 || acc[0].Steer || !acc[1].Steer {
		t.Fatalf("accepted = %+v", acc)
	}
}

// Concurrent Sends: EventSent, the bytes on stdin and the echoes are in one
// order, and the Steer hint follows that order (only the first sees no turn).
func TestConcurrentSendsKeepOneOrder(t *testing.T) {
	c, log, msgLog := newEchoClient(t)
	ctx := context.Background()
	if err := c.Send(ctx, "LATE first"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Send(ctx, fmt.Sprintf("m%02d", i)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	waitFor(t, "all taken", func() bool { return len(log.accepted()) == 21 })
	var sent, steer []string
	log.mu.Lock()
	for _, e := range log.evs {
		switch e.Kind {
		case EventSent:
			sent = append(sent, e.Text)
			steer = append(steer, fmt.Sprint(e.Steer))
		case EventAccepted:
			if !slices.Contains(sent, e.Text) {
				t.Errorf("%q accepted before its EventSent", e.Text)
			}
		}
	}
	log.mu.Unlock()
	var acc []string
	for _, e := range log.accepted() {
		acc = append(acc, e.Text)
	}
	b, err := os.ReadFile(msgLog)
	if err != nil {
		t.Fatal(err)
	}
	stdin := strings.Fields(strings.ReplaceAll(string(b), "LATE first", "LATE_first"))
	for i := range stdin {
		stdin[i] = strings.ReplaceAll(stdin[i], "LATE_first", "LATE first")
	}
	if strings.Join(sent, ",") != strings.Join(acc, ",") || strings.Join(acc, ",") != strings.Join(stdin, ",") {
		t.Fatalf("orders differ:\nsent  %v\ntaken %v\nstdin %v", sent, acc, stdin)
	}
	if steer[0] != "false" || strings.Contains(strings.Join(steer[1:], ","), "false") {
		t.Errorf("steer hints = %v", steer)
	}
	waitFor(t, "idle", func() bool { return !c.Busy() })
}

// The transcript flag is set as the line is read, not when a slow OnEvent
// gets to it: a process that died with its events still queued is restarted
// with --resume.
func TestSessionResumesWhileOnEventLags(t *testing.T) {
	bin, argLog, pidFile := fakeSession(t)
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	s, err := OpenSession(SessionConfig{Config: Config{
		Binary: bin, Env: []string{"ARGLOG=" + argLog, "PIDFILE=" + pidFile},
		StderrFunc: func(string) {},
		OnEvent:    func(Event) { <-release },
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { once.Do(func() { close(release) }); _ = s.Close() })
	ctx := context.Background()
	if err := s.Send(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "transcript seen", s.hasTranscript.Load)
	killFake(t, pidFile)
	waitFor(t, "process gone", func() bool { return !s.Running() })
	if err := s.Send(ctx, "two"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second start", func() bool { return len(starts(t, argLog)) == 2 })
	st := starts(t, argLog)
	if len(st) != 2 || !strings.Contains(st[1], "--resume "+s.ID()) {
		t.Fatalf("starts = %q", st)
	}
}

// A start that fails must not keep the lock it took.
func TestSessionDropsLockWhenStartFails(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSession(SessionConfig{
		Config:  Config{Binary: filepath.Join(dir, "no-such-claude"), StderrFunc: func(string) {}},
		LockDir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Send(context.Background(), "hi"); err == nil {
		t.Fatal("Send started a missing binary")
	}
	l, err := LockSession(dir, s.ID(), "terminal")
	if err != nil {
		t.Fatalf("lock still held after a failed start: %v", err)
	}
	_ = l.Unlock()
}

// Reacquire with no Send after it still stops after IdleTimeout.
func TestSessionReacquireArmsIdle(t *testing.T) {
	s, _, _, _ := newFakeSession(t, SessionConfig{IdleTimeout: 150 * time.Millisecond})
	if err := s.Reacquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.Running() {
		t.Fatal("not running after Reacquire")
	}
	waitFor(t, "idle stop", func() bool { return !s.Running() })
}

func TestUserText(t *testing.T) {
	for raw, want := range map[string]string{
		`{"content":"plain"}`: "plain",
		`{"content":[{"type":"text","text":"a"},{"type":"image"},{"type":"text","text":"b"}]}`: "a\nb",
		`not json`: "",
	} {
		if got := userText(&claudecli.StreamEvent{Message: []byte(raw)}); got != want {
			t.Errorf("userText(%s) = %q, want %q", raw, got, want)
		}
	}
}

// Background tasks: a session stays active from a task's start, across its
// task_updated, through the turn the CLI takes after its notification; not
// after an Interrupt; and a nested task (a sub-agent's command) brings no
// turn of its own.
func TestAccountTasks(t *testing.T) {
	line := func(s string) *claudecli.StreamEvent { return claudecli.ParseStreamLine([]byte(s)) }
	started := line(`{"type":"system","subtype":"task_started","task_id":"a1","is_backgrounded":true}`)
	updated := line(`{"type":"system","subtype":"task_updated","task_id":"a1","patch":{"status":"completed"}}`)
	notified := line(`{"type":"system","subtype":"task_notification","task_id":"a1","status":"completed"}`)
	nested := line(`{"type":"system","subtype":"task_notification","task_id":"b1","parent_task_id":"a1","status":"completed"}`)
	initLine := line(`{"type":"system","subtype":"init"}`)
	result := &claudecli.StreamEvent{Type: "result"}

	c := &Client{}
	c.sent = 1
	c.account(&claudecli.StreamEvent{Type: "user", IsReplay: true})
	c.account(started)
	c.account(result)
	if c.Busy() || !c.Active() || len(c.Tasks()) != 1 {
		t.Fatalf("after the turn: busy %v active %v tasks %d", c.Busy(), c.Active(), len(c.Tasks()))
	}
	c.account(updated)
	if !c.Active() {
		t.Fatal("idle between task_updated and task_notification")
	}
	c.account(nested)
	if c.ownTurnDue {
		t.Fatal("a nested task's end announced a turn")
	}
	c.account(notified)
	if !c.Busy() || len(c.Tasks()) != 0 {
		t.Fatalf("after the notification: busy %v tasks %+v", c.Busy(), c.Tasks())
	}
	c.account(initLine)
	if !c.Busy() {
		t.Fatal("the CLI's own turn is not busy")
	}
	c.account(result)
	if c.Active() {
		t.Fatal("active after the CLI's own turn")
	}

	// A message written after the notification, before the CLI's own turn
	// starts, is folded into that turn: its echo is a steer.
	c.account(started)
	c.account(notified)
	c.sent++
	c.account(initLine)
	if ev := c.account(&claudecli.StreamEvent{Type: "user", IsReplay: true}); !ev.Steer {
		t.Fatal("a message folded into the CLI's own turn is not a steer")
	}
	c.account(result)
	if c.Active() {
		t.Fatal("active after the folded turn")
	}

	// Interrupted: the killed task's notification brings no turn.
	c.account(started)
	c.interrupted = true
	c.account(notified)
	if c.Active() {
		t.Fatal("active after an interrupted task ended")
	}
}

// An Interrupt that was not delivered leaves the accounting as it was.
func TestInterruptNotDelivered(t *testing.T) {
	c := &Client{}
	c.closed.Store(true) // the control request cannot be written
	c.ownTurnDue = true
	if err := c.Interrupt(context.Background()); err == nil {
		t.Fatal("Interrupt on a closed client succeeded")
	}
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	if c.interrupted || !c.ownTurnDue {
		t.Fatalf("after a failed Interrupt: interrupted %v ownTurnDue %v", c.interrupted, c.ownTurnDue)
	}
}
