package transport

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeptDockerOrphans(t *testing.T) {
	ctx := context.Background()
	f := newFakeDaemon(t)
	d := fakeSandbox(f, t.TempDir())
	d.Sandbox.Network = Network{Mode: NetAllow, Allow: AnthropicHosts}
	d.GatewayImage = DefaultGatewayImage
	f.images[DefaultGatewayImage] = true
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"+echoScript), 0700))
	t.Setenv("PATH", bin)
	k := kept(t, "")
	inner, err := KeeperTransport(&d, "alice", k.Dir)
	require.NoError(t, err)
	require.Equal(t, "sb", d.Sandbox.Name)
	k.Inner = inner
	p := startKept(t, k)
	require.NoError(t, p.Stdin().Close())
	_, err = io.ReadAll(p.Stdout())
	require.NoError(t, err)
	require.NoError(t, p.Wait())
	ids, err := d.Engine.KeptContainers(ctx, "alice")
	require.NoError(t, err)
	require.Len(t, ids, 2)
	require.NoError(t, d.Engine.RemoveKeptSandbox(ctx, "other"))
	require.NoError(t, d.Engine.RemoveKeptSandbox(ctx, "alice"))
	ids, err = d.Engine.KeptContainers(ctx, "alice")
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Empty(t, f.networks)

	k.Dir = filepath.Join(t.TempDir(), "next")
	k.Launcher = func(context.Context, KeeperLaunch) (StartedKeeper, error) {
		return StartedKeeper{}, errors.New("failed launch")
	}
	_, err = k.Start(ctx, nil, CommandOpts{}, Stdio{})
	require.ErrorContains(t, err, "failed launch")
	ids, err = d.Engine.KeptContainers(ctx, "alice")
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Empty(t, f.networks)
}

func TestKeeperMountBoundary(t *testing.T) {
	ws := t.TempDir()
	d := DockerSandbox{Sandbox: Sandbox{Workspace: Workspace{HostPath: ws}}}
	base := t.TempDir()
	dir := filepath.Join(base, "keeper")
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(base, link))
	require.Error(t, d.checkKeeperDir(filepath.Join(ws, "new", "keeper")))
	for _, p := range []string{base, link, dir, filepath.Join(dir, "sock"), dir + ".log"} {
		d.Sandbox.Mounts = []Mount{{HostPath: p}}
		_, err := KeeperTransport(d, "alice", dir)
		require.Error(t, err, p)
	}
	d.Sandbox.Mounts = []Mount{{HostPath: dir + "-other"}}
	require.NoError(t, d.checkKeeperDir(dir))
	_, err := KeeperTransport(&AppleSandbox{}, "alice", dir)
	require.Error(t, err)
}
