package claudehost

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/internal/fakeapi"
	"github.com/i-am-hero-dev/agents/providers/claude/client"
	"github.com/i-am-hero-dev/agents/transport"
)

const sandboxImage = "agents/agent:2.1.352"

// TestHost_DockerSandboxFlow (scenario S6): a host whose sessions run in the
// Docker sandbox (a fresh hardened container per process, the model reached
// only through the gateway). A session answers a turn; its container is
// killed; the next Send starts a new container with --resume and the agent
// still knows the earlier turn, because the transcripts live in a
// SessionMount. The session's lock sits in that mount, on this machine, and
// refuses a second writer. The "model" is the fake API on this machine, which
// the gateway reaches as host.docker.internal: no request leaves it.
//
// Needs Docker, the agent image (docker build --build-arg
// CLAUDE_CODE_VERSION=2.1.352 -t agents/agent:2.1.352 sandbox/) and
// the gateway image (see transport.DefaultGatewayImage); skips without them.
func TestHost_DockerSandboxFlow(t *testing.T) {
	ctx := context.Background()
	e := transport.Engine{}
	if err := e.Ping(ctx); err != nil {
		t.Skipf("docker: %v", err)
	}
	for _, img := range []string{sandboxImage, transport.DefaultGatewayImage} {
		if ok, err := e.ImageExists(ctx, img); err != nil || !ok {
			t.Skipf("image %s not built (%v)", img, err)
		}
	}
	api := fakeapi.Start(t, memoryModel)
	u, _ := url.Parse(api.URL)
	route := transport.AnthropicRoute("sk-ant-fakeapi-not-a-key")
	route.Upstream = "http://host.docker.internal:" + u.Port()

	ws, _ := filepath.EvalSymlinks(t.TempDir())
	sb := transport.Sandbox{Name: "cagtest-host", Image: sandboxImage, Workspace: transport.Workspace{HostPath: ws},
		Network: transport.Network{Mode: transport.NetAllow, Allow: []string{"nothing.invalid:443"}}} // only the gateway route is used
	m, err := transport.SessionMount(t.TempDir(), sb)
	if err != nil {
		t.Fatal(err)
	}
	sb.Mounts = []transport.Mount{m}
	ds := transport.DockerSandbox{Sandbox: sb, Engine: e, Routes: []transport.GatewayRoute{route}, GatewayImage: transport.DefaultGatewayImage}
	t.Cleanup(func() { _ = ds.Down(context.Background()) })

	if caps := transport.CapabilitiesOf(ds, ws); !caps.Resume || caps.TranscriptDir != m.HostPath {
		t.Fatalf("capabilities = %+v", caps)
	}
	// Without the session mount the host would lose the conversation on
	// every restart: Open says so.
	bare := ds
	bare.Sandbox.Mounts = nil
	if _, err := Open(Config{SessionConfig: client.SessionConfig{Config: client.Config{WorkDir: ws, Transport: bare}}}); !errors.Is(err, agent.ErrUnsupported) {
		t.Fatalf("Open without a session mount: %v", err)
	}

	h := claudeHost(t, host.Config{Open: func(spec host.Spec) (agent.Session, error) {
		return Open(Config{SessionConfig: client.SessionConfig{
			ID: spec.ID, Existing: spec.Existing, // LockDir: next to the transcript, in the mount
			Config: client.Config{Model: spec.Model, MaxTurns: 2, WorkDir: spec.WorkDir, Transport: ds,
				Env: []string{"CLAUDE_CODE_MAX_RETRIES=0"}, StderrFunc: func(l string) { t.Log("stderr:", l) }},
		}})
	}})
	s, err := h.Create(host.Spec{ID: client.NewSessionID(), WorkDir: ws, Model: "haiku"})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	if got, _ := answer(t, h, id, "The code word is OTTER-88. Reply OK."); got != "OK" {
		t.Fatalf("first turn: %q", got)
	}

	// A second writer is refused while the host holds the session.
	if l, err := client.LockSession(m.HostPath, id, "intruder"); !errors.Is(err, client.ErrHeldElsewhere) {
		if l != nil {
			_ = l.Unlock()
		}
		t.Fatalf("second writer: %v", err)
	}

	// Kill the agent's container.
	agents, err := e.ListContainers(ctx, map[string]string{"cag.sandbox": sb.Name, "cag.role": "agent"})
	if err != nil || len(agents) != 1 {
		t.Fatalf("agent containers: %v %v", agents, err)
	}
	if err := e.KillContainer(ctx, agents[0], "KILL"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for s.State() != agent.StateIdle && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if st := s.State(); st != agent.StateIdle {
		t.Fatalf("after the kill the session is %s", st)
	}

	got, evs := answer(t, h, id, "What is the code word?")
	if got != "OTTER-88" || !resumedIn(evs) {
		t.Fatalf("after the kill: answer %q, resumed %v", got, resumedIn(evs))
	}
	again, _ := e.ListContainers(ctx, map[string]string{"cag.sandbox": sb.Name, "cag.role": "agent"})
	if len(again) != 1 || again[0] == agents[0] {
		t.Fatalf("containers after the restart: %v (killed %s)", again, agents[0])
	}
	t.Logf("killed %.12s, resumed in %.12s, the agent remembered OTTER-88; lock in %s", agents[0], again[0], m.HostPath)
}
