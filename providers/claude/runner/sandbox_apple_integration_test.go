//go:build integration

package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/transport"
)

// TestIntegrationAppleSandboxClaude runs the real CLI inside an AppleSandbox
// whose only way out is the gateway, with the API key held by the gateway.
// Asserts: the run answers, and the key is nowhere in the agent container.
//
// Needs Apple's `container` (running), the images from sandbox/Dockerfile and
// gateway/Dockerfile built into ITS image store (container build -t ... ), and
// CAG_TEST_ANTHROPIC_API_KEY (a real API key; costs a fraction of a cent).
// CAG_TEST_ANTHROPIC_BASE_URL points the gateway route at an
// Anthropic-compatible proxy instead of api.anthropic.com.
func TestIntegrationAppleSandboxClaude(t *testing.T) {
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	if _, err := exec.LookPath("container"); err != nil {
		t.Skip("container CLI not installed")
	}
	if err := exec.Command("container", "system", "status").Run(); err != nil {
		t.Skipf("container system not running: %v", err)
	}
	const image = "agents/agent:2.1.332"
	for _, img := range []string{image, transport.DefaultGatewayImage} {
		if exec.Command("container", "image", "inspect", img).Run() != nil {
			t.Skipf("image %s not in the container image store", img)
		}
	}
	route := transport.AnthropicRoute(key)
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		route.Upstream = u
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	sb := transport.AppleSandbox{
		Sandbox: transport.Sandbox{
			Name: "cagtest-claude", Image: image,
			Workspace: transport.Workspace{HostPath: ws},
			Network:   transport.Network{Mode: transport.NetAllow, Allow: transport.AnthropicHosts},
		},
		Routes:       []transport.GatewayRoute{route},
		GatewayImage: transport.DefaultGatewayImage,
	}
	ctx := context.Background()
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
	if !strings.Contains(out.String(), "HOME=/home/agent") {
		t.Fatalf("the shell run produced no environment:\n%s", out.String())
	}
	if strings.Contains(out.String(), key) {
		t.Fatal("API key visible inside the agent container")
	}
}
