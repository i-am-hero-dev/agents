package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/sessions"
)

// fakeSession is a claude that logs its argv (one line per start) to
// $ARGLOG and its pid to $PIDFILE, answers each user line with a result that
// carries the id it was given, and ends a SLOW turn only on interrupt.
func fakeSession(t *testing.T) (bin, argLog, pidFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake binary uses /bin/sh")
	}
	dir := t.TempDir()
	bin = filepath.Join(dir, "claude")
	argLog = filepath.Join(dir, "args.log")
	pidFile = filepath.Join(dir, "pid")
	script := `#!/bin/sh
echo "$*" >> "$ARGLOG"
echo $$ > "$PIDFILE"
id=""
prev=""
for a in "$@"; do
  case "$prev" in --session-id|--resume) id="$a" ;; esac
  prev="$a"
done
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"interrupt"'*)
      rid=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '%s\n' "{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"$rid\"}}"
      printf '%s\n' "{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"session_id\":\"$id\",\"result\":\"\"}"
      continue ;;
    *control_request*) continue ;;
    *SLOW*)
      printf '%s\n' "{\"type\":\"assistant\",\"session_id\":\"$id\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"working\"}]}}"
      continue ;;
  esac
  printf '%s\n' "{\"type\":\"assistant\",\"session_id\":\"$id\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}"
  printf '%s\n' "{\"type\":\"result\",\"subtype\":\"success\",\"session_id\":\"$id\",\"result\":\"id=$id\"}"
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argLog, pidFile
}

func starts(t *testing.T, argLog string) []string {
	t.Helper()
	b, err := os.ReadFile(argLog)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func killFake(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newFakeSession(t *testing.T, sc SessionConfig) (*Session, *eventLog, string, string) {
	t.Helper()
	bin, argLog, pidFile := fakeSession(t)
	var log eventLog
	sc.Binary = bin
	sc.Env = []string{"ARGLOG=" + argLog, "PIDFILE=" + pidFile}
	sc.StderrFunc = func(string) {}
	sc.OnEvent = log.add
	s, err := OpenSession(sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, &log, argLog, pidFile
}

func TestSessionRestartsWithResumeAfterKill(t *testing.T) {
	s, log, argLog, pidFile := newFakeSession(t, SessionConfig{})
	ctx := context.Background()
	if s.Running() {
		t.Fatal("running before first Send")
	}
	turn, err := s.Query(ctx, "one", nil)
	if err != nil || turn.Text != "id="+s.ID() {
		t.Fatalf("turn = %+v, %v", turn, err)
	}
	killFake(t, pidFile)
	waitFor(t, "process gone", func() bool { return !s.Running() })
	turn, err = s.Query(ctx, "two", nil)
	if err != nil || turn.Text != "id="+s.ID() {
		t.Fatalf("turn after kill = %+v, %v", turn, err)
	}
	st := starts(t, argLog)
	if len(st) != 2 || !strings.Contains(st[0], "--session-id "+s.ID()) || !strings.Contains(st[1], "--resume "+s.ID()) {
		t.Fatalf("starts = %q", st)
	}
	log.wait(t, "started")
	k := log.kinds()
	if !strings.Contains(k, "exited") || strings.Count(k, "started") != 2 {
		t.Errorf("events = %s", k)
	}
	log.mu.Lock()
	var resumed []bool
	for _, e := range log.evs {
		if e.Kind == EventStarted {
			resumed = append(resumed, e.Resumed)
		}
		if e.Kind == EventExited && e.Err == nil {
			t.Error("killed process exited without error")
		}
	}
	log.mu.Unlock()
	if len(resumed) != 2 || resumed[0] || !resumed[1] {
		t.Errorf("resumed = %v", resumed)
	}
}

func TestSessionNoResumeBeforeTranscript(t *testing.T) {
	// A process that dies before the CLI took any message has no transcript:
	// the restart must use --session-id again, not --resume.
	s, _, argLog, pidFile := newFakeSession(t, SessionConfig{})
	if err := s.Reacquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "pid", func() bool { _, err := os.Stat(pidFile); return err == nil })
	killFake(t, pidFile)
	waitFor(t, "process gone", func() bool { return !s.Running() })
	if _, err := s.Query(context.Background(), "x", nil); err != nil {
		t.Fatal(err)
	}
	st := starts(t, argLog)
	if len(st) != 2 || strings.Contains(st[1], "--resume") {
		t.Fatalf("starts = %q", st)
	}
}

func TestSessionExistingStartsWithResume(t *testing.T) {
	id := NewSessionID()
	s, _, argLog, _ := newFakeSession(t, SessionConfig{ID: id, Existing: true})
	if s.ID() != id {
		t.Fatal(s.ID())
	}
	if err := s.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "start", func() bool { return len(starts(t, argLog)) == 1 })
	if st := starts(t, argLog); !strings.Contains(st[0], "--resume "+id) {
		t.Fatalf("starts = %q", st)
	}
}

func TestSessionIdleStopAndReopen(t *testing.T) {
	s, log, argLog, _ := newFakeSession(t, SessionConfig{IdleTimeout: 150 * time.Millisecond})
	ctx := context.Background()
	if _, err := s.Query(ctx, "one", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "idle stop", func() bool { return !s.Running() })
	log.wait(t, "stopped exited")
	if _, err := s.Query(ctx, "two", nil); err != nil {
		t.Fatal(err)
	}
	if st := starts(t, argLog); len(st) != 2 || !strings.Contains(st[1], "--resume "+s.ID()) {
		t.Fatalf("starts = %q", st)
	}
}

func TestSessionIdleWaitsForRunningTurn(t *testing.T) {
	s, _, _, _ := newFakeSession(t, SessionConfig{IdleTimeout: 100 * time.Millisecond})
	if err := s.Send(context.Background(), "SLOW"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if !s.Running() || !s.Busy() {
		t.Fatal("idle stop killed a running turn")
	}
	// Ending the turn lets the idle stop happen.
	if err := s.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "idle stop after the turn", func() bool { return !s.Running() })
}

func TestSessionHandOverLockFake(t *testing.T) {
	dir := t.TempDir()
	s, log, argLog, _ := newFakeSession(t, SessionConfig{LockDir: dir, Holder: "chat host"})
	ctx := context.Background()
	if err := s.Send(ctx, "SLOW"); err != nil {
		t.Fatal(err)
	}
	// While the host holds it, a terminal cannot.
	if _, err := LockSession(dir, s.ID(), "terminal"); !errors.Is(err, ErrHeldElsewhere) || !strings.Contains(err.Error(), "chat host") {
		t.Fatalf("terminal lock while host holds it: %v", err)
	}
	// Release interrupts the running turn and frees the lock.
	if err := s.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if s.Running() {
		t.Fatal("running after Release")
	}
	log.wait(t, "stopped")
	term, err := LockSession(dir, s.ID(), "terminal pid 1")
	if err != nil {
		t.Fatal(err)
	}
	n := len(starts(t, argLog))
	err = s.Send(ctx, "hi")
	var held *HeldError
	if !errors.As(err, &held) || held.Holder != "terminal pid 1" || held.ID != s.ID() {
		t.Fatalf("Send while held = %v", err)
	}
	if err := s.Reacquire(ctx); !errors.Is(err, ErrHeldElsewhere) {
		t.Fatalf("Reacquire while held = %v", err)
	}
	if len(starts(t, argLog)) != n {
		t.Fatal("a process was started while the session was held elsewhere")
	}
	if err := term.Unlock(); err != nil {
		t.Fatal(err)
	}
	_ = term.Unlock() // twice is fine
	if err := s.Reacquire(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second start", func() bool { return len(starts(t, argLog)) == n+1 })
	if st := starts(t, argLog); !strings.Contains(st[len(st)-1], "--resume "+s.ID()) {
		t.Fatalf("starts = %q", st)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "late"); err == nil {
		t.Fatal("Send after Close")
	}
	// Close dropped the lock.
	l, err := LockSession(dir, s.ID(), "x")
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Unlock()
}

func TestOpenSessionRejects(t *testing.T) {
	for _, sc := range []SessionConfig{
		{ID: "nope"},
		{Config: Config{SessionID: NewSessionID()}},
		{Config: Config{Resume: NewSessionID()}},
		{Config: Config{ForkSession: true}},
	} {
		if _, err := OpenSession(sc); err == nil {
			t.Errorf("OpenSession(%+v) = nil error", sc)
		}
	}
}

func TestLockSessionErrors(t *testing.T) {
	if _, err := LockSession(t.TempDir(), "../x", "h"); err == nil {
		t.Error("path in id accepted")
	}
	f := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(f, nil, 0o600)
	if _, err := LockSession(filepath.Join(f, "sub"), NewSessionID(), "h"); err == nil {
		t.Error("lock under a file accepted")
	}
	var nilLock *SessionLock
	if err := nilLock.Unlock(); err != nil {
		t.Error(err)
	}
	if (&HeldError{ID: "a"}).Error() != "session a is held elsewhere" {
		t.Error("HeldError text")
	}
	d, err := ProjectDir(".")
	if err != nil || !strings.Contains(d, filepath.Join(".claude", "projects")) {
		t.Errorf("ProjectDir = %q, %v", d, err)
	}
}

func TestSessionInterruptWithoutProcess(t *testing.T) {
	s, _, _, _ := newFakeSession(t, SessionConfig{})
	if err := s.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Busy() {
		t.Fatal("busy without a process")
	}
	if err := s.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSessionHistory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	work := t.TempDir()
	s, err := OpenSession(SessionConfig{Config: Config{WorkDir: work}})
	if err != nil {
		t.Fatal(err)
	}
	if h, err := s.History(sessions.HistoryOptions{}); err != nil || h != nil {
		t.Fatalf("no transcript yet: %v %v", h, err)
	}
	p, _ := sessions.TranscriptPath("", work, s.ID())
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	line := `{"type":"user","uuid":"u","message":{"role":"user","content":"hi"}}` + "\n"
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := s.History(sessions.HistoryOptions{})
	if err != nil || len(h) != 1 || h[0].Text != "hi" {
		t.Fatalf("history = %+v, %v", h, err)
	}
	// The lock dir for this work dir is the transcript's folder.
	if d, _ := ProjectDir(work); d != filepath.Dir(p) {
		t.Errorf("ProjectDir %s, transcript dir %s", d, filepath.Dir(p))
	}
}

// With no process, SetModel and SetPermissionMode only change what the next
// start uses.
func TestSessionSetModelWhileStopped(t *testing.T) {
	s, _, argLog, _ := newFakeSession(t, SessionConfig{})
	ctx := context.Background()
	if err := s.SetModel(ctx, "opus"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPermissionMode(ctx, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "start", func() bool { return len(starts(t, argLog)) == 1 })
	st := starts(t, argLog)[0]
	if !strings.Contains(st, "--model opus") || !strings.Contains(st, "--permission-mode plan") {
		t.Fatalf("argv = %s", st)
	}
	// A live fake that does not answer control requests: the error comes back.
	ctx2, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	s.cur.Load().cfg.ControlTimeout = 100 * time.Millisecond
	if err := s.SetModel(ctx2, "x"); err == nil {
		t.Fatal("SetModel on a fake that never answers")
	}
	if err := s.SetPermissionMode(ctx2, "x"); err == nil {
		t.Fatal("SetPermissionMode on a fake that never answers")
	}
}
