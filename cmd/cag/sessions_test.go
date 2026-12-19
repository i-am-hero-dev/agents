package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/sessions"
)

func writeTranscript(t *testing.T, root, cwd string, midTool bool) {
	t.Helper()
	dir := filepath.Join(root, "-p")
	os.MkdirAll(dir, 0o755)
	now := time.Now().UTC().Format(time.RFC3339)
	body := `{"type":"ai-title","aiTitle":"Fix things"}` + "\n" +
		`{"type":"user","timestamp":"` + now + `","cwd":"` + cwd + `","gitBranch":"feat-1","message":{"content":"do it"}}` + "\n" +
		`{"type":"assistant","timestamp":"` + now + `","cwd":"` + cwd + `","gitBranch":"feat-1","message":{"content":[{"type":"tool_use","id":"a","name":"Bash","input":{"command":"go test ./..."}}]}}` + "\n"
	if !midTool {
		body += `{"type":"user","timestamp":"` + now + `","cwd":"` + cwd + `","message":{"content":[{"type":"tool_result","tool_use_id":"a","is_error":true}]}}` + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "s1.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func stubRunning(t *testing.T, m map[string][]sessions.Command, err error) {
	t.Helper()
	old := runningCommands
	runningCommands = func(context.Context) (map[string][]sessions.Command, error) { return m, err }
	t.Cleanup(func() { runningCommands = old })
}

func TestSessionsTable(t *testing.T) {
	root := t.TempDir()
	repo := t.TempDir()
	writeTranscript(t, root, repo, false)
	stubRunning(t, map[string][]sessions.Command{repo: {{Command: "sleep 30"}}}, nil)
	var out, errb bytes.Buffer
	if err := sessionsRun([]string{"-root", root, repo}, &out, &errb); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"TITLE", "Fix things", "feat-1", "busy", "test 1 (1 failed)", " ago"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}

func TestSessionsIdleAndMidTool(t *testing.T) {
	root := t.TempDir()
	repo := t.TempDir()
	writeTranscript(t, root, repo, false)
	stubRunning(t, nil, nil)
	var out bytes.Buffer
	if err := sessionsRun([]string{"-root", root, repo}, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), "idle") {
		t.Fatalf("idle: %v\n%s", err, out.String())
	}
	writeTranscript(t, root, repo, true)
	out.Reset()
	if err := sessionsRun([]string{"-root", root, repo}, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), "busy") {
		t.Fatalf("mid-tool: %v\n%s", err, out.String())
	}
}

func TestSessionsRunningUnavailable(t *testing.T) {
	root := t.TempDir()
	repo := t.TempDir()
	writeTranscript(t, root, repo, false)
	stubRunning(t, nil, errors.New("no lsof"))
	var out, errb bytes.Buffer
	if err := sessionsRun([]string{"-root", root, repo}, &out, &errb); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errb.String(), "no lsof") || !strings.Contains(out.String(), "idle") {
		t.Errorf("stderr=%q stdout=%q", errb.String(), out.String())
	}
}

func TestSessionsEmptyAndErrors(t *testing.T) {
	root := t.TempDir()
	var out bytes.Buffer
	if err := sessionsRun([]string{"-root", root, "-since", "0", t.TempDir()}, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), "no sessions under") {
		t.Errorf("empty: %v %q", err, out.String())
	}
	if err := sessionsRun([]string{"-root", filepath.Join(root, "missing")}, &out, &bytes.Buffer{}); err == nil {
		t.Error("missing root must error")
	}
	if err := sessionsRun([]string{"a", "b"}, &out, &bytes.Buffer{}); !errors.As(err, new(usageError)) {
		t.Errorf("two dirs: %v", err)
	}
	if err := sessionsRun([]string{"-h"}, &out, &bytes.Buffer{}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: %v", err)
	}
	// the default dir is "."
	stubRunning(t, nil, nil)
	if err := sessionsRun([]string{"-root", root}, &out, &bytes.Buffer{}); err != nil {
		t.Errorf("default dir: %v", err)
	}
}

func TestSessionHelpers(t *testing.T) {
	if sessionTitle(sessions.Session{ID: "i"}) != "i" || sessionTitle(sessions.Session{ID: "i", Prompt: "p"}) != "p" || sessionTitle(sessions.Session{Title: "t", Prompt: "p"}) != "t" {
		t.Error("sessionTitle fallback")
	}
	if clip("a\nb  c", 10) != "a b c" || clip("abcdef", 4) != "abc…" {
		t.Error("clip")
	}
	if gateSummary(nil) != "-" {
		t.Error("no gates")
	}
	g := gateSummary([]sessions.Gate{{Kind: "push", OK: true}, {Kind: "commit", OK: true}, {Kind: "commit", OK: true}})
	if g != "commit 2, push 1" {
		t.Errorf("gateSummary = %q", g)
	}
}
