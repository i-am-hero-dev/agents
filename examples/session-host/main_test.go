package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/host/hosttest"
)

type api struct {
	t   *testing.T
	url string
}

func (a api) do(method, path, body string) (int, string) {
	a.t.Helper()
	req, _ := http.NewRequest(method, a.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func (a api) must(want int, method, path, body string) string {
	a.t.Helper()
	code, out := a.do(method, path, body)
	if code != want {
		a.t.Fatalf("%s %s = %d %s, want %d", method, path, code, out, want)
	}
	return out
}

// stream reads SSE events of one connection.
type stream struct {
	cancel context.CancelFunc
	ch     chan agent.Event
}

func (a api) follow(path string) *stream {
	a.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", a.url+path, nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		a.t.Fatalf("follow %s: %v %v", path, resp, err)
	}
	s := &stream{cancel: cancel, ch: make(chan agent.Event, 100)}
	go func() {
		defer resp.Body.Close()
		defer close(s.ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		var id string
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "id: "); ok {
				id = v
			}
			if v, ok := strings.CutPrefix(line, "data: "); ok {
				var e agent.Event
				_ = json.Unmarshal([]byte(v), &e)
				if strconv.FormatInt(e.Seq, 10) != id {
					panic("id and seq differ")
				}
				s.ch <- e
			}
		}
	}()
	return s
}

func (s *stream) until(t *testing.T, kind agent.EventKind) []agent.Event {
	t.Helper()
	var got []agent.Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-s.ch:
			if !ok {
				t.Fatalf("stream ended before %s; got %v", kind, got)
			}
			got = append(got, e)
			if e.Kind == kind {
				return got
			}
		case <-timeout:
			t.Fatalf("no %s; got %v", kind, got)
		}
	}
}

func TestSessionHost(t *testing.T) {
	var made = map[string]*hosttest.Session{}
	h, err := host.New(host.Config{Open: func(spec host.Spec) (agent.Session, error) {
		s := hosttest.New(spec.ID)
		made[spec.ID] = s
		return s, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(context.Background())
	srv := httptest.NewServer(newServer(h, "s3cret", "haiku"))
	defer srv.Close()
	a := api{t, srv.URL}

	// Auth.
	req, _ := http.NewRequest("GET", srv.URL+"/sessions", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Fatalf("wrong secret: %d", resp.StatusCode)
	}

	out := a.must(201, "POST", "/sessions", `{"id":"s1","workdir":"/w"}`)
	if out != `{"id":"s1"}` {
		t.Fatal(out)
	}
	a.must(409, "POST", "/sessions", `{"id":"s1"}`)
	a.must(400, "POST", "/sessions", `{`)
	if out := a.must(201, "POST", "/sessions", `{}`); !strings.Contains(out, `"id":"`) {
		t.Fatal(out)
	}
	if out := a.must(200, "GET", "/sessions", ""); !strings.Contains(out, `"model":"haiku"`) {
		t.Fatalf("list: %s", out)
	}

	// Send while following; disconnect; send; reconnect from the last seq.
	st := a.follow("/sessions/s1/events?after=0")
	a.must(204, "POST", "/sessions/s1/messages", `{"text":"one"}`)
	first := st.until(t, agent.EventTurnEnd)
	last := first[len(first)-1].Seq
	st.cancel()
	a.must(204, "POST", "/sessions/s1/messages", `{"text":"two"}`)
	s1, _ := h.Get("s1")
	for s1.State() == agent.StateBusy {
		time.Sleep(10 * time.Millisecond)
	}
	missed := s1.Log().Last() - last
	st = a.follow("/sessions/s1/events?after=" + strconv.FormatInt(last, 10))
	defer st.cancel()
	replay := st.until(t, agent.EventTurnEnd)
	if int64(len(replay)) != missed || replay[0].Seq != last+1 || replay[len(replay)-1].Turn.Text != "echo: two" {
		t.Fatalf("replay after %d: %d events (missed %d): %+v", last, len(replay), missed, replay)
	}

	// An approval shows in the stream and the tool waits for the answer.
	a.must(204, "POST", "/sessions/s1/messages", `{"text":"tool Bash"}`)
	ap := st.until(t, agent.EventApproval)
	aid := ap[len(ap)-1].Approval.ID
	if out := a.must(200, "GET", "/sessions/s1/approvals", ""); !strings.Contains(out, aid) {
		t.Fatalf("pending: %s", out)
	}
	a.must(404, "POST", "/sessions/s1/approvals/nope", `{"allow":true}`)
	a.must(204, "POST", "/sessions/s1/approvals/"+aid, `{"allow":true}`)
	done := st.until(t, agent.EventTurnEnd)
	var ran bool
	for _, e := range done {
		ran = ran || e.Kind == agent.EventToolResult
	}
	if !ran {
		t.Fatalf("tool did not run after allow: %+v", done)
	}

	// A background task: listed, then stopped.
	if out := a.must(200, "GET", "/sessions/s1/tasks", ""); out != "[]" {
		t.Fatalf("tasks before: %s", out)
	}
	a.must(204, "POST", "/sessions/s1/messages", `{"text":"start a background task"}`)
	st.until(t, agent.EventTurnEnd)
	tid := s1.Tasks()[0].ID
	if out := a.must(200, "GET", "/sessions/s1/tasks", ""); !strings.Contains(out, `"id":"`+tid+`"`) {
		t.Fatalf("tasks: %s", out)
	}
	a.must(204, "POST", "/sessions/s1/tasks/"+tid+"/stop", "")
	if ended := st.until(t, agent.EventTurnEnd); !strings.Contains(ended[len(ended)-1].Turn.Text, "stopped") {
		t.Fatalf("after stop: %+v", ended)
	}
	a.must(404, "GET", "/sessions/nope/tasks", "")
	a.must(404, "POST", "/sessions/nope/tasks/x/stop", "")

	// Last-Event-ID works like ?after=.
	req, _ = http.NewRequest("GET", srv.URL+"/sessions/s1/events", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	req.Header.Set("Last-Event-ID", "x")
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 400 {
		t.Fatalf("bad Last-Event-ID: %d", resp.StatusCode)
	}

	// Parts, model, mode, controls.
	a.must(204, "POST", "/sessions/s1/messages", `{"parts":[{"text":"see"},{"file":"a.txt"}]}`)
	a.must(400, "POST", "/sessions/s1/messages", `{"parts":[{"text":"a","file":"b"}]}`)
	a.must(204, "POST", "/sessions/s1/model", `{"model":"sonnet"}`)
	a.must(204, "POST", "/sessions/s1/mode", `{"mode":"plan"}`)
	a.must(500, "POST", "/sessions/s1/mode", `{"mode":"bogus"}`)
	for _, act := range []string{"interrupt", "compact", "stop", "release", "reacquire"} {
		a.must(204, "POST", "/sessions/s1/"+act, "")
	}
	a.must(404, "POST", "/sessions/s1/explode", "")
	if made["s1"].Mode() != "plan" {
		t.Fatal("mode not set")
	}

	// Errors by kind.
	a.must(404, "POST", "/sessions/nope/messages", `{"text":"x"}`)
	a.must(404, "GET", "/sessions/nope/events", "")
	a.must(404, "GET", "/sessions/nope/approvals", "")
	a.must(404, "POST", "/sessions/nope/stop", "")
	_ = h.SetMaxCost("s1", 0.001)
	made["s1"].SetTurnCost(1)
	a.must(204, "POST", "/sessions/s1/messages", `{"text":"costly"}`)
	st.until(t, agent.EventTurnEnd)
	a.must(402, "POST", "/sessions/s1/messages", `{"text":"over"}`)
	a.must(204, "DELETE", "/sessions/s1", "")
	a.must(404, "DELETE", "/sessions/s1", "")
}

// A cursor older than the log is a 409, so the UI reloads history.
func TestSessionHostGap(t *testing.T) {
	h, _ := host.New(host.Config{Open: func(spec host.Spec) (agent.Session, error) {
		return hosttest.New(spec.ID), nil
	}})
	defer h.Shutdown(context.Background())
	srv := httptest.NewServer(newServer(h, "s3cret", "haiku"))
	defer srv.Close()
	a := api{t, srv.URL}
	a.must(201, "POST", "/sessions", `{"id":"g"}`)
	s, _ := h.Get("g")
	s.Log().ResumeAt(100)
	if out := a.must(409, "GET", "/sessions/g/events?after=3", ""); !strings.Contains(out, "are gone") {
		t.Fatalf("gap: %s", out)
	}
}

// A browser reconnects to the URL it first opened (?after=N) with the newest
// id it got as Last-Event-ID: that id wins, nothing is sent twice.
func TestSessionHostReconnectCursor(t *testing.T) {
	h, _ := host.New(host.Config{Open: func(spec host.Spec) (agent.Session, error) {
		return hosttest.New(spec.ID), nil
	}})
	defer h.Shutdown(context.Background())
	srv := httptest.NewServer(newServer(h, "s3cret", "haiku"))
	defer srv.Close()
	a := api{t, srv.URL}
	a.must(201, "POST", "/sessions", `{"id":"r"}`)
	a.must(204, "POST", "/sessions/r/messages", `{"text":"one"}`)
	s, _ := h.Get("r")
	last := s.Log().Last()
	a.must(204, "POST", "/sessions/r/messages", `{"text":"two"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/sessions/r/events?after=0", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	req.Header.Set("Last-Event-ID", strconv.FormatInt(last, 10))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "id: "); ok {
			if n, _ := strconv.ParseInt(v, 10, 64); n <= last {
				t.Fatalf("event %d sent again (Last-Event-ID %d)", n, last)
			}
			return
		}
	}
	t.Fatal("no event")
}

// A message with both text and parts, or JSON with more after it, is
// refused and sends nothing.
func TestSessionHostStrictInput(t *testing.T) {
	h, _ := host.New(host.Config{Open: func(spec host.Spec) (agent.Session, error) {
		return hosttest.New(spec.ID), nil
	}})
	defer h.Shutdown(context.Background())
	srv := httptest.NewServer(newServer(h, "s3cret", "haiku"))
	defer srv.Close()
	a := api{t, srv.URL}
	a.must(201, "POST", "/sessions", `{"id":"x"}`)
	a.must(400, "POST", "/sessions/x/messages", `{"text":"a","parts":[{"text":"b"}]}`)
	a.must(400, "POST", "/sessions/x/messages", `{"text":"a"}{"text":"b"}`)
	a.must(400, "POST", "/sessions/x/messages", `{"text":"a"} junk`)
	s, _ := h.Get("x")
	if n := s.Log().Last(); n != 0 {
		t.Fatalf("%d events after refused messages", n)
	}
	a.must(204, "POST", "/sessions/x/messages", "{\"text\":\"ok\"}\n")
}
