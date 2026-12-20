package transport

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// CanKeep reports whether Keeper can launch this transport.
func CanKeep(t Transport) bool {
	switch t.(type) {
	case AppleSandbox, *AppleSandbox:
		return false
	}
	_, starter := t.(Starter)
	_, docker := dockerSandbox(t)
	return !starter || docker
}

func dockerSandbox(t Transport) (DockerSandbox, bool) {
	switch d := t.(type) {
	case DockerSandbox:
		return d, true
	case *DockerSandbox:
		if d != nil {
			return *d, true
		}
	}
	return DockerSandbox{}, false
}

// KeeperTransport dedicates a Docker sandbox to a session, independent of
// the caller's repository sandbox. Other supported transports pass through.
func KeeperTransport(t Transport, sessionID, dir string) (Transport, error) {
	if !CanKeep(t) {
		return nil, fmt.Errorf("transport: Keeper cannot wrap %T", t)
	}
	if d, ok := dockerSandbox(t); ok {
		d.Sandbox.Name = keptName(sessionID)
		if err := d.checkKeeperDir(dir); err != nil {
			return nil, err
		}
		return d, nil
	}
	return t, nil
}

func keptName(id string) string { return "kept-" + strings.ToLower(id) }

// KeptContainers lists agent and gateway IDs including stopped containers,
// even when the keeper and its journal are gone.
func (e Engine) KeptContainers(ctx context.Context, sessionID string) ([]string, error) {
	return e.ListContainers(ctx, map[string]string{labelSandbox: keptName(sessionID)})
}

// RemoveKeptSandbox removes a session's containers and private network.
// Call only after taking ownership or determining the keeper is gone.
func (e Engine) RemoveKeptSandbox(ctx context.Context, sessionID string) error {
	return e.removeSandbox(ctx, keptName(sessionID))
}

// RemoveIdleKeptSandbox cleans up after an offline agent exit. The caller
// holds the session writer lock. A detached agent may still be running.
func (e Engine) RemoveIdleKeptSandbox(ctx context.Context, sessionID string) error {
	active, err := e.pruneExitedAgents(ctx, keptName(sessionID))
	if err != nil || active {
		return err
	}
	return e.RemoveKeptSandbox(ctx, sessionID)
}

// pruneExitedAgents retains the gateway and network across processes and
// reports whether any agent remains. Delete without force so an agent
// restarted between list and delete cannot be killed.
func (e Engine) pruneExitedAgents(ctx context.Context, name string) (bool, error) {
	agents, err := e.containers(ctx, map[string]string{labelSandbox: name, labelRole: "agent"})
	if err != nil {
		return false, err
	}
	active := false
	for _, agent := range agents {
		if agent.State != "exited" && agent.State != "dead" {
			active = true
			continue
		}
		if err := e.do(ctx, http.MethodDelete, "/containers/"+agent.ID, url.Values{"v": {"1"}}, nil, nil); err != nil && !IsNotFound(err) {
			return false, fmt.Errorf("remove exited agent: %w", err)
		}
	}
	return active, nil
}

// Resolve existing ancestors even when the keeper has yet to create its directory.
func canonicalPath(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var suffix string
	for {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			return filepath.Join(real, suffix), nil
		}
		if !os.IsNotExist(err) || filepath.Dir(p) == p {
			return "", err
		}
		if _, e := os.Lstat(p); !os.IsNotExist(e) {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(p), suffix)
		p = filepath.Dir(p)
	}
}

func (d DockerSandbox) checkKeeperDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("transport: missing keeper directory")
	}
	base, err := canonicalPath(dir)
	if err != nil {
		return err
	}
	for _, m := range append([]Mount{d.Sandbox.WorkspaceMount()}, d.Sandbox.Mounts...) {
		mount, err := canonicalPath(m.HostPath)
		if err != nil {
			return err
		}
		a, b := strings.ToLower(mount), strings.ToLower(base)
		sep := string(filepath.Separator)
		if a == b || a == sep || a == b+".log" ||
			strings.HasPrefix(b, a+sep) || strings.HasPrefix(a, b+sep) {
			return fmt.Errorf("transport: sandbox mount %q overlaps keeper directory", m.HostPath)
		}
	}
	return nil
}

// Only the attached Docker client runs under the keeper. The daemon gets
// the same hardened spec as Start. No keeper files enter the container.
func (d DockerSandbox) keptCommand(ctx context.Context, dir string, args []string, opt CommandOpts) (*exec.Cmd, error) {
	if err := d.checkKeeperDir(dir); err != nil {
		return nil, err
	}
	cli, err := exec.LookPath("docker")
	if err != nil {
		return nil, err
	}
	if _, err := d.spec(); err != nil {
		return nil, err
	}
	if _, err := d.Engine.pruneExitedAgents(ctx, d.Sandbox.Name); err != nil {
		return nil, err
	}
	id, err := d.createAgent(ctx, args, opt)
	if err != nil {
		return nil, err
	}
	return exec.Command(cli, "--host", "unix://"+d.Engine.socket(), "start", "--attach", "--interactive", "--", id), nil
}
