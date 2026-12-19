package fakeapi

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const convo = `{"model":"m","stream":%s,"messages":[
 {"role":"user","content":"The code word is X-1."},
 {"role":"assistant","content":[{"type":"text","text":"OK"}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"done"}]},{"type":"tool_result","tool_use_id":"u","content":"plain"},{"type":"text","text":"next"}]},
 {"role":"system","content":"env"}]}`

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestRequestParsingAndReplies(t *testing.T) {
	var seen Request
	srv := Start(t, func(r Request) Reply {
		seen = r
		if r.Has("plain") {
			return Reply{Text: "calling", ToolName: "Bash", ToolInput: map[string]any{"command": "ls"}}
		}
		return Reply{}
	})
	// Non-streaming, with a tool call after text.
	resp := post(t, srv.URL, strings.Replace(convo, "%s", "false", 1))
	var msg struct {
		StopReason string           `json:"stop_reason"`
		Content    []map[string]any `json:"content"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.StopReason != "tool_use" || len(msg.Content) != 2 || msg.Content[1]["name"] != "Bash" {
		t.Fatalf("reply = %+v", msg)
	}
	last := seen.Last()
	if last.Text != "next" || len(last.ToolResults) != 2 || last.ToolResults[0] != "done" || last.ToolResults[1] != "plain" {
		t.Fatalf("last = %+v", last)
	}
	if !seen.Has("X-1") || seen.Has("nowhere") || seen.Model != "m" {
		t.Fatalf("request = %+v", seen)
	}

	// Streaming, empty reply becomes "OK".
	srv2 := Start(t, func(Request) Reply { return Reply{} })
	resp = post(t, srv2.URL, strings.Replace(convo, "%s", "true", 1))
	var events []string
	sc := bufio.NewScanner(resp.Body)
	var text string
	for sc.Scan() {
		if e, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
			events = append(events, e)
		}
		if strings.Contains(sc.Text(), `"text_delta"`) {
			text = sc.Text()
		}
	}
	want := "message_start content_block_start content_block_delta content_block_stop message_delta message_stop"
	if strings.Join(events, " ") != want || !strings.Contains(text, `"OK"`) {
		t.Fatalf("events %v, text %s", events, text)
	}
	if len(srv.Requests()) != 1 {
		t.Errorf("requests = %d", len(srv.Requests()))
	}
}

func TestOtherPaths(t *testing.T) {
	srv := Start(t, func(Request) Reply { return Text("x") })
	r, err := http.Post(srv.URL+"/v1/messages/count_tokens", "application/json", strings.NewReader("{}"))
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("count_tokens: %v %v", r, err)
	}
	r.Body.Close()
	r, err = http.Head(srv.URL + "/api/hello")
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("hello: %v %v", r, err)
	}
	if resp := post(t, srv.URL, "not json"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad body: %d", resp.StatusCode)
	}
	if len(srv.Requests()) != 0 {
		t.Error("non-message calls recorded")
	}
	if (Request{}).Last().Role != "" {
		t.Error("Last of empty request")
	}
}

func TestEnvPointsOnlyAtTheFake(t *testing.T) {
	t.Setenv("ANTHROPIC_SOMETHING_ELSE", "https://example.invalid")
	srv := Start(t, func(Request) Reply { return Tool("Read", nil) })
	env := strings.Join(srv.Env("/h"), "\n")
	for _, want := range []string{"HOME=/h", "ANTHROPIC_BASE_URL=" + srv.URL, "ANTHROPIC_API_KEY=sk-ant-fakeapi", "ANTHROPIC_SOMETHING_ELSE=\n"} {
		if !strings.Contains(env+"\n", want) {
			t.Errorf("env lacks %q:\n%s", want, env)
		}
	}
}
