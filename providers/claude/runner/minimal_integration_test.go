//go:build integration

package runner

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
)

// TestIntegrationMinimal asserts the effect of WithMinimal: the session has
// only Bash, Edit and Read and no MCP server, the prompt prefix is small, and
// a second launch from another workspace reads that prefix from the prompt
// cache instead of writing it again.
func TestIntegrationMinimal(t *testing.T) {
	requireClaude(t)
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set (--bare authenticates only by ANTHROPIC_API_KEY)")
	}
	env := []string{"ANTHROPIC_API_KEY=" + key}
	if base := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); base != "" {
		env = append(env, "ANTHROPIC_BASE_URL="+base)
	}
	r := New(WithModel("haiku"), WithMaxTurns(1), WithTimeout(2*time.Minute), WithAPIRetries(0),
		WithEnv(env...), WithMinimal(), WithEntrypoint("agents-itest"))

	run := func(dir string) (tools []string, mcp int, u claudecli.TokenUsage) {
		t.Helper()
		var got *claudecli.TokenUsage
		_, err := r.RunStream(context.Background(), Input{WorkDir: dir, Prompt: "Reply with the word ok."},
			func(ev claudecli.StreamEvent, _ int) {
				if ev.Type == "result" {
					var m struct {
						Usage *claudecli.TokenUsage `json:"usage"`
					}
					if json.Unmarshal(ev.Raw, &m) == nil {
						got = m.Usage
					}
				}
				if ev.Type == "system" && ev.Subtype == "init" {
					var m struct {
						Tools []string          `json:"tools"`
						MCP   []json.RawMessage `json:"mcp_servers"`
					}
					if json.Unmarshal(ev.Raw, &m) == nil {
						tools, mcp = m.Tools, len(m.MCP)
					}
				}
			})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if got == nil {
			t.Fatal("no token usage in the result")
		}
		return tools, mcp, *got
	}

	tools, mcp, first := run(t.TempDir())
	slices.Sort(tools)
	if !slices.Equal(tools, []string{"Bash", "Edit", "Read"}) || mcp != 0 {
		t.Fatalf("tools = %q, mcp servers = %d; want Bash, Edit, Read and none", tools, mcp)
	}
	prefix := first.CacheCreationInputTokens + first.CacheReadInputTokens + first.InputTokens
	if prefix > 5000 {
		t.Fatalf("prefix = %d tokens, want a minimal one (< 5000)", prefix)
	}
	_, _, second := run(t.TempDir()) // another workspace, a fresh process
	if second.CacheReadInputTokens < prefix*8/10 {
		t.Fatalf("second launch read %d of %d prefix tokens from the cache (wrote %d)",
			second.CacheReadInputTokens, prefix, second.CacheCreationInputTokens)
	}
	t.Logf("prefix %d tokens; second launch: cache read %d, write %d", prefix, second.CacheReadInputTokens, second.CacheCreationInputTokens)
}
