package keeper

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
)

// Tracker follows the agent's control protocol to know which requests the
// agent is waiting on. The keeper is provider-neutral; the Tracker is the
// one provider-specific part. Its methods are called under the keeper's
// lock, in journal order.
type Tracker interface {
	// Out sees one stdout line of the agent with its seq.
	Out(seq int64, line []byte)
	// In sees one line a controller wrote to the agent.
	In(line []byte)
	// Pending lists the requests nobody answered yet, oldest first.
	Pending() []Pending
}

// NewTracker returns the Tracker for a provider name: "claude" (stream-json
// control_request / control_response), "pi" (extension dialogs) or "" (tracks
// nothing).
func NewTracker(name string) (Tracker, bool) {
	switch name {
	case "claude":
		return &claudeTracker{}, true
	case "pi":
		return &piTracker{}, true
	case "":
		return nopTracker{}, true
	}
	return nil, false
}

type nopTracker struct{}

func (nopTracker) Out(int64, []byte)  {}
func (nopTracker) In([]byte)          {}
func (nopTracker) Pending() []Pending { return nil }

// claudeTracker: the CLI sends {"type":"control_request","request_id":...}
// and waits for a {"type":"control_response","response":{"request_id":...}}
// on stdin; a {"type":"control_cancel_request","request_id":...} withdraws
// one. Requests the controller sends to the CLI are not pending here: their
// answers come back on stdout and the controller waits for them itself.
type claudeTracker struct {
	pending []Pending
}

type claudeLine struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Response  struct {
		RequestID string `json:"request_id"`
	} `json:"response"`
}

func probe(line []byte) (claudeLine, bool) {
	var p claudeLine
	if !bytes.Contains(line, []byte(`"control_`)) {
		return p, false
	}
	return p, json.Unmarshal(line, &p) == nil
}

func (t *claudeTracker) Out(seq int64, line []byte) {
	p, ok := probe(line)
	if !ok {
		return
	}
	switch p.Type {
	case "control_request":
		if p.RequestID != "" {
			t.pending = append(t.pending, Pending{RequestID: p.RequestID, Seq: seq, Line: string(line)})
		}
	case "control_cancel_request":
		t.drop(p.RequestID)
	}
}

func (t *claudeTracker) In(line []byte) {
	if p, ok := probe(line); ok && p.Type == "control_response" {
		t.drop(p.Response.RequestID)
	}
}

func (t *claudeTracker) drop(id string) {
	for i, p := range t.pending {
		if p.RequestID == id {
			t.pending = append(t.pending[:i], t.pending[i+1:]...)
			return
		}
	}
}

func (t *claudeTracker) Pending() []Pending {
	return append([]Pending(nil), t.pending...)
}

// piTracker: an extension of Pi asks with {"type":"extension_ui_request",
// "id":...,"method":...} and, for a dialog, waits for an
// {"type":"extension_ui_response","id":...} on stdin. The other methods
// (notify, setStatus...) are shown and never answered.
type piTracker struct{ pending []Pending }

type piLine struct{ Type, ID, Method string }

func (t *piTracker) Out(seq int64, line []byte) {
	var p piLine
	if !bytes.Contains(line, []byte(`"extension_ui_request"`)) || json.Unmarshal(line, &p) != nil || p.Type != "extension_ui_request" || p.ID == "" {
		return
	}
	switch p.Method {
	case "select", "confirm", "input", "editor":
		t.pending = append(t.pending, Pending{RequestID: p.ID, Seq: seq, Line: string(line)})
	}
}

func (t *piTracker) In(line []byte) {
	var p piLine
	if !bytes.Contains(line, []byte(`"extension_ui_response"`)) || json.Unmarshal(line, &p) != nil || p.Type != "extension_ui_response" {
		return
	}
	t.pending = slices.DeleteFunc(t.pending, func(q Pending) bool { return q.RequestID == p.ID })
}

func (t *piTracker) Pending() []Pending { return slices.Clone(t.pending) }

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }
