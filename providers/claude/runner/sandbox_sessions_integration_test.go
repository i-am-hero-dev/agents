//go:build integration

package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/transport"
)

// TestIntegrationSandboxResumeAcrossRuns: every DockerSandbox run is a fresh
// box with a tmpfs $HOME, so the CLI's session file dies with it. Asserts that
// without transport.SessionMount a second run with Resume does not get the
// conversation back, and that with it the second run (a new box) remembers a
// fact told only in the first one.
func TestIntegrationSandboxResumeAcrossRuns(t *testing.T) {
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	const image = "agents/agent:2.1.332"
	e := transport.Engine{}
	ctx := context.Background()
	if err := e.Ping(ctx); err != nil {
		t.Skipf("docker: %v", err)
	}
	anth := transport.AnthropicRoute(key)
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		anth.Upstream = u
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	sandbox := func(mounts ...transport.Mount) transport.DockerSandbox {
		return transport.DockerSandbox{
			Sandbox: transport.Sandbox{Name: "cagtest-resume", Image: image, Workspace: transport.Workspace{HostPath: ws},
				Mounts: mounts, Network: transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts}},
			Engine: e, Routes: []transport.GatewayRoute{anth}, GatewayImage: transport.DefaultGatewayImage,
		}
	}
	t.Cleanup(func() { _ = sandbox().Down(context.Background()) })
	const fact = "PELICAN-7319"
	tell := "Remember this code word: " + fact + ". Reply with just OK."
	ask := "What was the code word I told you? Reply with just the code word, or NONE if I told you none."
	run := func(sb transport.DockerSandbox, in Input) *Result {
		t.Helper()
		in.WorkDir = ws
		res, err := New(WithTransport(sb), WithModel("haiku"), WithMaxTurns(1), WithTimeout(3*time.Minute), WithToolLockdown()).RunStream(ctx, in, nil)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		return res
	}

	t.Run("without mount the session is gone", func(t *testing.T) {
		first := run(sandbox(), Input{Prompt: tell})
		if first.SessionID == "" {
			t.Fatal("no session id")
		}
		res, err := New(WithTransport(sandbox()), WithModel("haiku"), WithMaxTurns(1), WithTimeout(3*time.Minute), WithToolLockdown()).
			RunStream(ctx, Input{WorkDir: ws, Prompt: ask, Resume: first.SessionID}, nil)
		t.Logf("resume without mount: err=%v", err)
		if err == nil {
			t.Fatalf("resume without a session mount succeeded: %q", res.ResultText)
		}
		if !strings.Contains(err.Error(), "No conversation found") {
			t.Fatalf("want the CLI's no-conversation error, got %v", err)
		}
	})

	t.Run("with SessionMount the next box remembers", func(t *testing.T) {
		m, err := transport.SessionMount(t.TempDir(), sandbox().Sandbox)
		if err != nil {
			t.Fatal(err)
		}
		first := run(sandbox(m), Input{Prompt: tell})
		if _, err := os.Stat(filepath.Join(m.HostPath, first.SessionID+".jsonl")); err != nil {
			t.Fatalf("session file not on the host: %v", err)
		}
		second := run(sandbox(m), Input{Prompt: ask, Resume: first.SessionID})
		t.Logf("resume with mount: %q", second.ResultText)
		if !strings.Contains(second.ResultText, fact) {
			t.Fatalf("resumed run forgot the fact: %q", second.ResultText)
		}
		if second.SessionID != first.SessionID {
			t.Logf("session id changed on resume: %s → %s", first.SessionID, second.SessionID)
		}
	})
}
