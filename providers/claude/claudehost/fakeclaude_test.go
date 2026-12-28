package claudehost

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"github.com/i-am-hero-dev/agents/providers/claude/client"
)

// fakeClaude is the part of the claude CLI that the keeper tests need: the
// stream-json protocol, one Bash tool, permission requests and interrupts. It
// asks the model at ANTHROPIC_BASE_URL (internal/fakeapi), as the real one
// does, so a test runs unchanged on either. It ends when its stdin closes.
type fakeClaude struct {
	session, mode string

	mu      sync.Mutex
	out     *json.Encoder
	answers map[string]chan map[string]any // permission requests by id
	stop    context.CancelFunc             // the running turn's

	history []map[string]any
	turns   int
}

func runFakeClaude(args []string) int {
	flagOf := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	c := &fakeClaude{
		session: flagOf("--session-id") + flagOf("--resume"), mode: flagOf("--permission-mode"),
		out: json.NewEncoder(os.Stdout), answers: map[string]chan map[string]any{},
	}
	type prompt struct {
		uuid    string
		content any
	}
	prompts := make(chan prompt, 100)
	go func() {
		for p := range prompts {
			c.turn(p.uuid, p.content)
		}
	}()
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return 0
		}
		var m struct {
			Type      string `json:"type"`
			UUID      string `json:"uuid"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
			Response struct {
				RequestID string         `json:"request_id"`
				Response  map[string]any `json:"response"`
			} `json:"response"`
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &m) != nil {
			return 1
		}
		switch m.Type {
		case "user":
			prompts <- prompt{m.UUID, m.Message.Content}
		case "control_request":
			if m.Request.Subtype == "interrupt" {
				c.interrupt()
			}
			c.emit(map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": m.RequestID, "response": map[string]any{},
			}})
		case "control_response":
			c.mu.Lock()
			ch := c.answers[m.Response.RequestID]
			delete(c.answers, m.Response.RequestID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m.Response.Response
			}
		}
	}
}

func (c *fakeClaude) emit(v map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v["session_id"] = c.session
	_ = c.out.Encode(v)
}

func (c *fakeClaude) interrupt() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil {
		c.stop()
	}
}

// turn answers one prompt: model, tool, model... until the model only talks.
// The echo carries the prompt's own uuid.
func (c *fakeClaude) turn(uuid string, prompt any) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.mu.Lock()
	c.stop = cancel
	c.mu.Unlock()
	c.turns++
	c.emit(map[string]any{"type": "system", "subtype": "init", "model": "claude-haiku", "permissionMode": c.mode, "tools": []string{"Bash"}})
	user := map[string]any{"role": "user", "content": prompt}
	c.history = append(c.history, user)
	c.emit(map[string]any{"type": "user", "message": user, "uuid": cmp.Or(uuid, client.NewSessionID()), "isReplay": true})
	result := map[string]any{"type": "result", "subtype": "success", "total_cost_usd": 0.001 * float64(c.turns)}
	for {
		reply, err := c.ask(ctx)
		if err != nil {
			result["subtype"], result["is_error"] = "error_during_execution", true
			break
		}
		c.history = append(c.history, map[string]any{"role": "assistant", "content": reply["content"]})
		c.emit(map[string]any{"type": "assistant", "message": reply, "uuid": client.NewSessionID()})
		var results []any
		blocks, _ := reply["content"].([]any)
		for _, b := range blocks {
			b, _ := b.(map[string]any)
			if b["type"] == "text" {
				result["result"] = b["text"]
			}
			if b["type"] == "tool_use" {
				text, failed := c.bash(ctx, b)
				results = append(results, map[string]any{"type": "tool_result", "tool_use_id": b["id"], "content": text, "is_error": failed})
			}
		}
		if len(results) == 0 {
			break
		}
		answer := map[string]any{"role": "user", "content": results}
		c.history = append(c.history, answer)
		c.emit(map[string]any{"type": "user", "message": answer, "uuid": client.NewSessionID()})
	}
	c.emit(result)
}

func (c *fakeClaude) ask(ctx context.Context) (map[string]any, error) {
	body, err := json.Marshal(map[string]any{"model": "claude-haiku", "messages": c.history})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, os.Getenv("ANTHROPIC_BASE_URL")+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var reply map[string]any
	return reply, json.NewDecoder(resp.Body).Decode(&reply)
}

func (c *fakeClaude) bash(ctx context.Context, call map[string]any) (out string, failed bool) {
	input, _ := call["input"].(map[string]any)
	if c.mode == "default" {
		id, ch := client.NewSessionID(), make(chan map[string]any, 1)
		c.mu.Lock()
		c.answers[id] = ch
		c.mu.Unlock()
		c.emit(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{
			"subtype": "can_use_tool", "tool_name": "Bash", "input": input, "tool_use_id": call["id"],
		}})
		select {
		case a := <-ch:
			if a["behavior"] != "allow" {
				return "denied", true
			}
		case <-ctx.Done():
			return "interrupted", true
		}
	}
	command, _ := input["command"].(string)
	b, err := exec.CommandContext(ctx, "sh", "-c", command).Output()
	return strings.TrimSpace(string(b)), err != nil
}
