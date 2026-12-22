package pi

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/transport"
)

const approvalTitle = "agents-approval:" // see approve.ts

type usage struct {
	Input, Output, CacheRead, CacheWrite int
	Cost                                 struct{ Total float64 }
}

type content struct {
	Type, Text string
}

// record is a line Pi writes: a response, an event or an extension's request.
type record struct {
	Type    string
	ID      string
	Command string
	Success bool
	Error   string
	Data    json.RawMessage

	Method, Title, Placeholder string // extension_ui_request

	Message struct {
		Role         string
		Content      json.RawMessage
		Model        string
		StopReason   string
		ErrorMessage string
		Usage        usage
	}
	ToolCallID string
	ToolName   string
	Args       json.RawMessage
	Result     json.RawMessage
	IsError    bool
	Aborted    bool
}

// dialog is an extension's request that waits for an answer. Approval is nil
// when the request is not this package's.
type dialog struct {
	id       string
	seq      int64
	raw      json.RawMessage
	approval *agent.Approval
	answered bool // Approve took it
}

// turn is what is known of the current one, for its TurnResult.
type turn struct {
	users  int
	result agent.TurnResult
	err    string
}

// apply updates the session from one journal line and returns the events it
// stands for. Callers hold s.mu.
func (s *Session) apply(r *run, l transport.Line) []agent.Event {
	switch {
	case l.Partial || l.Meta:
		return nil
	case l.Done:
		if id := r.inputs[l.Ref]; id != "" && l.Failed {
			delete(r.pending, id) // never reached the agent
		}
		delete(r.inputs, l.Ref)
		return nil
	case l.In:
		return s.applyInput(r, l)
	}
	var rec record
	if json.Unmarshal(l.Text, &rec) != nil {
		return nil
	}
	event := func(k agent.EventKind) agent.Event {
		return agent.Event{Kind: k, Raw: slices.Clone(l.Text)}
	}
	one := func(e agent.Event) []agent.Event { return []agent.Event{e} }
	switch rec.Type {
	case "response":
		return s.applyResponse(r, rec, event)
	case "agent_start":
		r.running, r.starting = true, false
	case "message_end":
		return s.applyMessage(r, rec, event)
	case "tool_execution_start":
		e := event(agent.EventToolUse)
		e.Tool = &agent.ToolCall{ID: rec.ToolCallID, Name: toolName(rec.ToolName), Input: rec.Args}
		return one(e)
	case "tool_execution_end":
		var res struct{ Content json.RawMessage }
		_ = json.Unmarshal(rec.Result, &res)
		e := event(agent.EventToolResult)
		e.Tool = &agent.ToolCall{ID: rec.ToolCallID, Name: toolName(rec.ToolName), Output: strings.Join(texts(res.Content), "\n"), IsError: rec.IsError}
		return one(e)
	case "agent_settled":
		return one(s.endTurn(r, rec, l.Seq, event(agent.EventTurnEnd)))
	case "extension_ui_request":
		return s.applyRequest(r, rec, l.Seq, event)
	case "compaction_start":
		r.compacting = true
		return one(event(agent.EventOther))
	case "compaction_end":
		r.compacting = false
		var res struct{ Usage usage }
		_ = json.Unmarshal(rec.Result, &res)
		r.turn.add(res.Usage)
		return one(event(agent.EventOther))
	case "auto_retry_start", "auto_retry_end", "extension_error":
		return one(event(agent.EventOther))
	}
	return nil
}

// applyInput: a line a host wrote, this one or an earlier one.
func (s *Session) applyInput(r *run, l transport.Line) []agent.Event {
	var c command
	if json.Unmarshal(l.Text, &c) != nil {
		return nil
	}
	switch c.Type {
	case "prompt":
		r.pending[c.ID] = true
		r.inputs[l.Seq] = c.ID
		return []agent.Event{{Kind: agent.EventSent, Text: describe(c.Message, len(c.Images)), Steer: r.running}}
	case "abort":
		r.aborting = c.ID
	case "extension_ui_response":
		d := r.dialog(c.ID)
		if d == nil {
			return nil
		}
		r.dialogs = slices.DeleteFunc(r.dialogs, func(o *dialog) bool { return o == d })
		if d.approval == nil {
			return nil
		}
		a := *d.approval
		a.Outcome = "cancelled"
		if !c.Cancelled {
			var dec agent.Decision
			_ = json.Unmarshal([]byte(c.Value), &dec)
			a.Outcome, a.Message = "deny", dec.Message
			if dec.Allow {
				a.Outcome = "allow"
			}
		}
		return []agent.Event{{Kind: agent.EventApprovalDone, Approval: &a}}
	}
	return nil
}

func (s *Session) applyResponse(r *run, rec record, event func(agent.EventKind) agent.Event) []agent.Event {
	var out []agent.Event
	switch rec.Command {
	case "prompt":
		var d struct{ Disposition string }
		_ = json.Unmarshal(rec.Data, &d)
		if r.pending[rec.ID] && rec.Success && d.Disposition == "started" {
			r.starting = true
		}
		if !rec.Success {
			e := event(agent.EventOther)
			e.Err = "message refused: " + rec.Error
			out = append(out, e)
		}
	case "abort":
		if rec.ID == r.aborting {
			r.aborting = ""
		}
	}
	delete(r.pending, rec.ID)
	r.answered(rec.ID, response{rec.Success, rec.Error, rec.Data})
	return out
}

func (s *Session) applyMessage(r *run, rec record, event func(agent.EventKind) agent.Event) []agent.Event {
	m := rec.Message
	switch m.Role {
	case "user":
		s.existing = true
		e := event(agent.EventAccepted)
		t := texts(m.Content)
		e.Text, e.Steer = describe(strings.Join(t, "\n"), countImages(m.Content)), r.turn.users > 0
		r.turn.users++
		return []agent.Event{e}
	case "assistant":
		r.turn.add(m.Usage)
		r.turn.result.Model, r.turn.result.Text = m.Model, ""
		// A later message of the run (a retry that worked) clears the error.
		r.turn.err, r.turn.result.IsError = m.ErrorMessage, m.StopReason == "error" || m.StopReason == "aborted"
		var out []agent.Event
		for _, t := range texts(m.Content) {
			if strings.TrimSpace(t) == "" {
				continue
			}
			e := event(agent.EventText)
			e.Text = t
			r.turn.result.Text = t
			out = append(out, e)
		}
		return out
	}
	return nil
}

func (s *Session) endTurn(r *run, rec record, seq int64, e agent.Event) agent.Event {
	res := r.turn.result
	res.IsError = res.IsError || rec.Aborted
	e.Turn, e.Err = &res, r.turn.err
	r.running, r.turn = false, turn{}
	if seq > s.counted[r.keeper] {
		s.counted[r.keeper] = seq
		s.spent += res.CostUSD
	}
	return e
}

func (s *Session) applyRequest(r *run, rec record, seq int64, event func(agent.EventKind) agent.Event) []agent.Event {
	e := event(agent.EventOther)
	switch rec.Method {
	case "select", "confirm", "input", "editor":
	default:
		return []agent.Event{e} // shown, not answered
	}
	d := &dialog{id: rec.ID, seq: seq, raw: e.Raw}
	if call, ours := strings.CutPrefix(rec.Title, approvalTitle); ours && rec.Method == "input" {
		var q struct {
			Tool  string
			Input json.RawMessage
		}
		_ = json.Unmarshal([]byte(rec.Placeholder), &q)
		d.approval = &agent.Approval{ID: rec.ID, Tool: toolName(q.Tool), Description: "tool call " + call, Input: q.Input}
		a := *d.approval
		e.Kind, e.Approval = agent.EventApproval, &a
	}
	r.dialogs = append(r.dialogs, d)
	return []agent.Event{e}
}

func (t *turn) add(u usage) {
	t.result.CostUSD += u.Cost.Total
	t.result.InputTokens += u.Input
	t.result.OutputTokens += u.Output
	t.result.CacheReadTokens += u.CacheRead
	t.result.CacheWriteTokens += u.CacheWrite
}

// texts are the text blocks of a message's content, which is a string or a
// list of blocks.
func texts(raw json.RawMessage) []string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []string{s}
	}
	var blocks []content
	_ = json.Unmarshal(raw, &blocks)
	var out []string
	for _, b := range blocks {
		if b.Type == "text" {
			out = append(out, b.Text)
		}
	}
	return out
}

func countImages(raw json.RawMessage) int {
	var blocks []content
	_ = json.Unmarshal(raw, &blocks)
	n := 0
	for _, b := range blocks {
		if b.Type == "image" {
			n++
		}
	}
	return n
}

// describe is a message as the event log shows it.
func describe(text string, images int) string {
	parts := make([]string, 0, images+1)
	if text != "" {
		parts = append(parts, text)
	}
	for range images {
		parts = append(parts, "[image]")
	}
	return strings.Join(parts, "\n")
}

// toolName gives Pi's built-in tools the names a host knows.
func toolName(name string) string {
	switch name {
	case "bash":
		return "Bash"
	case "read":
		return "Read"
	case "edit":
		return "Edit"
	case "write":
		return "Write"
	}
	return name
}
