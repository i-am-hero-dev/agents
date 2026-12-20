package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/transport"
)

type blockedCommandWriter struct {
	io.WriteCloser
	started chan struct{}
}

func (w *blockedCommandWriter) LookupCommand(context.Context, string) (int64, error) {
	select {
	case <-w.started:
		return 1, keeper.ErrPending
	default:
		return 0, nil
	}
}

func (w *blockedCommandWriter) WriteCommand(ctx context.Context, id string, b []byte) (int, error) {
	close(w.started)
	<-ctx.Done()
	return 0, keeper.ErrUncertain
}

func TestConcurrentInterruptCommand(t *testing.T) {
	w := &blockedCommandWriter{started: make(chan struct{})}
	s := &Session{cfg: SessionConfig{Keeper: &transport.Keeper{}}}
	s.cur.Store(&Client{keeperID: "original", stdin: w})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := s.InterruptCommand(ctx, "stop", "original")
		result <- err
	}()
	select {
	case <-w.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := s.InterruptCommand(ctx, "stop", "original"); !errors.Is(err, agent.ErrCommandBusy) {
		t.Fatalf("concurrent call: %v", err)
	}
	out, err := s.CommandOutcome(ctx, "stop")
	if err != nil || out.State != agent.PendingCommand {
		t.Fatalf("pending: %+v %v", out, err)
	}
	cancel()
	if err := <-result; !errors.Is(err, keeper.ErrUncertain) {
		t.Fatalf("lost ack: %v", err)
	}
}

type commandSink struct {
	io.WriteCloser
	seq   map[string]int64
	lines [][]byte
}

func (w *commandSink) LookupCommand(_ context.Context, id string) (int64, error) {
	return w.seq[id], nil
}
func (w *commandSink) WriteCommand(_ context.Context, id string, line []byte) (int, error) {
	w.lines = append(w.lines, line)
	w.seq[id] = int64(len(w.lines))
	return len(line), nil
}

func TestSendCommandEchoGap(t *testing.T) {
	w := &commandSink{seq: map[string]int64{}}
	s := &Session{cfg: SessionConfig{Keeper: &transport.Keeper{}}}
	c := &Client{keeperID: "live", stdin: w, kept: true}
	c.turnCond = sync.NewCond(&c.turnMu)
	s.cur.Store(c)
	ctx := context.Background()
	for i := range 2 {
		id := fmt.Sprint(i)
		out, err := s.SendCommand(ctx, id, "live", "same text", nil)
		if err != nil || out.State != agent.Delivered {
			t.Fatalf("send: %+v %v", out, err)
		}
		c.inLine(w.lines[i], out.Seq, false, false, "", nil)
	}
	var second userMessage
	if err := json.Unmarshal(w.lines[1], &second); err != nil {
		t.Fatal(err)
	}
	// The first echo is missing, and text alone cannot distinguish the two.
	c.handleLine([]byte(fmt.Sprintf(`{"type":"user","isReplay":true,"uuid":%q,"message":{"content":"same text"}}`, second.UUID)), 3, false, false)
	for i, want := range []agent.CommandState{agent.Delivered, agent.Accepted} {
		out, err := s.CommandOutcome(ctx, fmt.Sprint(i))
		if err != nil || out.State != want {
			t.Fatalf("lookup %d: %+v %v", i, out, err)
		}
	}
	out, err := s.SendCommand(ctx, "1", "live", "same text", nil)
	if err != nil || !out.Duplicate || len(w.lines) != 2 {
		t.Fatalf("repeat: %+v %v", out, err)
	}
	for i := range commandWindow {
		c.inLine(w.lines[0], int64(i+10), false, false, "", nil)
	}
	if len(c.inputs) != commandWindow {
		t.Fatal("unbounded echo history")
	}
}

func TestCommandRefusals(t *testing.T) {
	ctx := context.Background()
	s := &Session{}
	if _, err := s.SendCommand(ctx, "x", "", "hi", nil); !errors.Is(err, agent.ErrUnsupported) {
		t.Fatal(err)
	}
	if _, err := s.CommandOutcome(ctx, "x"); !errors.Is(err, agent.ErrUnsupported) {
		t.Fatal(err)
	}
	s.cfg.Keeper = &transport.Keeper{}
	if _, err := s.SendCommand(ctx, "x", "", "hi", []Part{{Text: "also"}}); !errors.Is(err, agent.ErrInvalidCommand) {
		t.Fatal(err)
	}
	if _, err := s.SendCommand(ctx, "x", "", "", []Part{}); err == nil {
		t.Fatal("empty parts accepted")
	}
	if _, err := s.SendCommand(ctx, "", "", "hi", nil); !errors.Is(err, agent.ErrInvalidCommand) {
		t.Fatal(err)
	}
	if _, err := s.CommandOutcome(ctx, ""); !errors.Is(err, agent.ErrInvalidCommand) {
		t.Fatal(err)
	}
	if out, err := s.SendCommand(ctx, "x", "old", "hi", nil); !errors.Is(err, agent.ErrKeeperChanged) || out.State != agent.Uncertain {
		t.Fatalf("stale: %+v %v", out, err)
	}
	if _, err := s.InterruptCommand(ctx, "i", ""); !errors.Is(err, keeper.ErrExited) {
		t.Fatal(err)
	}
	if _, err := s.CommandOutcome(ctx, "x"); !errors.Is(err, keeper.ErrExited) {
		t.Fatal(err)
	}
}
