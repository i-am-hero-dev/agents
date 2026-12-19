package sessions

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// slugUnsafe is what the CLI turns into "-" when it names a project folder
// (the same rule as transport.ProjectSlug).
var slugUnsafe = regexp.MustCompile(`[^A-Za-z0-9-]`)

// Message is one entry of a session's chat history, as a chat UI shows it.
type Message struct {
	// Role is "user", "assistant", or "tool" (tool output; only with
	// HistoryOptions.ToolOutput).
	Role string
	// ID is the transcript line uuid of the message's first line.
	ID   string
	Time time.Time
	// Text is what the person typed or the agent wrote, blocks joined by a
	// blank line. Harness-injected text (system reminders, command wrappers)
	// and thinking are left out.
	Text string
	// ToolCalls are the assistant's tool_use blocks, in order.
	ToolCalls []ToolCall
	// ToolResults is set on Role "tool".
	ToolResults []ToolResult
}

// ToolCall is one tool_use block.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult is one tool_result block.
type ToolResult struct {
	ToolUseID string
	IsError   bool
	Output    string // text of the result; images and other blocks dropped
}

// HistoryOptions tunes History.
type HistoryOptions struct {
	// ToolOutput adds tool results as Role "tool" messages. Off by default:
	// tool output can be large and is rarely shown in a chat.
	ToolOutput bool
	// Sidechains keeps lines of subagents (isSidechain), which are skipped by
	// default.
	Sidechains bool
}

// TranscriptPath is where the CLI keeps session id of workDir:
// <root>/<slug>/<id>.jsonl, root "" meaning ~/.claude/projects. Like the CLI,
// it names the folder after the real path of workDir (symlinks resolved).
func TranscriptPath(root, workDir, id string) (string, error) {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return "", fmt.Errorf("sessions: bad session id %q", id)
	}
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".claude", "projects")
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return filepath.Join(root, slugUnsafe.ReplaceAllString(abs, "-"), id+".jsonl"), nil
}

// History reads a transcript file and returns its conversation in order:
// user prompts, assistant replies with their tool calls (and, if asked, tool
// output). An assistant reply the CLI wrote as several lines (one per content
// block) is one Message. A half-written last line is skipped.
func History(path string, opt HistoryOptions) ([]Message, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ReadHistory(f, opt)
}

// ReadHistory is History over any reader of transcript lines.
func ReadHistory(r io.Reader, opt HistoryOptions) ([]Message, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), maxLine)
	var out []Message
	lastAssistantID := ""
	for sc.Scan() {
		m, msgID, ok := historyLine(sc.Bytes(), opt)
		if !ok {
			continue
		}
		if m.Role == "assistant" && msgID != "" && msgID == lastAssistantID && len(out) > 0 {
			prev := &out[len(out)-1]
			prev.Text = joinText(prev.Text, m.Text)
			prev.ToolCalls = append(prev.ToolCalls, m.ToolCalls...)
			continue
		}
		lastAssistantID = ""
		if m.Role == "assistant" {
			lastAssistantID = msgID
		}
		out = append(out, m)
	}
	// A reply whose every line was thinking says nothing; drop it. (It was
	// kept until now so that its first line gives the reply its ID and time.)
	kept := out[:0]
	for _, m := range out {
		if m.Text != "" || len(m.ToolCalls) > 0 || len(m.ToolResults) > 0 {
			kept = append(kept, m)
		}
	}
	return kept, sc.Err()
}

// maxLine caps one transcript line (a big tool result can be megabytes).
const maxLine = 64 << 20

type historyRaw struct {
	Type        string `json:"type"`
	UUID        string `json:"uuid"`
	Timestamp   string `json:"timestamp"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	Message     *struct {
		ID      string          `json:"id"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type historyBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// historyLine turns one transcript line into a Message (ok=false: not part of
// the conversation). msgID is the API message id, which ties together the
// lines of one assistant reply.
func historyLine(b []byte, opt HistoryOptions) (m Message, msgID string, ok bool) {
	var r historyRaw
	if json.Unmarshal(b, &r) != nil || r.Message == nil || r.IsMeta {
		return m, "", false
	}
	if r.Type != "user" && r.Type != "assistant" {
		return m, "", false
	}
	if r.IsSidechain && !opt.Sidechains {
		return m, "", false
	}
	m = Message{Role: r.Type, ID: r.UUID}
	if t, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil {
		m.Time = t
	}
	var s string
	if json.Unmarshal(r.Message.Content, &s) == nil {
		m.Text = spoken(s)
		return m, r.Message.ID, true
	}
	var blocks []historyBlock
	if json.Unmarshal(r.Message.Content, &blocks) != nil {
		return m, "", false
	}
	for _, hb := range blocks {
		switch hb.Type {
		case "text":
			m.Text = joinText(m.Text, spoken(hb.Text))
		case "tool_use":
			m.ToolCalls = append(m.ToolCalls, ToolCall{ID: hb.ID, Name: hb.Name, Input: hb.Input})
		case "tool_result":
			if opt.ToolOutput {
				m.ToolResults = append(m.ToolResults, ToolResult{ToolUseID: hb.ToolUseID, IsError: hb.IsError, Output: resultText(hb.Content)})
			}
		}
	}
	if len(m.ToolResults) > 0 {
		m.Role = "tool"
	} else if r.Type == "user" && m.Text == "" {
		return m, "", false // a tool_result line without ToolOutput
	}
	return m, r.Message.ID, true
}

// resultText is the text of a tool_result's content: a string, or the text
// blocks of an array.
func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []historyBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var out string
	for _, b := range blocks {
		if b.Type == "text" {
			out = joinText(out, b.Text)
		}
	}
	return out
}

func joinText(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n\n" + b
}
