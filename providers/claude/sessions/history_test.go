package sessions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const historyFixture = `{"type":"session-owner","sessionId":"s"}
{"type":"user","uuid":"u1","timestamp":"2026-12-17T10:00:00Z","message":{"role":"user","content":"The code word is HERON-5."}}
{"type":"user","uuid":"m1","isMeta":true,"message":{"role":"user","content":"Caveat: injected"}}
{"type":"attachment","uuid":"a1"}
{"type":"assistant","uuid":"x1","timestamp":"2026-12-17T10:00:01Z","message":{"id":"msg_1","role":"assistant","content":[{"type":"thinking","thinking":"hmm"}]}}
{"type":"assistant","uuid":"x2","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"Let me look."}]}}
{"type":"assistant","uuid":"x3","message":{"id":"msg_1","role":"assistant","content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"ls"}}]}}
{"type":"user","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"a.txt\nb.txt"}]}}
{"type":"user","uuid":"r2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu2","is_error":true,"content":[{"type":"text","text":"denied"},{"type":"image"}]}]}}
{"type":"assistant","uuid":"x4","message":{"id":"msg_2","role":"assistant","content":[{"type":"text","text":"Two files."}]}}
{"type":"assistant","uuid":"x5","message":{"id":"msg_3","role":"assistant","content":[{"type":"text","text":"Second reply."}]}}
{"type":"user","uuid":"u2","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>x</system-reminder>"},{"type":"text","text":"thanks"}]}}
{"type":"assistant","uuid":"s1","isSidechain":true,"message":{"id":"msg_9","role":"assistant","content":[{"type":"text","text":"subagent"}]}}
{"type":"user","uuid":"bad","message":{"role":"user","content":42}}
{"type":"assistant","uuid":"half","message":{"id":"msg_4","content":[{"type":"te`

func TestHistory(t *testing.T) {
	msgs, err := ReadHistory(strings.NewReader(historyFixture), HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range msgs {
		s := m.Role + ":" + m.Text
		for _, c := range m.ToolCalls {
			s += " [" + c.Name + " " + string(c.Input) + "]"
		}
		got = append(got, s)
	}
	want := []string{
		"user:The code word is HERON-5.",
		`assistant:Let me look. [Bash {"command":"ls"}]`,
		"assistant:Two files.",
		"assistant:Second reply.",
		"user:thanks",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	if msgs[0].ID != "u1" || msgs[0].Time.IsZero() || msgs[1].ID != "x1" {
		t.Errorf("ids/times: %+v %+v", msgs[0], msgs[1])
	}
}

func TestHistoryToolOutputAndSidechains(t *testing.T) {
	msgs, err := ReadHistory(strings.NewReader(historyFixture), HistoryOptions{ToolOutput: true, Sidechains: true})
	if err != nil {
		t.Fatal(err)
	}
	var tools []ToolResult
	var side bool
	for _, m := range msgs {
		if m.Role == "tool" {
			tools = append(tools, m.ToolResults...)
		}
		if m.Text == "subagent" {
			side = true
		}
	}
	if len(tools) != 2 || tools[0].Output != "a.txt\nb.txt" || tools[0].ToolUseID != "tu1" || !tools[1].IsError || tools[1].Output != "denied" {
		t.Errorf("tools = %+v", tools)
	}
	if !side {
		t.Error("sidechain dropped")
	}
}

func TestHistoryFileAndPath(t *testing.T) {
	root := t.TempDir()
	work := t.TempDir()
	p, err := TranscriptPath(root, work, "abc")
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(work)
	if filepath.Dir(p) != filepath.Join(root, slugUnsafe.ReplaceAllString(real, "-")) || filepath.Base(p) != "abc.jsonl" {
		t.Fatalf("path = %s", p)
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(historyFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, err := History(p, HistoryOptions{})
	if err != nil || len(msgs) != 5 {
		t.Fatalf("History = %d, %v", len(msgs), err)
	}
	if _, err := History(filepath.Join(root, "missing.jsonl"), HistoryOptions{}); err == nil {
		t.Error("missing file: want error")
	}
	if _, err := TranscriptPath(root, work, "../x"); err == nil {
		t.Error("bad id accepted")
	}
	if p, err := TranscriptPath("", work, "abc"); err != nil || !strings.Contains(p, filepath.Join(".claude", "projects")) {
		t.Errorf("default root: %s %v", p, err)
	}
}

func FuzzHistoryLine(f *testing.F) {
	for _, l := range strings.Split(historyFixture, "\n") {
		f.Add([]byte(l))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		for _, opt := range []HistoryOptions{{}, {ToolOutput: true, Sidechains: true}} {
			m, _, ok := historyLine(b, opt)
			if !ok {
				continue
			}
			if m.Role != "user" && m.Role != "assistant" && m.Role != "tool" {
				t.Fatalf("role %q", m.Role)
			}
			if m.Role == "tool" && !opt.ToolOutput {
				t.Fatal("tool message without ToolOutput")
			}
		}
		if _, err := ReadHistory(strings.NewReader(string(b)), HistoryOptions{ToolOutput: true}); err != nil && !strings.Contains(err.Error(), "too long") {
			t.Fatal(err)
		}
	})
}

// TestHistory_OrderedTurns (scenario S16) reads a transcript recorded from
// examples/chat-host and reduced to its user/assistant lines (thinking text
// emptied, the work dir renamed): 4 user turns, one Bash call and its result.
func TestHistory_OrderedTurns(t *testing.T) {
	path := filepath.Join("testdata", "history", "chat-host.jsonl")
	msgs, err := History(path, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range msgs {
		s := m.Role + ": " + m.Text
		for _, c := range m.ToolCalls {
			s += "[" + c.Name + "]"
		}
		if len(m.ToolResults) > 0 {
			t.Fatalf("tool output without ToolOutput: %+v", m)
		}
		got = append(got, s)
	}
	want := []string{
		"user: The code word is OTTER-8. Reply with exactly: OK",
		"assistant: OK",
		"user: Use the Bash tool to run exactly: echo hi > f.txt  — then reply DONE",
		"assistant: [Bash]",
		"assistant: DONE",
		"user: What is the code word? Reply with just the word.",
		"assistant: OTTER-8",
		"user: Reply with exactly: TERMINAL-WAS-HERE",
		"assistant: TERMINAL-WAS-HERE",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Time.Before(msgs[i-1].Time) {
			t.Errorf("message %d is older than %d", i, i-1)
		}
	}
	withOut, err := History(path, HistoryOptions{ToolOutput: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(withOut) != len(msgs)+1 || withOut[4].Role != "tool" || withOut[4].ToolResults[0].ToolUseID != msgs[3].ToolCalls[0].ID {
		t.Fatalf("with tool output: %+v", withOut)
	}
}
