//go:build integration

package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/mcp"
	"github.com/i-am-hero-dev/agents/providers/claude/runner"
	"github.com/i-am-hero-dev/agents/transport"
)

// TestIntegrationDockerReachesToolsServer proves a container can reach the
// in-process tools server on the host via the host.docker.internal mapping —
// the reachability the reverse-tunnel helpers set up. It starts a real tools
// server and, from inside a busybox container, fetches its URL; getting any HTTP
// response back (not "connection refused") proves the container reached it.
func TestIntegrationDockerReachesToolsServer(t *testing.T) {
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker daemon not available")
	}
	_ = exec.Command("docker", "pull", "busybox:latest").Run()

	srv, err := Serve("reach", Tool{Name: "noop", Description: "noop",
		Handler: func(context.Context, json.RawMessage) (string, error) { return "ok", nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	url := "http://host.docker.internal:" + strconv.Itoa(srv.Port()) + "/"
	args := append([]string{"run", "-i", "--rm"}, DockerHostGateway()...)
	args = append(args, "busybox:latest", "sh", "-c", "wget -S -T 5 -O /dev/null "+url+" 2>&1 || true")
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker run: %v (%s)", err, out)
	}
	got := string(out)
	if strings.Contains(strings.ToLower(got), "refused") || strings.Contains(strings.ToLower(got), "bad address") {
		t.Fatalf("container could not reach the host tools server:\n%s", got)
	}
	if !strings.Contains(got, "HTTP/") {
		t.Fatalf("no HTTP response from the tools server (not reached?):\n%s", got)
	}
	t.Logf("container reached host tools server via host.docker.internal (got an HTTP response)")
}

// TestIntegrationAgentInContainerCallsTool: the documented recipe end to end.
// A real claude in a DockerRun container calls an in-process tool through
// ConfigForHost("host.docker.internal"). The reachability test above passes on
// any HTTP reply, a 403 included; this one needs the tool's answer.
func TestIntegrationAgentInContainerCallsTool(t *testing.T) {
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	const image = "agents/agent:2.1.332"
	if exec.Command("docker", "image", "inspect", image).Run() != nil {
		t.Skipf("image %s not built", image)
	}
	srv, err := Serve("facts", Tool{Name: "get_fact", Description: "Returns today's fact.",
		Handler: func(context.Context, json.RawMessage) (string, error) { return "LILAC-17", nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	name, cfg := srv.ConfigForHost("host.docker.internal")
	js, err := mcp.ConfigJSON(map[string]mcp.ServerConfig{name: cfg})
	if err != nil {
		t.Fatal(err)
	}
	// docker run -e NAME takes the value from this process's environment.
	opts := append(DockerHostGateway(), "-e", "ANTHROPIC_API_KEY")
	t.Setenv("ANTHROPIC_API_KEY", key)
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		opts = append(opts, "-e", "ANTHROPIC_BASE_URL")
		t.Setenv("ANTHROPIC_BASE_URL", u)
	}
	tr := transport.DockerRun{Image: image, Options: opts}
	r := runner.New(runner.WithTransport(tr), runner.WithModel("haiku"), runner.WithMaxTurns(4),
		runner.WithTimeout(3*time.Minute), runner.WithToolLockdown(name))
	res, err := r.RunJSON(context.Background(), runner.Input{WorkDir: "/tmp", MCPConfigPath: js,
		Prompt: "Call the get_fact tool and reply with exactly its result and nothing else. If you have no such tool, reply NO-TOOL."})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(res.ResultText, "LILAC-17") {
		t.Fatalf("tool not reached from the container: %q", res.ResultText)
	}
}
