//go:build integration

package claudehost

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/i-am-hero-dev/agents/providers/claude/client"
	"github.com/i-am-hero-dev/agents/transport"
	"github.com/stretchr/testify/require"
)

func TestKeeperDockerHostKilledMidTurn(t *testing.T) {
	for _, end := range []string{"Stop", "Remove"} {
		t.Run(end, func(t *testing.T) { dockerRecovery(t, end) })
	}
}

func dockerRecovery(t *testing.T, end string) {
	ctx := context.Background()
	e := transport.Engine{}
	image := os.Getenv("AGENTS_TEST_IMAGE")
	if image == "" {
		image = sandboxImage
	}
	for _, img := range []string{image, transport.DefaultGatewayImage} {
		if ok, err := e.ImageExists(ctx, img); err != nil || !ok {
			t.Skipf("image %s unavailable: %v", img, err)
		}
	}
	id := client.NewSessionID()
	t.Cleanup(func() { require.NoError(t, e.RemoveKeptSandbox(ctx, id)) })
	inspect := func() string {
		network, err := exec.Command("docker", "network", "inspect", "-f", "{{.Id}}", "kept-"+id+"-net").Output()
		require.NoError(t, err)
		ids, err := e.KeptContainers(ctx, id)
		require.NoError(t, err)
		require.Len(t, ids, 2)
		slices.Sort(ids)
		args := []string{"inspect", "-f", "{{.Id}} {{.State.StartedAt}} {{.State.Running}}"}
		out, err := exec.Command("docker", append(args, ids...)...).Output()
		require.NoError(t, err)
		require.NotContains(t, string(out), "false")
		return string(network) + string(out)
	}
	var before string
	hs := keptRunOpt(t, func(hs *hostSetup) {
		hs.ID, hs.kill = id, true
		hs.beforeKill = func() { before = inspect() }
		hs.configure = func(hs *hostSetup, api string) {
			u, err := url.Parse(api)
			require.NoError(t, err)
			route := transport.AnthropicRoute("sk-ant-fakeapi-not-a-key")
			route.Upstream = "http://host.docker.internal:" + u.Port()
			ws, err := filepath.EvalSymlinks(hs.WorkDir)
			require.NoError(t, err)
			hs.WorkDir, hs.Env = ws, []string{"CLAUDE_CODE_MAX_RETRIES=0"}
			sb := transport.Sandbox{Name: "acme", Image: image, Workspace: transport.Workspace{HostPath: ws}, Network: transport.Network{Mode: transport.NetAllow, Allow: []string{"nothing.invalid:443"}}}
			m, err := transport.SessionMount(t.TempDir(), sb)
			require.NoError(t, err)
			sb.Mounts = []transport.Mount{m}
			hs.Docker = &transport.DockerSandbox{Sandbox: sb, Routes: []transport.GatewayRoute{route}, GatewayImage: transport.DefaultGatewayImage}
		}
	})
	finish(t, hs)
	require.Equal(t, before, inspect())
	h := hs.open(t)
	defer h.Shutdown(ctx)
	if end == "Stop" {
		session, err := h.Get(id)
		require.NoError(t, err)
		require.NoError(t, session.Stop(ctx))
	} else {
		require.NoError(t, h.Remove(id))
	}
	ids, err := e.KeptContainers(ctx, id)
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Error(t, exec.Command("docker", "network", "inspect", "kept-"+id+"-net").Run())
}
