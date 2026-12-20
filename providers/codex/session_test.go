package codex

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

func TestInvalidConfigurationAndClosedSession(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
	dir := t.TempDir()
	s, err := Open(Config{ID: "id", Cwd: dir, Socket: filepath.Join(dir, "missing")})
	if err != nil {
		t.Fatal(err)
	}
	if s.ID() != "id" || s.SpentUSD() != 0 || s.Tasks() != nil {
		t.Fatal("unexpected session metadata")
	}
	if !errors.Is(s.StopTask(ctx, "x"), agent.ErrUnsupported) || !errors.Is(s.Reacquire(ctx), agent.ErrUnsupported) {
		t.Fatal("unsupported methods did not return ErrUnsupported")
	}
	if err := s.Attach(ctx); err == nil {
		t.Fatal("connected to a missing socket")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.Attach(ctx), ErrClosed) || !errors.Is(s.Interrupt(ctx), ErrClosed) {
		t.Fatal("closed session accepted operation")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonRefusesUnpinnedBinary(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	binary := filepath.Join(dir, "codex")
	socket := filepath.Join(dir, "sock")
	if _, err := Daemon(ctx, binary, dir, "relative"); err == nil {
		t.Fatal("accepted relative socket")
	}
	if _, err := Daemon(ctx, binary, dir, socket); err == nil {
		t.Fatal("accepted missing binary")
	}
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 'codex-cli 0.0.0'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Daemon(ctx, binary, dir, socket); err == nil || !strings.Contains(err.Error(), Version) {
		t.Fatalf("version error = %v", err)
	}
}

func TestConvertPartsRejectsInvalidInputs(t *testing.T) {
	for _, parts := range [][]agent.Part{
		{{Image: &agent.Image{Data: []byte("not an image")}}},
		{{File: "file"}},
		{{Text: strings.Repeat("x", maxMessage/2)}},
	} {
		if _, _, err := convertParts(parts); !errors.Is(err, agent.ErrInvalidInput) {
			t.Fatalf("conversion error = %v", err)
		}
	}
}

func TestTurnCompletionWithdrawsAllPendingApprovals(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Config{ID: "test", Socket: filepath.Join(dir, "sock"), Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	s.rpc, s.threadID, s.turnID, s.state = &rpc{}, "thread", "turn", agent.StateBusy
	for _, id := range []string{`"first"`, "2", "3"} {
		s.handle(message{ID: json.RawMessage(id), Method: "item/fileChange/requestApproval", Params: json.RawMessage(`{"threadId":"thread","turnId":"turn"}`)}, nil)
	}
	if err := s.Approve(context.Background(), `"first"`, agent.Decision{Allow: true, Input: json.RawMessage(`{}`)}); err == nil || errors.Is(err, agent.ErrUnknownApproval) {
		t.Fatalf("approval with replacement arguments = %v", err)
	}
	if p := s.Pending(); len(p) != 3 {
		t.Fatalf("approval consumed: %+v", p)
	}

	s.handle(message{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"thread","turn":{"id":"turn","status":"failed","error":{"message":"inference failed"}}}`)}, nil)
	if p := s.Pending(); len(p) != 0 {
		t.Fatalf("pending after completion: %+v", p)
	}
	events, err := s.Log().Since(0)
	if err != nil {
		t.Fatal(err)
	}
	settled := 0
	for _, event := range events {
		if event.Kind == agent.EventApprovalDone {
			settled++
			if event.Approval.Outcome != "cancelled" {
				t.Fatalf("settlement = %+v", event.Approval)
			}
		}
	}
	if settled != 3 {
		t.Fatalf("settled %d approvals, want 3", settled)
	}
}

type observedWrite struct {
	net.Conn
	started chan struct{}
}

func (w observedWrite) Write(b []byte) (int, error) {
	close(w.started)
	return w.Conn.Write(b)
}

func TestBlockedSocketWritesLeaveSessionReadable(t *testing.T) {
	for _, approvalResponse := range []bool{true, false} {
		name := "unsupported request"
		if approvalResponse {
			name = "approval"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			started := make(chan struct{})
			rpc := &rpc{s: &socket{Conn: observedWrite{Conn: client, started: started}}}
			dir := t.TempDir()
			s, err := Open(Config{ID: "test", Cwd: dir, Socket: filepath.Join(dir, "socket")})
			if err != nil {
				t.Fatal(err)
			}
			s.rpc, s.threadID, s.state = rpc, "thread", agent.StateBusy
			params := json.RawMessage(`{"threadId":"thread","requestId":1}`)
			done := make(chan error, 1)
			if approvalResponse {
				s.handle(message{ID: json.RawMessage("1"), Method: "item/commandExecution/requestApproval", Params: params}, nil)
				go func() { done <- s.Approve(ctx, "1", agent.Decision{Allow: true}) }()
			} else {
				go func() {
					s.handle(message{ID: json.RawMessage("1"), Method: "unrecognized/request", Params: params}, nil)
					done <- nil
				}()
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("socket write did not start")
			}
			state := make(chan agent.State, 1)
			go func() {
				if approvalResponse {
					s.handle(message{Method: "serverRequest/resolved", Params: params}, nil)
				}
				state <- s.State()
			}()
			select {
			case got := <-state:
				if got != agent.StateBusy {
					t.Fatalf("state during the stalled write = %s", got)
				}
			case <-time.After(time.Second):
				t.Fatal("stalled socket write blocked the session lock")
			}
			if _, err := peer.Read(make([]byte, 256)); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if approvalResponse {
				events, err := s.Log().Since(0)
				if err != nil || len(events) != 2 || events[1].Kind != agent.EventApprovalDone || events[1].Approval.Outcome != "allow" {
					t.Fatalf("approval resolved during write: events=%+v, err=%v", events, err)
				}
			}
		})
	}
}
