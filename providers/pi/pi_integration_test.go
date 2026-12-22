//go:build integration

package pi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The scenarios on the real `pi`, with a scripted model on 127.0.0.1: no
// account and no cost.
func TestReal(t *testing.T) {
	bin, err := exec.LookPath("pi")
	if err != nil {
		t.Skip("no pi on PATH")
	}
	v, err := exec.Command(bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pi %s (written against %s)", strings.TrimSpace(string(v)), Version)
	api := httptest.NewServer(http.HandlerFunc(scriptedModel))
	t.Cleanup(api.Close)
	home := t.TempDir()
	model := func(id string) map[string]any {
		return map[string]any{"id": id, "input": []string{"text", "image"}, "contextWindow": 100000, "maxTokens": 1000,
			"cost": map[string]any{"input": 1000, "output": 2000, "cacheRead": 0, "cacheWrite": 0}}
	}
	models, err := json.Marshal(map[string]any{"providers": map[string]any{"fake": map[string]any{
		"baseUrl": api.URL + "/v1", "api": "openai-completions", "apiKey": "none", "models": []any{model("one"), model("two")}}}})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(home, "models.json"), models, 0o600))
	scenarios(t, func(c *Config) {
		c.Binary, c.Model = bin, "fake/one"
		c.Env = []string{"PI_CODING_AGENT_DIR=" + home, "PI_OFFLINE=1"}
	})
}

// scriptedModel answers like the fake: "tool Bash CMD" is a call of bash,
// "slow" writes for ten seconds, anything else is echoed.
func scriptedModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(map[string]any{"id": "c", "object": "chat.completion.chunk", "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}})
		fmt.Fprintf(w, "data: %s\n\n", b)
		w.(http.Flusher).Flush()
	}
	last := req.Messages[len(req.Messages)-1]
	text := strings.Join(texts(last.Content), " ")
	cmd, tool := strings.CutPrefix(text, "tool Bash ")
	switch {
	case last.Role == "user" && tool:
		args, _ := json.Marshal(map[string]any{"command": cmd})
		send(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_%d", time.Now().UnixNano()),
			"type": "function", "function": map[string]any{"name": "bash", "arguments": string(args)}}}}, nil)
		send(map[string]any{}, "tool_calls")
	case last.Role == "user" && strings.HasPrefix(text, "slow"):
		for range 100 {
			send(map[string]any{"role": "assistant", "content": "word "}, nil)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		send(map[string]any{}, "stop")
	default:
		send(map[string]any{"role": "assistant", "content": "echo: " + text}, nil)
		send(map[string]any{}, "stop")
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}
