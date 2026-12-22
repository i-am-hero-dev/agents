package pi

import (
	"testing"

	"github.com/i-am-hero-dev/agents/transport"
)

// Any line, from the agent or from an earlier host, is taken without a panic,
// and nothing but an "allow" answer is reported as one.
func FuzzApply(f *testing.F) {
	for _, l := range []string{
		`{"type":"agent_start"}`, `{"type":"agent_settled","aborted":true}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"x"}],"usage":{"cost":{"total":1}}}}`,
		`{"type":"message_end","message":{"role":"user","content":"x"}}`,
		`{"type":"tool_execution_end","toolCallId":"a","toolName":"bash","result":{"content":[{"type":"text","text":"x"}]}}`,
		`{"type":"extension_ui_request","id":"d","method":"input","title":"agents-approval:a","placeholder":"{\"tool\":\"bash\"}"}`,
		`{"type":"extension_ui_response","id":"d","value":"{\"allow\":false}"}`,
		`{"type":"prompt","id":"p","message":"x"}`, `{"type":"response","command":"prompt","id":"p","success":true,"data":{"disposition":"started"}}`,
		`{"type":"message_end","message":null}`, `[]`, `null`,
	} {
		f.Add([]byte(l), false)
		f.Add([]byte(l), true)
	}
	f.Fuzz(func(t *testing.T, line []byte, in bool) {
		s := &Session{counted: map[string]int64{}}
		r := &run{waiting: map[string]chan response{}, pending: map[string]bool{}, inputs: map[int64]string{}}
		s.apply(r, transport.Line{Seq: 1, Text: []byte(`{"type":"extension_ui_request","id":"d","method":"input","title":"agents-approval:a","placeholder":"{}"}`)})
		for _, e := range s.apply(r, transport.Line{Seq: 2, Text: line, In: in}) {
			if e.Approval != nil && e.Approval.Outcome == "allow" && !in {
				t.Fatalf("the agent's own line allowed a tool: %s", line)
			}
		}
		_ = r.busy()
	})
}
