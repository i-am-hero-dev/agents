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

// TestIntegrationSbxSandboxClaude runs the real CLI inside an sbx microVM
// whose only reachable host is the API endpoint, with the API key held by the
// sbx proxy. Asserts: the run answers, and the key is nowhere in the VM.
//
// Needs sbx (signed in, global policy initialised), Docker, the image from
// sandbox/Dockerfile.sbx, and CAG_TEST_ANTHROPIC_API_KEY (costs a fraction of
// a cent). CAG_TEST_ANTHROPIC_BASE_URL points the VM at an
// Anthropic-compatible proxy (e.g. cerber) instead of api.anthropic.com.
func TestIntegrationSbxSandboxClaude(t *testing.T) {
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	if _, err := exec.LookPath("sbx"); err != nil {
		t.Skip("sbx not installed")
	}
	const image = "agents/agent-sbx:2.1.332"
	base := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL")
	host := "api.anthropic.com"
	if base != "" {
		host = strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
		host, _, _ = strings.Cut(host, "/")
	}
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	sb := transport.SbxSandbox{
		Sandbox: transport.Sandbox{
			Name: "cagtest-sbx-claude", Image: image, MemoryMB: 2048,
			Workspace: transport.Workspace{HostPath: ws},
			Network:   transport.Network{Mode: transport.NetAllow, Allow: []string{host + ":443"}},
		},
		Secrets:  []transport.SbxSecret{transport.AnthropicSbxSecret(host, "CAG_TEST_ANTHROPIC_API_KEY")},
		Pull:     "never",
		StateDir: t.TempDir(),
	}
	if base != "" {
		sb.Sandbox.Env = []string{"ANTHROPIC_BASE_URL=" + base}
	}
	ctx := context.Background()
	if out, err := exec.Command("sbx", "template", "ls").CombinedOutput(); err != nil || !strings.Contains(string(out), "agents/agent-sbx") {
		if err := sb.LoadImage(ctx, "", image); err != nil {
			t.Skipf("cannot load %s into sbx: %v", image, err)
		}
	}
	_ = sb.Down(ctx) // a leftover from a crashed run
	t.Cleanup(func() { _ = sb.Down(context.Background()) })

	r := New(WithTransport(sb), WithModel("haiku"), WithMaxTurns(1), WithTimeout(4*time.Minute),
		WithToolLockdown(), WithEntrypoint("agents-itest"))
	res, err := r.RunJSON(ctx, Input{WorkDir: ws, Prompt: "Reply with exactly this word and nothing else: PONG"})
	if err != nil {
		t.Fatalf("run in sandbox: %v", err)
	}
	if !strings.Contains(res.ResultText, "PONG") {
		t.Fatalf("result %q", res.ResultText)
	}

	// Same VM, a shell instead of claude: the key must not be anywhere.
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
		t.Fatal("API key visible inside the VM")
	}
	if !strings.Contains(out.String(), "ANTHROPIC_API_KEY=sk-ant-placeholder-sbx-injects") {
		t.Errorf("placeholder not in the VM environment:\n%s", out.String())
	}
}
