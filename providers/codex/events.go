package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/i-am-hero-dev/agents/agent"
)

type turn struct {
	ID     string
	Status string
	Error  *struct{ Message string }
}

type approval struct {
	id       json.RawMessage
	value    agent.Approval
	outcome  string
	writing  bool
	resolved bool
}

func convertParts(parts []agent.Part) ([]map[string]any, string, error) {
	var text strings.Builder
	input := make([]map[string]any, 0, len(parts))
	if len(parts) == 0 {
		return nil, "", &agent.InputError{Part: -1, Reason: "empty message"}
	}
	for i, p := range parts {
		switch {
		case p.Text != "" && p.Image == nil && p.File == "":
			text.WriteString(p.Text)
			input = append(input, map[string]any{"type": "text", "text": p.Text, "text_elements": []any{}})
		case p.Image != nil && p.Text == "" && p.File == "":
			mime := http.DetectContentType(p.Image.Data)
			if (mime != "image/jpeg" && mime != "image/png" && mime != "image/webp" && mime != "image/gif") ||
				(p.Image.MediaType != "" && p.Image.MediaType != mime) || len(p.Image.Data) > 5<<20 {
				return nil, "", &agent.InputError{Part: i, Reason: "unsupported image type or size"}
			}
			input = append(input, map[string]any{"type": "image", "url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(p.Image.Data)})
		default:
			return nil, "", &agent.InputError{Part: i, Reason: "expected text or image"}
		}
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil, "", err
	}
	if len(encoded) > maxMessage/2 {
		return nil, "", &agent.InputError{Part: -1, Reason: "message too large"}
	}
	return input, text.String(), nil
}

func (s *Session) handle(msg message, raw json.RawMessage) {
	var p struct {
		ThreadID  string
		TurnID    string
		ItemID    string
		Delta     string
		Turn      turn
		RequestID json.RawMessage
		Reason    string
		Item      struct {
			ID               string
			Type             string
			Text             string
			Status           string
			AggregatedOutput string
		}
	}
	if json.Unmarshal(msg.Params, &p) != nil || p.ThreadID == "" {
		return
	}
	s.mu.Lock()
	c := s.rpc
	// The log may have stopped while this message waited for the lock.
	if c == nil || s.state == agent.StateIdle || p.ThreadID != s.threadID || s.log.Err() != nil {
		s.mu.Unlock()
		return
	}
	e := agent.Event{Kind: agent.EventOther, Raw: raw}
	if len(msg.ID) > 0 && msg.Method != "item/commandExecution/requestApproval" && msg.Method != "item/fileChange/requestApproval" {
		s.log.Append(e)
		lost := s.log.Err() != nil
		s.mu.Unlock()
		if lost {
			return // no answer to what nobody can see
		}
		// Fail unsupported interactive requests promptly without granting anything.
		if err := c.write(context.Background(), map[string]any{"id": msg.ID, "error": map[string]any{"code": -32601, "message": "unsupported server request"}}); err != nil {
			_ = c.s.Close()
		}
		return
	}
	defer s.mu.Unlock()
	switch msg.Method {
	case "turn/started":
		if s.turnID != p.Turn.ID {
			s.turnText = ""
			clear(s.textItems)
		}
		s.state, s.turnID = agent.StateBusy, p.Turn.ID
	case "turn/completed":
		if s.turnID != "" && p.Turn.ID != s.turnID {
			return
		}
		s.turnID, s.state = "", agent.StateLive
		for len(s.approvalOrder) > 0 {
			s.finishApproval(s.approvalOrder[0])
		}
		e.Kind, e.Turn = agent.EventTurnEnd, &agent.TurnResult{IsError: p.Turn.Status != "completed", Text: s.turnText}
		s.turnText = ""
		clear(s.textItems)
		if p.Turn.Error != nil {
			e.Err = p.Turn.Error.Message
		}
	case "item/agentMessage/delta":
		s.textItems[p.ItemID] = true
		e.Kind, e.Text = agent.EventText, p.Delta
	case "item/started", "item/completed":
		switch p.Item.Type {
		case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "webSearch":
			e.Kind = agent.EventToolUse
			e.Tool = &agent.ToolCall{ID: p.Item.ID, Name: toolName(p.Item.Type), Input: msg.Params}
			if msg.Method == "item/completed" {
				e.Kind = agent.EventToolResult
				e.Tool.Output = p.Item.AggregatedOutput
				e.Tool.IsError = p.Item.Status == "failed" || p.Item.Status == "declined"
			}
		case "agentMessage":
			if msg.Method == "item/completed" {
				s.turnText = p.Item.Text
				if !s.textItems[p.Item.ID] && p.Item.Text != "" {
					e.Kind, e.Text = agent.EventText, p.Item.Text
				}
			}
			// A reattachment snapshot can contain text preceding the gap.
			if msg.Method == "item/started" && p.Item.Text != "" {
				s.textItems[p.Item.ID] = true
				e.Kind, e.Text = agent.EventText, p.Item.Text
			}
		}
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		id := string(msg.ID)
		if id == "" || id == "null" || s.pending[id] != nil {
			return
		}
		kind := "commandExecution"
		if msg.Method == "item/fileChange/requestApproval" {
			kind = "fileChange"
		}
		a := agent.Approval{ID: id, Tool: toolName(kind), Description: p.Reason, Input: msg.Params}
		s.pending[id] = &approval{id: msg.ID, value: a}
		s.approvalOrder = append(s.approvalOrder, id)
		e.Kind, e.Approval = agent.EventApproval, &a
	case "serverRequest/resolved":
		id := string(p.RequestID)
		if a := s.pending[id]; a != nil && a.writing {
			// The receipt can reach the reader before the writer returns.
			a.resolved = true
		} else {
			s.finishApproval(id)
		}
		return
	}
	s.log.Append(e)
}

func toolName(kind string) string {
	switch kind {
	case "commandExecution":
		return "Bash"
	case "fileChange":
		return "Edit"
	default:
		return kind
	}
}

// finishApproval is called with the session lock held.
func (s *Session) finishApproval(id string) {
	a := s.pending[id]
	if a == nil {
		return
	}
	delete(s.pending, id)
	if i := slices.Index(s.approvalOrder, id); i >= 0 {
		s.approvalOrder = slices.Delete(s.approvalOrder, i, i+1)
	}
	result := a.value
	result.Outcome = a.outcome
	if result.Outcome == "" {
		result.Outcome = "cancelled"
	}
	s.log.Append(agent.Event{Kind: agent.EventApprovalDone, Approval: &result})
}

func (s *Session) Pending() []agent.Approval {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pending []agent.Approval
	for _, id := range s.approvalOrder {
		if a := s.pending[id]; a.outcome == "" {
			value := a.value
			value.Input = slices.Clone(value.Input)
			pending = append(pending, value)
		}
	}
	return pending
}

func (s *Session) Approve(ctx context.Context, id string, d agent.Decision) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.mu.Lock()
	if err := s.log.Err(); err != nil && d.Allow {
		s.mu.Unlock()
		return err // nobody would see what the tool does
	}
	a, c := s.pending[id], s.rpc
	if a == nil || a.outcome != "" || c == nil {
		s.mu.Unlock()
		return agent.ErrUnknownApproval
	}
	if len(d.Input) != 0 {
		s.mu.Unlock()
		return errors.New("codex: approval cannot replace tool arguments")
	}
	requestID := a.id
	a.writing = true
	s.mu.Unlock()

	decision, outcome := "decline", "deny"
	if d.Allow {
		decision, outcome = "accept", "allow"
	}
	err := c.write(ctx, map[string]any{"id": requestID, "result": map[string]string{"decision": decision}})
	s.mu.Lock()
	if s.rpc == c && s.pending[id] == a {
		a.writing = false
		if err == nil {
			a.outcome = outcome
		}
		if a.resolved {
			c.gate.Lock()
			s.finishApproval(id)
			c.gate.Unlock()
		}
	}
	s.mu.Unlock()
	if err != nil && (s.config.Keep == nil || !errors.Is(err, errNotSent)) {
		_ = c.s.Close()
	}
	return err
}
