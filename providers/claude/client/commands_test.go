package client

import (
	"context"
	"errors"
	"io"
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
