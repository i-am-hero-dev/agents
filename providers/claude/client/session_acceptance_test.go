package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/providers/claude/sessions"
)

// fakeClaude gates and sets up the acceptance tests. They drive the real
// claude binary, but against a fake Anthropic API (internal/fakeapi) whose
// script plays the model, in a fresh HOME: no request leaves the machine and
// nothing is billed. They skip only when claude is not on PATH. HOME is also
// set for this test process, so ProjectDir and History look where the CLI
// writes. It returns the env for the claude process.
func fakeClaude(t *testing.T, script fakeapi.Script) []string {
	t.Helper()
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := fakeapi.Start(t, script)
	t.Cleanup(func() {
		// If the model answered but the fake API saw nothing, claude talked
		// to something else: fail loudly rather than pass on a real model.
		if len(srv.Requests()) == 0 {
			t.Error("claude never reached the fake API")
		}
	})
	return srv.Env(home)
}

func hasToolResult(r fakeapi.Request) bool {
	for _, m := range r.Messages {
		if len(m.ToolResults) > 0 {
			return true
		}
	}
	return false
}

var (
	codeWordRe   = regexp.MustCompile(`code word is ([A-Z]+-[0-9]+)`)
	secondWordRe = regexp.MustCompile(`second word: ([A-Z]+)`)
	exactlyRe    = regexp.MustCompile(`Reply with exactly: ([A-Z-]+)`)
)

// memoryModel is a model that answers only from what the CLI sent it: a
// question about the code word is answered right only if the conversation
// that reached the API still holds it (after a kill, an idle stop, a
// terminal turn).
func memoryModel(r fakeapi.Request) fakeapi.Reply {
	var all string
	for _, m := range r.Messages {
		all += m.Text + "\n"
	}
	last := r.Last().Text
	find := func(re *regexp.Regexp) string {
		if m := re.FindAllStringSubmatch(all, -1); len(m) > 0 {
			return m[len(m)-1][1]
		}
		return "UNKNOWN"
	}
	switch {
	case strings.Contains(last, "What are the two words"):
		return fakeapi.Text(find(codeWordRe) + " " + find(secondWordRe))
	case strings.Contains(last, "What is the code word"), strings.Contains(last, "Repeat the code word"):
		return fakeapi.Text(find(codeWordRe))
	}
	if m := exactlyRe.FindStringSubmatch(last); m != nil {
		return fakeapi.Text(m[1])
	}
	return fakeapi.Text("OK")
}

func lifecycleSession(t *testing.T, sc SessionConfig) (*Session, func() []Event) {
	t.Helper()
	return sessionWithEnv(t, sc, fakeClaude(t, memoryModel))
}

func sessionWithEnv(t *testing.T, sc SessionConfig, env []string) (*Session, func() []Event) {
	t.Helper()
	var mu sync.Mutex
	var evs []Event
	sc.Model, sc.MaxTurns = "haiku", 3
	if sc.WorkDir == "" {
		sc.WorkDir = t.TempDir()
	}
	sc.Env = env
	sc.OnEvent = func(e Event) {
		if e.Kind != EventStream {
			mu.Lock()
			evs = append(evs, e)
			mu.Unlock()
		}
	}
	s, err := OpenSession(sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, func() []Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]Event(nil), evs...)
	}
}

// TestSession_ResumeAfterKill (scenario S1): the claude process is killed;
// the next Send reopens it with --resume under the same id, and the agent
// still knows what it was told.
func TestSession_ResumeAfterKill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s, events := lifecycleSession(t, SessionConfig{})
	t1, err := s.Query(ctx, "The code word is ORCA-17. Reply with exactly: OK", nil)
	if err != nil {
		t.Fatal(err)
	}
	if t1.SessionID != s.ID() {
		t.Fatalf("session id %q, want %q", t1.SessionID, s.ID())
	}
	if out, err := exec.Command("pkill", "-9", "-f", "session-id "+s.ID()).CombinedOutput(); err != nil {
		t.Fatalf("pkill: %v %s", err, out)
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.Running() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if s.Running() {
		t.Fatal("process still running after kill")
	}
	t2, err := s.Query(ctx, "What is the code word? Reply with just the word.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if t2.SessionID != s.ID() || !strings.Contains(t2.Text, "ORCA") {
		t.Fatalf("after kill: %q in %q", t2.Text, t2.SessionID)
	}
	var kinds []string
	var resumed []bool
	for _, e := range events() {
		kinds = append(kinds, string(e.Kind))
		if e.Kind == EventStarted {
			resumed = append(resumed, e.Resumed)
		}
	}
	if len(resumed) != 2 || resumed[0] || !resumed[1] {
		t.Errorf("events %v, resumed %v", kinds, resumed)
	}
}

// TestSession_HandOverLock (scenario S3): the session is released to a
// terminal that takes the lock and runs claude --resume itself; Send is then
// refused with the held-elsewhere error and starts nothing; once the terminal
// drops the lock, Reacquire resumes the same session, which now includes the
// terminal's turn.
func TestSession_HandOverLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	env := fakeClaude(t, memoryModel) // sets HOME first: ProjectDir depends on it
	work := t.TempDir()
	lockDir, err := ProjectDir(work)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := sessionWithEnv(t, SessionConfig{WorkDir: work, LockDir: lockDir}, env)
	if _, err := s.Query(ctx, "The code word is HERON-5. Reply with exactly: OK", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx); err != nil {
		t.Fatal(err)
	}

	// The person's terminal: take the lock, then continue the session.
	term, err := LockSession(lockDir, s.ID(), "terminal test")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "claude", "-p", "--model", "haiku", "--resume", s.ID(),
		"Remember also the second word: MAPLE. Reply with exactly: NOTED")
	cmd.Dir = work
	cmd.Env = append(cmd.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "NOTED") {
		t.Fatalf("terminal turn: %v %s", err, out)
	}

	err = s.Send(ctx, "hello")
	var held *HeldError
	if !errors.As(err, &held) || held.Holder != "terminal test" {
		t.Fatalf("Send while the terminal holds the lock = %v", err)
	}
	if s.Running() {
		t.Fatal("Send started a process while the session was held elsewhere")
	}

	if err := term.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := s.Reacquire(ctx); err != nil {
		t.Fatal(err)
	}
	turn, err := s.Query(ctx, "What are the two words? Reply with just the two words.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.SessionID != s.ID() || !strings.Contains(turn.Text, "HERON") || !strings.Contains(turn.Text, "MAPLE") {
		t.Fatalf("after reacquire: %q in %q", turn.Text, turn.SessionID)
	}

	// The lock sits next to the transcript it guards.
	if _, err := os.Stat(filepath.Join(lockDir, s.ID()+".jsonl")); err != nil {
		t.Errorf("no transcript next to the lock: %v", err)
	}
	// History has all three turns in order, the terminal's one included.
	hist, err := s.History(sessions.HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, m := range hist {
		lines = append(lines, m.Role+": "+m.Text)
	}
	all := strings.Join(lines, "\n")
	iH, iM, iW := strings.Index(all, "HERON-5. Reply"), strings.Index(all, "MAPLE. Reply"), strings.Index(all, "What are the two words")
	if len(hist) != 6 || iH < 0 || iM < iH || iW < iM {
		t.Fatalf("history:\n%s", all)
	}
}

// TestSession_IdleShutdownReopens (scenario S15): with a 5 s idle timeout the
// process exits after 6 quiet seconds, and the next Send starts it again with
// --resume under the same id; the agent remembers the earlier turn.
func TestSession_IdleShutdownReopens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s, events := lifecycleSession(t, SessionConfig{IdleTimeout: 5 * time.Second})
	if _, err := s.Query(ctx, "The code word is LYNX-3. Reply with exactly: OK", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(6 * time.Second)
	if s.Running() {
		t.Fatal("process still running after 6 idle seconds")
	}
	turn, err := s.Query(ctx, "What is the code word? Reply with just the word.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.SessionID != s.ID() || !strings.Contains(turn.Text, "LYNX") {
		t.Fatalf("after idle stop: %q in %q", turn.Text, turn.SessionID)
	}
	var stopped bool
	var resumed []bool
	for _, e := range events() {
		switch e.Kind {
		case EventStopped:
			stopped = stopped || e.Text == "idle"
		case EventStarted:
			resumed = append(resumed, e.Resumed)
		case EventExited:
			if e.Err != nil {
				t.Errorf("idle stop was not a clean exit: %v", e.Err)
			}
		}
	}
	if !stopped || len(resumed) != 2 || resumed[0] || !resumed[1] {
		t.Errorf("stopped=%v resumed=%v", stopped, resumed)
	}
}

// TestSession_SendDuringTurn (scenario S14): Send returns at once also while
// the agent runs a 20 s command, and the message sent then is answered after
// that command, in order, with nothing lost. (The CLI folds it into the
// running turn: it reaches the model at the next step, after the command.)
func TestSession_SendDuringTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// The model runs a 20 s command, and its next request (the one carrying
	// the command's result) is answered with B-ARRIVED only if the message
	// sent meanwhile reached it.
	env := fakeClaude(t, func(r fakeapi.Request) fakeapi.Reply {
		if len(r.Last().ToolResults) == 0 && !hasToolResult(r) {
			return fakeapi.Tool("Bash", map[string]any{"command": "sleep 20 && echo first"})
		}
		if r.Has("B-ARRIVED") {
			return fakeapi.Text("DONE-A B-ARRIVED")
		}
		return fakeapi.Text("DONE-A")
	})
	var mu sync.Mutex
	var log []string // one entry per event, in arrival order
	results := make(chan struct{}, 4)
	toolStarted := make(chan struct{}, 1)
	s, err := OpenSession(SessionConfig{Config: Config{
		Model: "haiku", MaxTurns: 4, WorkDir: t.TempDir(), Env: env,
		OnEvent: func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			switch e.Kind {
			case EventSent:
				log = append(log, "sent:"+e.Text[:1])
			case EventAccepted:
				// The CLI's echo (--replay-user-messages) says where it took
				// the message: B joins A's running turn.
				log = append(log, fmt.Sprintf("taken:%s(steer=%v)", e.Text[:1], e.Steer))
			case EventStream:
				ev := e.Stream
				switch {
				case ev.IsResult():
					log = append(log, "result")
					results <- struct{}{}
				case ev.Type == "user" && strings.Contains(string(ev.Message), "tool_result"):
					log = append(log, "tool_result")
				case ev.AssistantMessage() != nil:
					for _, b := range ev.AssistantMessage().Content {
						switch {
						case b.Type == "tool_use":
							log = append(log, "tool_use")
							select {
							case toolStarted <- struct{}{}:
							default:
							}
						case b.Type == "text" && strings.Contains(b.Text, "B-ARRIVED"):
							log = append(log, "answer:B")
						}
					}
				}
			}
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Send(ctx, "A: run the shell command `sleep 20 && echo first` with the Bash tool, then reply with exactly: DONE-A"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-toolStarted:
	case <-ctx.Done():
		t.Fatal("the command never started")
	}
	time.Sleep(2 * time.Second) // well inside the 20 s command
	start := time.Now()
	if err := s.Send(ctx, "B: also put the word B-ARRIVED in your answer."); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Send took %v during a turn", d)
	}
	// Wait for the turn(s) to end and the B answer to show up.
	deadline := time.After(2 * time.Minute)
	for {
		select {
		case <-results:
		case <-deadline:
			t.Fatal("no result")
		}
		mu.Lock()
		joined := strings.Join(log, " ")
		mu.Unlock()
		if strings.Contains(joined, "answer:B") && strings.HasSuffix(joined, "result") && !s.Busy() {
			break
		}
	}
	mu.Lock()
	joined := strings.Join(log, " ")
	mu.Unlock()
	t.Logf("events: %s", joined)
	order := []string{"sent:A", "taken:A(steer=false)", "tool_use", "sent:B", "tool_result", "taken:B(steer=true)", "answer:B", "result"}
	pos := 0
	for _, want := range order {
		i := strings.Index(joined[pos:], want)
		if i < 0 {
			t.Fatalf("%q missing or out of order in: %s", want, joined)
		}
		pos += i + len(want)
	}
}

// TestSession_QueryRightAfterSend: a Query written while the turn of an
// earlier Send is still running, in a turn with no step left to fold it
// into, gets a turn of its own and that turn's answer, not the earlier one
// (the result of A arrives after the Query started).
func TestSession_QueryRightAfterSend(t *testing.T) {
	env := fakeClaude(t, func(r fakeapi.Request) fakeapi.Reply {
		last := r.Last().Text
		switch {
		case strings.Contains(last, "MSG-B"):
			return fakeapi.Text("REPLY-B")
		case strings.Contains(last, "MSG-A"):
			return fakeapi.Text("REPLY-A")
		}
		return fakeapi.Text("?")
	})
	var log eventLog
	s, err := OpenSession(SessionConfig{Config: Config{
		Model: "haiku", MaxTurns: 2, WorkDir: t.TempDir(), Env: env, OnEvent: log.add,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.Send(ctx, "MSG-A"); err != nil {
		t.Fatal(err)
	}
	turn, err := s.Query(ctx, "MSG-B", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Text != "REPLY-B" {
		t.Fatalf("Query(MSG-B) = %q; events: %s", turn.Text, log.kinds())
	}
	acc := log.accepted()
	if len(acc) != 2 || acc[0].Text != "MSG-A" || acc[1].Text != "MSG-B" || acc[1].Steer {
		t.Fatalf("accepted = %+v", acc)
	}
	waitFor(t, "idle", func() bool { return !s.Busy() })
	t.Logf("events: %s", log.kinds())
}

// TestSession_StopDuringTurn: Stop interrupts a running turn and returns no
// error, although the CLI exits 1 after an interrupted turn; an idle Stop
// exits 0. The session resumes on the next Query.
func TestSession_StopDuringTurn(t *testing.T) {
	env := fakeClaude(t, func(r fakeapi.Request) fakeapi.Reply {
		if strings.Contains(r.Last().Text, "slow") && len(r.Last().ToolResults) == 0 {
			return fakeapi.Tool("Bash", map[string]any{"command": "sleep 30"})
		}
		return fakeapi.Text("ok")
	})
	var log eventLog
	s, err := OpenSession(SessionConfig{Config: Config{
		Model: "haiku", WorkDir: t.TempDir(), Env: env, SkipPermissions: true, OnEvent: log.add,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.Send(ctx, "slow"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the tool call", func() bool { return strings.Contains(log.kinds(), "assistant") })
	start := time.Now()
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("Stop during a turn = %v", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("Stop took %v", d)
	}
	if s.Running() {
		t.Fatal("still running")
	}
	if turn, err := s.Query(ctx, "hi", nil); err != nil || turn.Text != "ok" {
		t.Fatalf("after Stop: %+v %v", turn, err)
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("idle Stop = %v", err)
	}
}

// TestSession_ControlModelModeCompact: set_model and set_permission_mode reach
// the running CLI (the next request uses the new model; an unknown mode is
// rejected), and Compact shrinks the conversation sent to the model.
func TestSession_ControlModelModeCompact(t *testing.T) {
	var mu sync.Mutex
	var reqs []fakeapi.Request
	env := fakeClaude(t, func(r fakeapi.Request) fakeapi.Reply {
		mu.Lock()
		reqs = append(reqs, r)
		mu.Unlock()
		return fakeapi.Text("ok")
	})
	s, err := OpenSession(SessionConfig{Config: Config{Model: "haiku", WorkDir: t.TempDir(), Env: env}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	last := func() fakeapi.Request {
		mu.Lock()
		defer mu.Unlock()
		return reqs[len(reqs)-1]
	}
	for i := range 3 {
		if _, err := s.Query(ctx, fmt.Sprint("turn ", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	before := len(last().Messages)
	if err := s.SetModel(ctx, "sonnet"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPermissionMode(ctx, "acceptEdits"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPermissionMode(ctx, "bogus"); err == nil || !strings.Contains(err.Error(), "acceptEdits") {
		t.Fatalf("bogus mode: %v", err)
	}
	if _, err := s.Query(ctx, "after", nil); err != nil {
		t.Fatal(err)
	}
	if m := last().Model; !strings.Contains(m, "sonnet") {
		t.Fatalf("request model after SetModel = %q", m)
	}
	if err := s.Compact(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Query(ctx, "after compact", nil); err != nil {
		t.Fatal(err)
	}
	if after := len(last().Messages); after >= before+2 {
		t.Fatalf("compact did not shrink the conversation: %d messages before, %d after", before, after)
	}
}

// TestSession_ImageAndFile: an image part reaches the model as an image
// block, and a file reference makes the CLI read the file and hand its
// content to the model.
func TestSession_ImageAndFile(t *testing.T) {
	var mu sync.Mutex
	var images []string
	var text string
	env := fakeClaude(t, func(r fakeapi.Request) fakeapi.Reply {
		mu.Lock()
		defer mu.Unlock()
		l := r.Last()
		images, text = l.Images, l.Text
		return fakeapi.Text("ok")
	})
	wd := t.TempDir()
	if err := os.WriteFile(filepath.Join(wd, "notes.txt"), []byte("NOTE-CONTENT-7731"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSession(SessionConfig{Config: Config{Model: "haiku", WorkDir: wd, Env: env}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.SendParts(ctx, []Part{{Text: "what is in the picture and in"}, {File: "notes.txt"}, {Image: &Image{Data: onePixelPNG}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a model request", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return text != ""
	})
	mu.Lock()
	defer mu.Unlock()
	if len(images) != 1 || images[0] != "image/png" {
		t.Fatalf("images reaching the model: %v", images)
	}
	if !strings.Contains(text, "NOTE-CONTENT-7731") || !strings.Contains(text, "what is in the picture") {
		t.Fatalf("the file content did not reach the model: %q", text)
	}
}

// TestSession_HistoryUnderChildHome: HOME or CLAUDE_CONFIG_DIR set only for
// the claude process (Config.Env), not for this one: History reads the
// transcript where that process wrote it, and the lock helper points there.
func TestSession_HistoryUnderChildHome(t *testing.T) {
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	for _, how := range []string{"HOME", "CLAUDE_CONFIG_DIR", "relative CLAUDE_CONFIG_DIR", "../ from a symlinked work dir"} {
		t.Run(how, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			srv := fakeapi.Start(t, memoryModel)
			home := t.TempDir()
			env := srv.Env(home)                          // HOME for the child only; this test keeps its own
			work, _ := filepath.EvalSymlinks(t.TempDir()) // not this test's own dir
			where := filepath.Join(home, ".claude", "projects")
			switch how {
			case "CLAUDE_CONFIG_DIR":
				cfg := t.TempDir()
				env = append(env, "CLAUDE_CONFIG_DIR="+cfg)
				where = filepath.Join(cfg, "projects")
			case "relative CLAUDE_CONFIG_DIR": // the CLI takes it from its own dir
				env = append(env, "CLAUDE_CONFIG_DIR=.cfg")
				where = filepath.Join(work, ".cfg", "projects")
			case "../ from a symlinked work dir": // from the real dir, not the link's
				real := filepath.Join(work, "deep", "in")
				if err := os.MkdirAll(real, 0o755); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(work, "link")
				if err := os.Symlink(real, link); err != nil {
					t.Fatal(err)
				}
				env = append(env, "CLAUDE_CONFIG_DIR=../cfg")
				where = filepath.Join(work, "deep", "cfg", "projects")
				work = link
			}
			s, _ := sessionWithEnv(t, SessionConfig{WorkDir: work}, env)
			if _, err := s.Query(ctx, "The code word is OTTER-3. Reply with exactly: OK", nil); err != nil {
				t.Fatal(err)
			}
			if len(srv.Requests()) == 0 {
				t.Fatal("claude never reached the fake API")
			}
			hist, err := s.History(sessions.HistoryOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(hist) != 2 || !strings.Contains(hist[0].Text, "OTTER-3") {
				t.Fatalf("history: %+v", hist)
			}
			dir, err := ProjectDirEnv(env, s.cfg.WorkDir)
			if err != nil || !strings.HasPrefix(dir, where) {
				t.Fatalf("ProjectDirEnv = %q %v, want under %s", dir, err, where)
			}
			if _, err := os.Stat(filepath.Join(dir, s.ID()+".jsonl")); err != nil {
				t.Fatalf("transcript not where ProjectDirEnv says: %v", err)
			}
		})
	}
}
