//go:build integration

package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
	"github.com/i-am-hero-dev/agents/transport"
)

// TestIntegrationDockerSandboxClaude runs the real CLI inside a DockerSandbox
// whose only way out is the gateway, with the API key held by the gateway.
// Asserts: the run answers, and the key is nowhere in the agent container.
//
// Needs Docker, the images from sandbox/Dockerfile and gateway/Dockerfile, and
// CAG_TEST_ANTHROPIC_API_KEY (a real API key; costs a fraction of a cent).
// CAG_TEST_ANTHROPIC_BASE_URL points the gateway route at an
// Anthropic-compatible proxy (e.g. cerber) instead of api.anthropic.com.
func TestIntegrationDockerSandboxClaude(t *testing.T) {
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
	for _, img := range []string{image, transport.DefaultGatewayImage} {
		if ok, _ := e.ImageExists(ctx, img); !ok {
			t.Skipf("image %s not built", img)
		}
	}
	route := transport.AnthropicRoute(key)
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		route.Upstream = u
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	sb := transport.DockerSandbox{
		Sandbox: transport.Sandbox{
			Name: "cagtest-claude", Image: image,
			Workspace: transport.Workspace{HostPath: ws},
			Network:   transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts},
		},
		Engine:       e,
		Routes:       []transport.GatewayRoute{route},
		GatewayImage: transport.DefaultGatewayImage,
	}
	t.Cleanup(func() { _ = sb.Down(context.Background()) })

	r := New(WithTransport(sb), WithModel("haiku"), WithMaxTurns(1), WithTimeout(3*time.Minute),
		WithToolLockdown(), WithEntrypoint("agents-itest"))
	res, err := r.RunJSON(ctx, Input{WorkDir: ws, Prompt: "Reply with exactly this word and nothing else: PONG"})
	if err != nil {
		t.Fatalf("run in sandbox: %v", err)
	}
	if !strings.Contains(res.ResultText, "PONG") {
		t.Fatalf("result %q", res.ResultText)
	}

	// Same sandbox, a shell instead of claude: the key must not be anywhere.
	sh := sb
	sh.Sandbox.Binary = "sh"
	var out bytes.Buffer
	p, err := transport.Start(ctx, sh, []string{"-c", "env; cat $HOME/.claude.json $HOME/.claude/* /tmp/* 2>/dev/null; true"}, transport.CommandOpts{},
		transport.Stdio{Stdin: strings.NewReader(""), Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Wait()
	if strings.Contains(out.String(), key) {
		t.Fatal("API key visible inside the agent container")
	}
}

// TestIntegrationDockerSandboxBadKeyFailsFast: a rejected key ends the run at
// the CLI's first 401 retry with an AuthError, not after minutes of backoff.
func TestIntegrationDockerSandboxBadKeyFailsFast(t *testing.T) {
	if os.Getenv("CAG_TEST_ANTHROPIC_API_KEY") == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	const image = "agents/agent:2.1.332"
	e := transport.Engine{}
	ctx := context.Background()
	if err := e.Ping(ctx); err != nil {
		t.Skipf("docker: %v", err)
	}
	route := transport.AnthropicRoute("sk-wrong-key")
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		route.Upstream = u
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	sb := transport.DockerSandbox{
		Sandbox: transport.Sandbox{Name: "cagtest-badkey", Image: image, Workspace: transport.Workspace{HostPath: ws},
			Network: transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts}},
		Engine: e, Routes: []transport.GatewayRoute{route}, GatewayImage: transport.DefaultGatewayImage,
	}
	t.Cleanup(func() { _ = sb.Down(context.Background()) })
	opts := []Option{WithTransport(sb), WithModel("haiku"), WithMaxTurns(1), WithTimeout(3 * time.Minute), WithToolLockdown()}
	check := func(t *testing.T, start time.Time, err error) {
		if ae, ok := claudecli.IsAuthError(err); !ok || ae.Status != 401 {
			t.Fatalf("err = %v, want AuthError 401", err)
		}
		if d := time.Since(start); d > 30*time.Second {
			t.Fatalf("took %s", d)
		}
	}
	// Stream mode sees the first api_retry, with the CLI's default retries.
	t.Run("stream", func(t *testing.T) {
		start := time.Now()
		_, err := New(opts...).RunStream(ctx, Input{WorkDir: ws, Prompt: "hi"}, nil)
		check(t, start, err)
	})
	// JSON mode gets no event; WithAPIRetries(0) makes the 401 final at once.
	t.Run("json", func(t *testing.T) {
		start := time.Now()
		_, err := New(append(opts, WithAPIRetries(0))...).RunJSON(ctx, Input{WorkDir: ws, Prompt: "hi"})
		check(t, start, err)
	})
}
