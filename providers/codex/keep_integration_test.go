//go:build integration

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// The real app-server streams a turn, and the hook starts to fail in the middle of it. That
// the turn stopped is seen on the model's side: the daemon drops its request.
func TestKeepFailureStopsTheRealTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	entered, speak, dropped := make(chan struct{}, 4), make(chan struct{}), make(chan struct{}, 4)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-speak:
		case <-ctx.Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		item := map[string]any{"type": "message", "id": "msg_test", "role": "assistant", "status": "in_progress", "content": []any{}}
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp"}},
			{"type": "response.output_item.added", "output_index": 0, "item": item},
			{"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "item_id": "msg_test", "delta": "unkept words"},
		} {
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			dropped <- struct{}{}
		case <-ctx.Done():
		}
	}))
	defer model.Close()
	config := startAppServer(t, ctx, modelConfig(model.URL))
	config.KeepPatience = 200 * time.Millisecond
	config.Keep = func(_ context.Context, e agent.Event) error {
		if e.Kind == agent.EventText {
			return errors.New("disk full")
		}
		return nil
	}
	s := openTestSession(t, config)
	events := followTestSession(t, ctx, s)
	if err := s.Send(ctx, "start a turn"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("Codex did not reach the test model")
	}
	close(speak)
	select {
	case <-dropped:
	case <-ctx.Done():
		t.Fatal("the turn goes on: the daemon kept its model request")
	}
	for e := range events {
		if e.Kind == agent.EventText {
			t.Fatalf("an event that was not kept is shown: %s", e.Text)
		}
	}
	if s.State() != agent.StateFailed {
		t.Fatalf("state %s", s.State())
	}
	if err := s.Close(); !errors.Is(err, agent.ErrNotKept) || !errors.Is(s.Log().Err(), agent.ErrNotKept) {
		t.Fatalf("Close = %v, log %v", err, s.Log().Err())
	}
}
