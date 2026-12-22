package pi

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// fakePi is `pi --mode rpc` as docs/pi-rpc.md describes it, with a scripted
// model: "tool Bash CMD" asks for a tool call, "slow" writes for ten seconds
// unless aborted, "fail" ends in a provider error, anything else is echoed.
type fakePi struct {
	outMu sync.Mutex

	mu       sync.Mutex
	model    string
	id, file string
	gate     bool
	messages int
	running  bool
	queue    []string
	aborted  chan struct{}
	dialogs  map[string]chan map[string]any
	n        int
}

func flagValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func runFakePi(args []string) int {
	f := &fakePi{id: flagValue(args, "--session-id"), model: flagValue(args, "--model"), dialogs: map[string]chan map[string]any{}}
	if ext := flagValue(args, "--extension"); ext != "" {
		b, err := os.ReadFile(ext)
		if err != nil || !strings.Contains(string(b), approvalTitle) {
			fmt.Fprintln(os.Stderr, "Error: Failed to load extension", ext)
			return 1
		}
		f.gate = !strings.Contains(string(b), `"bash"`) // not among Config.Unasked
	}
	if f.model == "" {
		f.model = "fake/one"
	}
	f.file = filepath.Join(flagValue(args, "--session-dir"), f.id+".jsonl")
	if b, err := os.ReadFile(f.file); err == nil {
		f.messages = strings.Count(string(b), "\n")
	}
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return 0
		}
		var c map[string]any
		if json.Unmarshal([]byte(line), &c) == nil {
			f.handle(c)
		}
	}
}

func (f *fakePi) out(m map[string]any) {
	b, _ := json.Marshal(m)
	f.outMu.Lock()
	defer f.outMu.Unlock()
	_, _ = os.Stdout.Write(append(b, '\n'))
}

func (f *fakePi) reply(c map[string]any, data map[string]any, fail string) {
	m := map[string]any{"type": "response", "id": c["id"], "command": c["type"], "success": fail == ""}
	if fail != "" {
		m["error"] = fail
	} else if data != nil {
		m["data"] = data
	}
	f.out(m)
}

func (f *fakePi) handle(c map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch c["type"] {
	case "get_state":
		f.reply(c, map[string]any{"sessionId": f.id, "messageCount": f.messages}, "")
	case "prompt":
		text, _ := c["message"].(string)
		if text == "die" {
			os.Exit(7)
		}
		if text == "foreign" { // another extension asks, and one tells
			f.out(map[string]any{"type": "extension_ui_request", "id": "f0", "method": "notify", "message": "hi"})
			ch := make(chan map[string]any, 1)
			f.dialogs["f1"] = ch
			f.out(map[string]any{"type": "extension_ui_request", "id": "f1", "method": "select", "title": "which?"})
			go func() {
				text := fmt.Sprint("cancelled: ", (<-ch)["cancelled"])
				f.mu.Lock()
				defer f.mu.Unlock()
				f.reply(c, map[string]any{"disposition": "handled"}, "")
				f.message("assistant", text, "stop", "")
			}()
			return
		}
		if text == "refuse" {
			f.reply(c, nil, "No API key")
			return
		}
		f.queue = append(f.queue, text)
		if f.running {
			f.reply(c, map[string]any{"disposition": "queued"}, "")
			return
		}
		f.running, f.aborted = true, make(chan struct{})
		f.reply(c, map[string]any{"disposition": "started"}, "")
		go f.run()
	case "clear_queue":
		f.queue = nil
		f.reply(c, map[string]any{}, "")
	case "abort":
		if !f.running {
			f.reply(c, nil, "")
			return
		}
		close(f.aborted)
		go func() { // the response comes after agent_settled
			for {
				f.mu.Lock()
				running := f.running
				f.mu.Unlock()
				if !running {
					f.reply(c, nil, "")
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	case "set_model":
		if c["modelId"] == "none" {
			f.reply(c, nil, "Model not found")
			return
		}
		f.model = fmt.Sprint(c["provider"], "/", c["modelId"])
		f.reply(c, map[string]any{}, "")
	case "compact":
		f.out(map[string]any{"type": "compaction_start", "reason": "manual"})
		f.out(map[string]any{"type": "compaction_end", "reason": "manual", "result": map[string]any{"usage": cost(0.5)}})
		f.reply(c, map[string]any{}, "")
	case "extension_ui_response":
		id, _ := c["id"].(string)
		if ch := f.dialogs[id]; ch != nil {
			delete(f.dialogs, id)
			ch <- c
		}
	}
}

func cost(total float64) map[string]any {
	return map[string]any{"input": 10, "output": 5, "cost": map[string]any{"total": total}}
}

func (f *fakePi) message(role, text, stop, fail string) {
	m := map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": text}}}
	if role == "assistant" {
		_, id, _ := strings.Cut(f.model, "/")
		m["model"], m["stopReason"], m["usage"] = id, stop, cost(0.25)
		if fail != "" {
			m["errorMessage"] = fail
		}
		f.out(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_end", "content": text}})
	}
	f.out(map[string]any{"type": "message_end", "message": m})
	f.messages++
	file, err := os.OpenFile(f.file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintf(file, "%q\n", role)
		_ = file.Close()
	}
}

func (f *fakePi) run() {
	f.out(map[string]any{"type": "agent_start"})
	aborted := false
	for !aborted {
		f.mu.Lock()
		if len(f.queue) == 0 {
			f.mu.Unlock()
			break
		}
		text := f.queue[0]
		f.queue = f.queue[1:]
		f.message("user", text, "", "")
		stop := f.aborted
		f.mu.Unlock()
		answer, fail := "echo: "+text, ""
		switch {
		case strings.HasPrefix(text, "tool Bash "):
			answer = f.tool(strings.TrimPrefix(text, "tool Bash "), stop)
		case strings.HasPrefix(text, "slow"):
			select {
			case <-stop:
			case <-time.After(10 * time.Second):
			}
		case text == "fail":
			answer, fail = "", "500: scripted"
		}
		reason := "stop"
		select {
		case <-stop:
			aborted, reason = true, "aborted"
		default:
		}
		if fail != "" {
			reason = "error"
		}
		f.mu.Lock()
		f.message("assistant", answer, reason, fail)
		f.mu.Unlock()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = false
	f.out(map[string]any{"type": "agent_end"})
	f.out(map[string]any{"type": "agent_settled", "aborted": aborted})
}

// tool runs a command after the approval extension's dialog. Like Pi, an
// abort does not close the dialog: only an answer does.
func (f *fakePi) tool(cmd string, stop chan struct{}) string {
	f.mu.Lock()
	f.n++
	id := fmt.Sprintf("call_%d", f.n)
	ask := make(chan map[string]any, 1)
	dialog := fmt.Sprintf("ui-%s-%d-%d", f.id, os.Getpid(), f.n)
	f.dialogs[dialog] = ask
	f.mu.Unlock()
	input := map[string]any{"command": cmd}
	f.out(map[string]any{"type": "tool_execution_start", "toolCallId": id, "toolName": "bash", "args": input})
	result, failed := "", false
	if f.gate {
		payload, _ := json.Marshal(map[string]any{"tool": "bash", "input": input})
		f.out(map[string]any{"type": "extension_ui_request", "id": dialog, "method": "input", "title": approvalTitle + id, "placeholder": string(payload)})
		var d struct {
			Allow   bool
			Message string
			Input   map[string]any
		}
		value, _ := (<-ask)["value"].(string)
		_ = json.Unmarshal([]byte(value), &d)
		if d.Input != nil {
			input = d.Input
		}
		failed, result = !d.Allow, d.Message
	}
	select {
	case <-stop:
		failed, result = true, "aborted"
	default:
	}
	if !failed {
		b, _ := exec.Command("sh", "-c", fmt.Sprint(input["command"])).CombinedOutput()
		result = string(b)
	}
	f.out(map[string]any{"type": "tool_execution_end", "toolCallId": id, "toolName": "bash", "isError": failed,
		"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": result}}}})
	return "tool said: " + result
}
