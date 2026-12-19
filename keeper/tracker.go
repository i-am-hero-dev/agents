package keeper

import (
	"bytes"
	"encoding/json"
	"io"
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
// control_request / control_response) or "" (tracks nothing).
func NewTracker(name string) (Tracker, bool) {
	switch name {
	case "claude":
		return &claudeTracker{}, true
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

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }
