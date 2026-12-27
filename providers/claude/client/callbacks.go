package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// defaultCallbackTimeout bounds how long a user permission/hook callback may run
// before the SDK gives up and lets the agent's turn proceed.
const defaultCallbackTimeout = 60 * time.Second

// NoTimeout, as Config.CallbackTimeout or Config.ApprovalTimeout, lets a
// callback run until it returns, the CLI withdraws the request, or the
// session ends.
const NoTimeout time.Duration = -1

// What the CLI does with the answer to a can_use_tool request (verified on CLI
// 2.1.352):
//
//   - It waits for the answer as long as it takes (a 100 s wait was answered
//     and the tool ran); the only limit is the SDK's.
//   - A control_response error is not fatal: the CLI turns it into an error
//     tool_result ("Tool permission request failed: Error: <message>"), does
//     not run the tool, and the turn goes on. The SDK sends errors only for
//     protocol faults; a timed-out approval is answered with a plain deny.
//   - When the turn is interrupted while an approval is pending, the CLI sends
//     control_cancel_request with that request_id, rejects the tool itself and
//     ends the turn. The SDK then cancels the callback's context and writes no
//     answer.

// This file implements the *incoming* half of the control protocol: requests
// the CLI sends TO the SDK while a turn is running — tool-permission decisions
// (can_use_tool) and hook callbacks (PreToolUse/PostToolUse/…). The exact wire
// shapes were taken from the Python SDK (_internal/query.py) and verified
// against the real binary (CLI 2.1.196): the #469 "CLI doesn't emit
// can_use_tool" bug is fixed in this version.

// PermissionContext carries the metadata the CLI attaches to a permission
// request, beyond the tool name and input.
type PermissionContext struct {
	RequestID   string            // the control request's id (PermissionEvent.RequestID)
	ToolUseID   string            // the tool_use id this decision applies to
	DisplayName string            // human-readable tool name
	Description string            // short description of the call
	Suggestions []json.RawMessage // raw permission_suggestions (e.g. setMode)
	// AgentID names the sub-agent that wants the tool; empty for the main
	// agent (verified on CLI 2.1.352). See claudecli.TaskEvent.
	AgentID string
}

// PermissionResult is what a CanUseToolFunc returns. Build it with Allow,
// AllowWithInput, or Deny.
type PermissionResult struct {
	behavior     string          // "allow" | "deny"
	updatedInput json.RawMessage // allow: replacement args (nil = keep original)
	message      string          // deny: reason shown to the model
	interrupt    bool            // deny: also interrupt the turn
}

// Allow permits the tool call with its original input.
func Allow() PermissionResult { return PermissionResult{behavior: "allow"} }

// AllowWithInput permits the call but replaces the tool arguments.
func AllowWithInput(updated json.RawMessage) PermissionResult {
	return PermissionResult{behavior: "allow", updatedInput: updated}
}

// Deny blocks the tool call; message is surfaced to the model.
func Deny(message string) PermissionResult {
	return PermissionResult{behavior: "deny", message: message}
}

// DenyAndInterrupt blocks the call and interrupts the current turn.
func DenyAndInterrupt(message string) PermissionResult {
	return PermissionResult{behavior: "deny", message: message, interrupt: true}
}

// toResponseData renders the result into the control_response payload the CLI
// expects, defaulting updatedInput to the original input on allow.
func (p PermissionResult) toResponseData(originalInput json.RawMessage) map[string]any {
	if p.behavior == "deny" {
		d := map[string]any{"behavior": "deny", "message": p.message}
		if p.interrupt {
			d["interrupt"] = true
		}
		return d
	}
	in := p.updatedInput
	if len(in) == 0 {
		in = originalInput
	}
	return map[string]any{"behavior": "allow", "updatedInput": json.RawMessage(in)}
}

// CanUseToolFunc decides whether a tool call may proceed. It runs inline while
// the agent's turn is paused waiting for the decision, so it should return
// promptly. Returning an error denies the call with the error text.
type CanUseToolFunc func(ctx context.Context, toolName string, input json.RawMessage, pctx PermissionContext) (PermissionResult, error)

// HookCallback handles a single hook event. input is the event-specific JSON
// payload (e.g. the tool name and args for PreToolUse); toolUseID may be empty.
// The returned JSON becomes the hook's control_response payload — e.g.
// {"decision":"block","reason":"…"} or {"hookSpecificOutput":{…}}. Returning
// nil means "no opinion"; returning an error fails the hook.
type HookCallback func(ctx context.Context, input json.RawMessage, toolUseID string) (json.RawMessage, error)

// HookMatcher binds callbacks to a tool/event matcher (e.g. matcher "Bash" for
// the "PreToolUse" event). An empty Matcher matches all.
type HookMatcher struct {
	Matcher   string
	Callbacks []HookCallback
}

// incomingControlRequest is a control_request the CLI sends to the SDK.
type incomingControlRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype     string            `json:"subtype"`
		ToolName    string            `json:"tool_name,omitempty"`
		DisplayName string            `json:"display_name,omitempty"`
		Description string            `json:"description,omitempty"`
		Input       json.RawMessage   `json:"input,omitempty"`
		ToolUseID   string            `json:"tool_use_id,omitempty"`
		Suggestions []json.RawMessage `json:"permission_suggestions,omitempty"`
		CallbackID  string            `json:"callback_id,omitempty"`
		AgentID     string            `json:"agent_id,omitempty"`
	} `json:"request"`
}

// PermissionEvent describes a tool-permission request on the event stream
// (EventPermission when the CLI asks, EventPermissionDone when it is settled).
// A host uses the pair to show a pending approval and take it away again.
type PermissionEvent struct {
	RequestID   string
	ToolName    string
	ToolUseID   string
	AgentID     string // the sub-agent asking; empty for the main agent
	Description string
	Input       json.RawMessage
	// Outcome is set on EventPermissionDone: "allow", "deny", "timeout" (no
	// answer within ApprovalTimeout, denied), "cancelled" (the CLI withdrew
	// the request, e.g. on Interrupt) or "error".
	Outcome string
	Message string // deny message or error text
}

// handleControlCancel cancels the callback still running for a request the
// CLI no longer waits for (it sends control_cancel_request on interrupt).
func (c *Client) handleControlCancel(line []byte) {
	var req struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(line, &req) != nil {
		return
	}
	c.inflightMu.Lock()
	r := c.inflight[req.RequestID]
	c.inflightMu.Unlock()
	if r != nil {
		r.cancel(errWithdrawn)
	}
}

// inflightReq is the context of one incoming control request while it is
// being answered.
type inflightReq struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// track registers a control request so a control_cancel_request for it can
// cancel its callback. The read loop calls it before handing the request to a
// goroutine, so a cancel that follows at once is never missed. The returned
// func unregisters it.
func (c *Client) track(id string) (*inflightReq, func()) {
	base := c.baseCtx
	if base == nil {
		base = context.Background()
	}
	c.inflightMu.Lock()
	defer c.inflightMu.Unlock()
	if r := c.inflight[id]; r != nil {
		return r, func() {}
	}
	ctx, cancel := context.WithCancelCause(base)
	r := &inflightReq{ctx, cancel}
	if c.inflight == nil {
		c.inflight = map[string]*inflightReq{}
	}
	c.inflight[id] = r
	return r, func() {
		cancel(nil)
		c.inflightMu.Lock()
		delete(c.inflight, id)
		c.inflightMu.Unlock()
	}
}

// startControl registers an incoming control_request and answers it on its own
// goroutine, so a slow callback does not stall stdout.
func (c *Client) startControl(line []byte) { c.startControlAt(line, 0, true) }

// startControlAt is startControl for a line with a journal seq; show=false
// keeps EventPermission back (a host before this one already showed it).
func (c *Client) startControlAt(line []byte, seq int64, show bool) {
	var probe struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(line, &probe)
	_, done := c.track(probe.RequestID)
	go func() {
		defer done()
		c.handleControl(line, seq, show)
	}()
}

// permissionEventOf is the EventPermission payload of a can_use_tool request.
func permissionEventOf(req incomingControlRequest) (PermissionEvent, bool) {
	if req.Request.Subtype != "can_use_tool" {
		return PermissionEvent{}, false
	}
	return PermissionEvent{
		RequestID: req.RequestID, ToolName: req.Request.ToolName, ToolUseID: req.Request.ToolUseID,
		AgentID: req.Request.AgentID, Description: req.Request.Description, Input: req.Request.Input,
	}, true
}

// errWithdrawn is the cancel cause of a callback whose request the CLI withdrew.
var errWithdrawn = errStr2("the CLI withdrew the request")

// errSessionEnded is the result of a callback that had no answer yet when the
// session ended.
var errSessionEnded = errStr2("session ended while the callback ran")

// handleControlRequest dispatches an incoming control_request to the configured
// permission or hook callback and writes the control_response. Unknown or
// unhandled subtypes get an error response so the CLI does not hang.
func (c *Client) handleControlRequest(line []byte) { c.handleControl(line, 0, true) }

func (c *Client) handleControl(line []byte, seq int64, show bool) {
	var req incomingControlRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return
	}

	if req.Request.Subtype == "hook_callback" && req.Request.CallbackID == goalHookID && c.cfg.goal != nil {
		c.answerGoalHook(req.RequestID, req.Request.Input)
		return
	}
	pe, isPerm := permissionEventOf(req)
	if isPerm {
		if show && !c.kept {
			c.emitPermission(EventPermission, pe, seq)
		}
	}

	data, err := c.dispatchControl(req)
	if errors.Is(err, errSessionEnded) && c.detaching.Load() {
		return // the agent lives on and waits: a later client gets the request again
	}
	note := ""
	if _, ok := data[timedOutKey]; ok {
		note = noteTimeout
	}
	if isPerm {
		switch {
		case errors.Is(err, errWithdrawn):
			pe.Outcome = "cancelled"
		case err != nil:
			pe.Outcome, pe.Message = "error", err.Error()
		default:
			pe.Outcome, _ = data["behavior"].(string)
			pe.Message, _ = data["message"].(string)
			if _, ok := data[timedOutKey]; ok {
				pe.Outcome = "timeout"
				delete(data, timedOutKey)
			}
		}
		if !c.kept { // a kept process's answer is published from the journal
			c.emitPermission(EventPermissionDone, pe, 0)
		}
	}
	if errors.Is(err, errWithdrawn) {
		return // nobody waits for an answer any more
	}
	if err != nil {
		c.writeControlError(req.RequestID, err.Error())
		return
	}
	delete(data, timedOutKey)
	c.writeControlSuccessNote(req.RequestID, data, note)
}

// noteTimeout is journaled with a kept process's timeout deny, so a replay
// reports the outcome "timeout" as the live event does.
const noteTimeout = "approval-timeout"

func (c *Client) dispatchControl(req incomingControlRequest) (map[string]any, error) {
	switch req.Request.Subtype {
	case "can_use_tool":
		if req.Request.ToolName == askUserToolName && c.cfg.OnAskUser != nil {
			return c.runApproval(req, func(ctx context.Context) (map[string]any, error) {
				return c.answerAskUser(ctx, req.Request.Input), nil
			})
		}
		if c.cfg.CanUseTool == nil {
			if c.cfg.OnAskUser != nil {
				if c.cfg.denyOtherTools {
					return Deny(`tool "` + req.Request.ToolName + `" denied: OnAskUser only answers AskUserQuestion; set Config.CanUseTool to approve other tools, or set PermissionMode to bypassPermissions (or SkipPermissions) to allow them`).toResponseData(req.Request.Input), nil
				}
				return Allow().toResponseData(req.Request.Input), nil
			}
			return nil, errNoPermissionCallback
		}
		return c.runApproval(req, func(ctx context.Context) (data map[string]any, _ error) {
			defer func() {
				if p := recover(); p != nil {
					data = Deny(fmt.Sprintf("permission callback panicked: %v", p)).toResponseData(req.Request.Input)
				}
			}()
			res, err := c.cfg.CanUseTool(ctx, req.Request.ToolName, req.Request.Input, PermissionContext{
				RequestID:   req.RequestID,
				ToolUseID:   req.Request.ToolUseID,
				DisplayName: req.Request.DisplayName,
				Description: req.Request.Description,
				Suggestions: req.Request.Suggestions,
				AgentID:     req.Request.AgentID,
			})
			if err != nil {
				return nil, err
			}
			return res.toResponseData(req.Request.Input), nil
		})

	case "hook_callback":
		c.pendingMu.Lock()
		cb := c.hookCallbacks[req.Request.CallbackID]
		c.pendingMu.Unlock()
		if cb == nil {
			return nil, errNoHookCallback
		}
		return c.runCallback(req.RequestID, c.cfg.CallbackTimeout, func(ctx context.Context) (map[string]any, error) {
			out, err := cb(ctx, req.Request.Input, req.Request.ToolUseID)
			if err != nil {
				return nil, err
			}
			return rawToMap(out), nil
		})

	default:
		return nil, errUnsupportedControl
	}
}

// timedOutKey marks an approval answer as the timeout deny, for the event.
const timedOutKey = "\x00timedOut"

// runApproval runs a CanUseTool / OnAskUser callback under ApprovalTimeout.
// When the time runs out the call is denied with ApprovalTimeoutMessage: an
// approval never lets a tool through by default.
func (c *Client) runApproval(req incomingControlRequest, fn func(context.Context) (map[string]any, error)) (map[string]any, error) {
	d := c.cfg.ApprovalTimeout
	if d == 0 {
		d = c.cfg.CallbackTimeout
	}
	data, err := c.runCallback(req.RequestID, d, fn)
	var te *timeoutError
	if errors.As(err, &te) {
		msg := c.cfg.ApprovalTimeoutMessage
		if msg == "" {
			msg = fmt.Sprintf("no answer to the permission request within %v; the tool call was denied", te.d)
		}
		data = Deny(msg).toResponseData(req.Request.Input)
		data[timedOutKey] = true
		return data, nil
	}
	return data, err
}

type timeoutError struct{ d time.Duration }

func (e *timeoutError) Error() string { return fmt.Sprintf("callback timed out after %v", e.d) }

// runCallback runs a user permission/hook callback, bounded by d (0 = the
// default 60s, NoTimeout = no bound), so a hung callback can't stall the
// agent's turn forever. On timeout it returns a *timeoutError; the callback's
// context is cancelled and its goroutine abandoned. The callback's context is
// also cancelled when the CLI withdraws the request (errWithdrawn) or the
// session ends.
func (c *Client) runCallback(id string, d time.Duration, fn func(context.Context) (map[string]any, error)) (map[string]any, error) {
	if d == 0 {
		d = defaultCallbackTimeout
	}
	r, done := c.track(id)
	defer done()
	ctx, cancel := r.ctx, r.cancel
	var timeout <-chan time.Time
	if d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		timeout = t.C
	}

	type result struct {
		data map[string]any
		err  error
		late bool // returned after ctx ended, so it may only say that
	}
	ch := make(chan result, 1)
	go func() {
		// A panicking user callback must not take the host process down, nor
		// leave the CLI waiting for a reply.
		defer func() {
			if p := recover(); p != nil {
				ch <- result{nil, fmt.Errorf("callback panicked: %v", p), ctx.Err() != nil}
			}
		}()
		data, err := fn(ctx)
		ch <- result{data, err, ctx.Err() != nil}
	}()

	ended := func() error {
		if errors.Is(context.Cause(ctx), errWithdrawn) {
			return errWithdrawn
		}
		return errSessionEnded
	}
	select {
	case <-timeout:
		cancel(&timeoutError{d})
		return nil, &timeoutError{d}
	case <-ctx.Done():
		select {
		case r := <-ch: // answered just before the end
			if !r.late && !errors.Is(ended(), errWithdrawn) {
				return r.data, r.err
			}
		default:
		}
		return nil, ended()
	case r := <-ch:
		if r.late {
			return nil, ended()
		}
		return r.data, r.err
	}
}

// rawToMap turns a JSON object (a hook's raw output) into a map for embedding in
// the response. A nil/empty payload becomes an empty object ("no opinion").
func rawToMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return map[string]any{}
	}
	return m
}

var (
	errNoPermissionCallback = errStr2("can_use_tool received but no CanUseTool callback configured")
	errNoHookCallback       = errStr2("hook_callback received for unknown callback id")
	errUnsupportedControl   = errStr2("unsupported control request subtype")
)

type errStr2 string

func (e errStr2) Error() string { return string(e) }
