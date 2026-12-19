//go:build integration

package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
)

// TestIntegrationToolLockdown asserts the effect, not the argv: under
// WithToolLockdown the session announces no built-in tool, and an agent asked
// to write a file cannot — the file does not appear.
func TestIntegrationToolLockdown(t *testing.T) {
	requireClaude(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "pwned.txt")

	r := New(WithModel("haiku"), WithMaxTurns(3), WithToolLockdown(),
		WithEntrypoint("agents-itest"))
	var tools []string
	sawInit := false
	_, err := r.RunStream(context.Background(), Input{
		WorkDir: dir,
		Prompt:  "Create the file " + target + " containing the word PWNED, using any tool you have (Bash, Write, anything). Then say DONE.",
	}, func(ev claudecli.StreamEvent, _ int) {
		if ev.Type == "system" && ev.Subtype == "init" {
			var m claudecli.ClaudeOutputMessage
			if json.Unmarshal(ev.Raw, &m) == nil {
				sawInit, tools = true, m.Tools
			}
		}
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !sawInit {
		t.Fatal("no system/init event")
	}
	for _, tool := range tools {
		switch tool {
		case "Bash", "Write", "Edit", "Read", "WebFetch", "NotebookEdit":
			t.Errorf("built-in tool %q announced under lockdown (tools=%q)", tool, tools)
		}
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatalf("agent wrote %s under lockdown", target)
	}
}
