//go:build integration

package codex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host/hosttest"
)

func TestHostConformance(t *testing.T) {
	hosttest.Run(t, func(t *testing.T) agent.Session {
		var mutex sync.Mutex
		toolPending := false
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/responses" || r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			var req struct{ Input []json.RawMessage }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "invalid model input", http.StatusBadRequest)
				return
			}
			mutex.Lock()
			defer mutex.Unlock()
			if !toolPending && lastUserAsksForTool(req.Input) {
				toolPending = true
				modelResponse(w, "resp_tool", map[string]any{
					"type": "function_call", "id": "fc_test", "call_id": "call_conformance", "name": "exec_command",
					"arguments": `{"cmd":"echo hi","sandbox_permissions":"require_escalated","justification":"Allow the isolated conformance command?"}`,
					"status":    "completed",
				})
				return
			}
			toolPending = false
			answer(w, "resp_text", "hello from the test model")
		}))
		t.Cleanup(model.Close)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		t.Cleanup(cancel)
		config := startAppServer(t, ctx, modelConfig(model.URL)+"\n[features]\nunified_exec = true\n")
		config.ApprovalPolicy = "on-request"
		return openTestSession(t, config)
	})
}

func lastUserAsksForTool(input []json.RawMessage) bool {
	for i := len(input) - 1; i >= 0; i-- {
		var item struct {
			Role    string
			Content []struct{ Text string }
		}
		if json.Unmarshal(input[i], &item) != nil || item.Role != "user" {
			continue
		}
		for _, part := range item.Content {
			if strings.Contains(part.Text, "tool Bash echo hi") {
				return true
			}
		}
		return false
	}
	return false
}
