package client

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
)

// refuseHook blocks a message with "rejectme" and stops one with "haltme".
func refuseHook() map[string][]HookMatcher {
	return map[string][]HookMatcher{"UserPromptSubmit": {{Callbacks: []HookCallback{
		func(_ context.Context, in json.RawMessage, _ string) (json.RawMessage, error) {
			switch {
			case strings.Contains(string(in), "rejectme"):
				return json.RawMessage(`{"decision":"block","reason":"not this one"}`), nil
			case strings.Contains(string(in), "haltme"):
				return json.RawMessage(`{"continue":false,"stopReason":"halted"}`), nil
			}
			return json.RawMessage(`{}`), nil
		},
	}}}}
}

// openRefusing starts the real CLI against a fake API that answers "OK", or
// runs a slow command first when asked to.
func openRefusing(t *testing.T) (*Session, *keptLog) {
	t.Helper()
	env := fakeClaude(t, func(q fakeapi.Request) fakeapi.Reply {
		if strings.Contains(q.Last().Text, "run the tool") && !hasToolResult(q) {
			return fakeapi.Tool("Bash", map[string]any{"command": "sleep 3", "description": "test"})
		}
		return fakeapi.Text("OK")
	})
	log := &keptLog{}
	s, err := OpenSession(SessionConfig{
		Config: Config{Model: "haiku", WorkDir: t.TempDir(), Env: env, OnEvent: log.add, Hooks: refuseHook()},
		ID:     NewSessionID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, log
}

func queryIn(t *testing.T, s *Session, prompt string) (*Turn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return s.Query(ctx, prompt, nil)
}

func wantAnswer(t *testing.T, s *Session, prompt string) {
	t.Helper()
	if turn, err := queryIn(t, s, prompt); err != nil || turn.Text != "OK" {
		t.Fatalf("Query(%q) = %+v, %v", prompt, turn, err)
	}
	if s.Busy() {
		t.Fatalf("busy after Query(%q)", prompt)
	}
}

func wantRefused(t *testing.T, err error, kind, reason string) {
	t.Helper()
	if e, ok := claudecli.IsRefusedError(err); !ok || e.Kind != kind || e.Reason != reason {
		t.Fatalf("err = %v, want %s: %s", err, kind, reason)
	}
}

// A refused message ends at once, also as the first one of a process, and
// the messages after it are answered.
func TestRefusedMessage(t *testing.T) {
	s, _ := openRefusing(t)
	_, err := queryIn(t, s, "rejectme")
	wantRefused(t, err, claudecli.BlockedByHook, "not this one")
	wantAnswer(t, s, "one")
	_, err = queryIn(t, s, "haltme")
	wantRefused(t, err, claudecli.StoppedByHook, "halted")
	wantAnswer(t, s, "two")

	// Sent without waiting: the Query after it gets its own answer, not the
	// refused message's empty result.
	if err := s.Send(context.Background(), "rejectme"); err != nil {
		t.Fatal(err)
	}
	wantAnswer(t, s, "three")
}

// Refused while a turn runs: that turn goes on, and only the Query whose
// message was refused gets the error.
func TestRefusedMessage_RunningTurn(t *testing.T) {
	for _, c := range []struct{ name, query, send string }{
		{"the query", "rejectme", "allowed"},
		{"another message", "allowed", "rejectme"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, log := openRefusing(t)
			if err := s.Send(context.Background(), "run the tool"); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the turn to start", func() bool {
				for _, e := range log.all() {
					if e.Kind == EventAccepted {
						return true
					}
				}
				return false
			})
			sent := make(chan error, 1)
			go func() {
				time.Sleep(500 * time.Millisecond) // after the Query's message
				sent <- s.Send(context.Background(), c.send)
			}()
			turn, err := queryIn(t, s, c.query)
			if serr := <-sent; serr != nil {
				t.Fatal(serr)
			}
			if c.query == "rejectme" {
				wantRefused(t, err, claudecli.BlockedByHook, "not this one")
			} else if err != nil || turn.Text != "OK" {
				t.Fatalf("Query = %+v, %v", turn, err)
			}
			wantAnswer(t, s, "after")
		})
	}
}
