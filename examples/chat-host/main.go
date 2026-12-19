// Command chat-host keeps one Claude session open the way a chat server
// would, driven from stdin: every line you type is sent at once (also while
// the agent works: it then steers the running turn), the session's events are
// printed as they happen, tool calls wait for your /allow or /deny, a killed
// or idle claude comes back with --resume on the next message, and /release
// hands the session to a terminal (`cag attach <id>`) until /reacquire.
//
//	go run ./examples/chat-host -dir /tmp/play -idle 2m
//
// Commands: /interrupt  /allow  /deny [reason]  /release  /reacquire
// /history  /status  /quit. To see supervision, kill the claude process from
// another terminal (pkill -f <session id>) and type again.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
	"github.com/i-am-hero-dev/agents/providers/claude/client"
	"github.com/i-am-hero-dev/agents/providers/claude/sessions"
)

func main() {
	dir := flag.String("dir", ".", "work dir of the session")
	id := flag.String("id", "", "session id to open (default: a new one)")
	existing := flag.Bool("existing", false, "the -id session already has a transcript (open it with --resume)")
	idle := flag.Duration("idle", 0, "stop claude after this long without a turn (0: never)")
	model := flag.String("model", "haiku", "model")
	approval := flag.Duration("approval-timeout", 0, "deny a tool call nobody answered within this long (0: wait forever)")
	flag.Parse()

	if err := run(os.Stdin, os.Stdout, *dir, *id, *existing, *idle, *model, *approval); err != nil {
		log.Fatal(err)
	}
}

// approvals hands a pending tool call to the stdin loop and waits for its answer.
type approvals struct {
	mu      sync.Mutex
	waiting chan client.PermissionResult // nil when nothing waits
}

func (a *approvals) ask(ctx context.Context) (client.PermissionResult, error) {
	ch := make(chan client.PermissionResult, 1)
	a.mu.Lock()
	a.waiting = ch
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.waiting = nil; a.mu.Unlock() }()
	select {
	case r := <-ch:
		return r, nil
	case <-ctx.Done(): // timed out, withdrawn by the CLI, or the session ended
		return client.PermissionResult{}, ctx.Err()
	}
}

func (a *approvals) answer(r client.PermissionResult) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting == nil {
		return false
	}
	a.waiting <- r
	a.waiting = nil
	return true
}

func run(in io.Reader, out io.Writer, dir, id string, existing bool, idle time.Duration, model string, approvalTimeout time.Duration) error {
	lockDir, err := client.ProjectDir(dir)
	if err != nil {
		return err
	}
	var outMu sync.Mutex
	say := func(format string, args ...any) {
		outMu.Lock()
		defer outMu.Unlock()
		fmt.Fprintf(out, format+"\n", args...)
	}
	appr := &approvals{}
	if approvalTimeout == 0 {
		approvalTimeout = client.NoTimeout
	}
	s, err := client.OpenSession(client.SessionConfig{
		ID: id, Existing: existing, IdleTimeout: idle, LockDir: lockDir,
		Config: client.Config{
			Model: model, WorkDir: dir, MaxTurns: 30,
			ApprovalTimeout: approvalTimeout,
			CanUseTool: func(ctx context.Context, _ string, _ json.RawMessage, _ client.PermissionContext) (client.PermissionResult, error) {
				return appr.ask(ctx)
			},
			StderrFunc: func(line string) { say("  [stderr] %s", line) },
			OnEvent:    func(e client.Event) { printEvent(say, e) },
		},
	})
	if err != nil {
		return err
	}
	defer s.Close()
	say("session %s in %s — type a message, or /help", s.ID(), dir)

	ctx := context.Background()
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		cmd, arg, _ := strings.Cut(line, " ")
		switch cmd {
		case "":
		case "/quit":
			return nil
		case "/help":
			say("/interrupt /allow /deny [reason] /release /reacquire /history /status /quit; anything else is sent")
		case "/allow", "/deny":
			r := client.Allow()
			if cmd == "/deny" {
				r = client.Deny(strings.TrimSpace("denied by the user. " + arg))
			}
			if !appr.answer(r) {
				say("  (no tool call is waiting)")
			}
		case "/interrupt":
			report(say, s.Interrupt(ctx))
		case "/release":
			report(say, s.Release(ctx))
			say("  released. Open it in a terminal:")
			say("    cd %s && claude --resume %s", dir, s.ID())
			say("  or, so that this host waits for you (it respects the session lock):")
			say("    cag attach -dir %s %s", dir, s.ID())
			say("  /reacquire (or a message) takes it back.")
		case "/reacquire":
			report(say, s.Reacquire(ctx))
		case "/status":
			say("  running=%v busy=%v", s.Running(), s.Busy())
		case "/history":
			msgs, err := s.History(sessions.HistoryOptions{})
			report(say, err)
			for _, m := range msgs {
				text := m.Text
				for _, c := range m.ToolCalls {
					text += " [" + c.Name + "]"
				}
				say("  %-9s %s", m.Role+":", oneLine(text))
			}
		default:
			report(say, s.Send(ctx, line))
		}
	}
	return sc.Err()
}

func report(say func(string, ...any), err error) {
	switch {
	case err == nil:
	case errors.Is(err, client.ErrHeldElsewhere):
		say("  ! %v — wait for the terminal to exit", err)
	default:
		say("  ! %v", err)
	}
}

func printEvent(say func(string, ...any), e client.Event) {
	switch e.Kind {
	case client.EventStarted:
		say("  [claude started, resumed=%v]", e.Resumed)
	case client.EventStopped:
		say("  [claude stopping: %s]", e.Text)
	case client.EventExited:
		say("  [claude exited: %v]", e.Err)
	case client.EventAccepted:
		if e.Steer {
			say("  [taken into the running turn]")
		}
	case client.EventPermission:
		say("? %s wants to run: %s — /allow or /deny [reason]", e.Permission.ToolName, oneLine(string(e.Permission.Input)))
	case client.EventPermissionDone:
		say("  [%s: %s %s]", e.Permission.ToolName, e.Permission.Outcome, e.Permission.Message)
	case client.EventStream:
		printStream(say, e.Stream)
	}
}

func printStream(say func(string, ...any), ev *claudecli.StreamEvent) {
	if ev.IsResult() {
		say("  [turn done: %s, $%.4f]", ev.Subtype, ev.Cost())
		return
	}
	if m := ev.AssistantMessage(); m != nil && !ev.IsSubagent() {
		for _, b := range m.Content {
			switch b.Type {
			case "text":
				say("claude: %s", b.Text)
			case "tool_use":
				say("  [tool %s %s]", b.Name, oneLine(string(b.Input)))
			}
		}
	}
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}
