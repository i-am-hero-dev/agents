// Package fakeapi is a fake Anthropic Messages API for tests that run the
// real claude binary without a real model: claude is pointed at it with
// ANTHROPIC_BASE_URL, and the test scripts what "the model" answers. The CLI
// itself (sessions, resume, permissions, stream-json) is the real one; no
// request leaves the machine and nothing is billed.
package fakeapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

// Request is what the CLI sent, reduced to what a script needs.
type Request struct {
	Model    string
	Messages []Message
	Tools    []string // names of the tools offered to the model
	System   string   // system prompt text blocks joined by "\n"
}

// Message is one message of the request's conversation.
type Message struct {
	Role        string
	Text        string   // text blocks joined by "\n"
	ToolResults []string // tool_result contents, as text
	Images      []string // media types of image blocks
}

// Last is the last user message of the request (the new prompt, or the tool
// results). The CLI may put a "system" message after it.
func (r Request) Last() Message {
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i].Role == "user" {
			return r.Messages[i]
		}
	}
	return Message{}
}

// Has reports whether any message of the conversation contains s.
func (r Request) Has(s string) bool {
	for _, m := range r.Messages {
		if strings.Contains(m.Text, s) {
			return true
		}
		for _, tr := range m.ToolResults {
			if strings.Contains(tr, s) {
				return true
			}
		}
	}
	return false
}

// Reply is the model's answer: optional text, then an optional tool call.
type Reply struct {
	Text      string
	ToolName  string
	ToolInput map[string]any
}

// Text replies with text only.
func Text(s string) Reply { return Reply{Text: s} }

// Tool replies with one tool call.
func Tool(name string, input map[string]any) Reply { return Reply{ToolName: name, ToolInput: input} }

// Script decides the reply to one request.
type Script func(Request) Reply

// Server is a running fake API.
type Server struct {
	URL string

	mu       sync.Mutex
	requests []Request
}

// Requests returns the conversation requests received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Start runs a fake API for the test; script answers every /v1/messages call.
func Start(t testing.TB, script Script) *Server {
	t.Helper()
	s := &Server{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serve(w, r, script)
	}))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Env is the environment for a claude process that must talk only to this
// server: base URL and a dummy key, and a fresh HOME so that the CLI uses
// neither the developer's login nor their settings, plugins or MCP servers.
// home is that HOME (transcripts land in home/.claude/projects). Pass the
// result as client.Config.Env; later entries override the inherited ones.
func (s *Server) Env(home string) []string {
	env := []string{
		"HOME=" + home,
		"ANTHROPIC_BASE_URL=" + s.URL,
		"ANTHROPIC_API_KEY=sk-ant-fakeapi-not-a-key",
		"ANTHROPIC_AUTH_TOKEN=",
		"CLAUDE_CONFIG_DIR=",
		"CLAUDE_CODE_MAX_RETRIES=0",
		"CLAUDE_CODE_USE_BEDROCK=",
		"CLAUDE_CODE_USE_VERTEX=",
	}
	// Proxies and gateways inherited from the parent must not see this traffic.
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "ANTHROPIC_") && !strings.Contains(strings.Join(env, "\n"), k+"=") {
			env = append(env, k+"=")
		}
	}
	return env
}

type rawRequest struct {
	Model  string          `json:"model"`
	Stream bool            `json:"stream"`
	System json.RawMessage `json:"system"`
	Tools  []struct {
		Name string `json:"name"`
	} `json:"tools"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

type rawBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Content json.RawMessage `json:"content"`
	Source  struct {
		MediaType string `json:"media_type"`
	} `json:"source"`
}

func parse(body []byte) (Request, bool, error) {
	var rr rawRequest
	if err := json.Unmarshal(body, &rr); err != nil {
		return Request{}, false, err
	}
	req := Request{Model: rr.Model, System: contentText(rr.System)}
	for _, t := range rr.Tools {
		req.Tools = append(req.Tools, t.Name)
	}
	for _, m := range rr.Messages {
		msg := Message{Role: m.Role}
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			msg.Text = s
		} else {
			var blocks []rawBlock
			_ = json.Unmarshal(m.Content, &blocks)
			var texts []string
			for _, b := range blocks {
				switch b.Type {
				case "text":
					texts = append(texts, b.Text)
				case "tool_result":
					msg.ToolResults = append(msg.ToolResults, contentText(b.Content))
				case "image":
					msg.Images = append(msg.Images, b.Source.MediaType)
				}
			}
			msg.Text = strings.Join(texts, "\n")
		}
		req.Messages = append(req.Messages, msg)
	}
	return req, rr.Stream, nil
}

func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []rawBlock
	_ = json.Unmarshal(raw, &blocks)
	var out []string
	for _, b := range blocks {
		if b.Type == "text" {
			out = append(out, b.Text)
		}
	}
	return strings.Join(out, "\n")
}

var toolSeq struct {
	sync.Mutex
	n int
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, script Script) {
	if r.URL.Path == "/v1/messages/count_tokens" {
		_ = json.NewEncoder(w).Encode(map[string]any{"input_tokens": 10})
		return
	}
	if r.URL.Path != "/v1/messages" {
		w.WriteHeader(http.StatusOK) // health probes (HEAD /api/hello) and the like
		return
	}
	body, _ := io.ReadAll(r.Body)
	req, stream, err := parse(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	rep := script(req)

	var content []map[string]any
	if rep.Text != "" {
		content = append(content, map[string]any{"type": "text", "text": rep.Text})
	}
	stop := "end_turn"
	if rep.ToolName != "" {
		toolSeq.Lock()
		toolSeq.n++
		id := fmt.Sprintf("toolu_fake%04d", toolSeq.n)
		toolSeq.Unlock()
		in := rep.ToolInput
		if in == nil {
			in = map[string]any{}
		}
		content = append(content, map[string]any{"type": "tool_use", "id": id, "name": rep.ToolName, "input": in})
		stop = "tool_use"
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": "OK"})
	}
	usage := map[string]any{"input_tokens": 1, "output_tokens": 1}
	if !stream {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_fake", "type": "message", "role": "assistant",
			"model": req.Model, "content": content, "stop_reason": stop, "usage": usage})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	ev := func(name string, v map[string]any) {
		v["type"] = name
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
	}
	ev("message_start", map[string]any{"message": map[string]any{"id": "msg_fake", "type": "message", "role": "assistant",
		"model": req.Model, "content": []any{}, "stop_reason": nil, "usage": usage}})
	for i, c := range content {
		if c["type"] == "text" {
			ev("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "text", "text": ""}})
			ev("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "text_delta", "text": c["text"]}})
		} else {
			in, _ := json.Marshal(c["input"])
			ev("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "tool_use", "id": c["id"], "name": c["name"], "input": map[string]any{}}})
			ev("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(in)}})
		}
		ev("content_block_stop", map[string]any{"index": i})
	}
	ev("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop}, "usage": map[string]any{"output_tokens": 1}})
	ev("message_stop", map[string]any{})
}
