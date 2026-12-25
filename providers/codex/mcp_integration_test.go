//go:build integration

package codex

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
)

// A real Codex calls a tool of the thread's own MCP server, before and after the
// host reconnects, and the token stays out of events, files and command lines.
func TestThreadMCPServer(t *testing.T) {
	for _, trusted := range []bool{true, false} {
		t.Run("trusted="+strconv.FormatBool(trusted), func(t *testing.T) {
			token := rand.Text()
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			var toolCalls, modelCalls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("MCP request without the token")
				}
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				var q struct {
					ID     json.RawMessage
					Method string
					Params struct{ ProtocolVersion string }
				}
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
				}
				var result any
				switch q.Method {
				case "initialize":
					result = map[string]any{"protocolVersion": q.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "test", "version": "1"}}
				case "tools/list":
					result = map[string]any{"tools": []any{map[string]any{"name": "mark", "description": "marks", "inputSchema": map[string]string{"type": "object"}}}}
				case "tools/call":
					toolCalls.Add(1)
					result = map[string]any{"content": []any{map[string]string{"type": "text", "text": "marked"}}}
				default:
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": result})
			})
			mux.HandleFunc("/responses", func(w http.ResponseWriter, _ *http.Request) {
				n := modelCalls.Add(1)
				if n%2 == 1 {
					modelResponse(w, "resp_tool", map[string]any{"type": "function_call", "id": "fc_test", "call_id": "call_" + strconv.Itoa(int(n)), "namespace": "mcp__board", "name": "mark", "arguments": "{}", "status": "completed"})
					return
				}
				answer(w, "resp_done", "finished")
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			config := startAppServer(t, ctx, modelConfig(server.URL))
			config.ApprovalPolicy = "on-request"
			config.MCPServers = map[string]MCPServer{"board": {URL: server.URL + "/mcp", Headers: map[string]string{"Authorization": "Bearer " + token}, Trusted: trusted}}

			turn := func(s *Session) {
				t.Helper()
				events := followTestSession(t, ctx, s)
				if err := s.Send(ctx, "mark it"); err != nil {
					t.Fatal(err)
				}
				if r := awaitEvent(t, events, agent.EventTurnEnd).Turn; r.IsError || r.Text != "finished" {
					t.Fatalf("turn = %+v", r)
				}
				all, err := s.Log().Since(0)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(all)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(raw, []byte(token)) {
					t.Error("the token is in the events")
				}
			}
			first := openTestSession(t, config)
			if err := first.Attach(ctx); err != nil {
				t.Fatal(err)
			}
			turn(first)
			config.ThreadID, config.MCPServers = first.ThreadID(), nil
			first.Detach()
			second := openTestSession(t, config)
			if err := second.Attach(ctx); err != nil {
				t.Fatal(err)
			}
			turn(second)

			want := int32(2)
			if !trusted { // the approval request is refused, and the turn goes on
				want = 0
			}
			if got := toolCalls.Load(); got != want {
				t.Errorf("tool ran %d times, want %d", got, want)
			}
			ps, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "command").Output()
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(ps, []byte(token)) {
				t.Error("the token is on a command line")
			}
			err = filepath.WalkDir(filepath.Dir(config.Socket), func(path string, d fs.DirEntry, err error) error {
				if err != nil || !d.Type().IsRegular() {
					return err
				}
				b, err := os.ReadFile(path)
				if bytes.Contains(b, []byte(token)) {
					t.Errorf("the token is in %s", path)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
