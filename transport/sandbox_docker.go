package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GatewayRoute is one secret-injecting route of the sandbox gateway (see the
// gateway package): /r/<Name>/… → Upstream/…, with Header set to Value. The
// value stays in the gateway container; the agent container never sees it.
type GatewayRoute struct {
	// PinUpstream fixes a trusted route to one startup IP and permits a
	// private destination for this route only, even with GatewayPublicOnly.
	PinUpstream bool   `json:"pinUpstream,omitempty"`
	Name        string `json:"name"`
	Upstream    string `json:"upstream"`
	Header      string `json:"header"`
	Value       string `json:"value"`
}

// AnthropicRoute is the route for the Anthropic API with an API key. With it,
// DockerSandbox points the agent's ANTHROPIC_BASE_URL at the gateway and gives
// it a placeholder key, so the real key never enters the sandbox.
func AnthropicRoute(apiKey string) GatewayRoute {
	return GatewayRoute{Name: "anthropic", Upstream: "https://api.anthropic.com", Header: "x-api-key", Value: apiKey}
}

// Gateway address inside the sandbox network.
const (
	GatewayHost = "gateway"
	GatewayPort = "3128"
)

// GatewayURL is the in-sandbox URL of a gateway route, e.g. for an MCP config.
func GatewayURL(route string) string {
	return "http://" + GatewayHost + ":" + GatewayPort + "/r/" + route
}

// DockerSandbox runs every claude invocation in a fresh, hardened container
// built from a Sandbox spec, through the Docker Engine API (no docker CLI):
//
//   - root filesystem read-only, tmpfs /tmp and $HOME, all capabilities
//     dropped, no-new-privileges, an init process, cpu/memory/pids caps, no
//     swap, non-root user; only the workspace and the listed mounts are seen.
//   - NetNone: no network at all. NetOpen: the default bridge.
//   - NetAllow, or any Routes: the container sits on an internal network
//     (no route out) whose only other member is the gateway container; the
//     gateway is also on the default bridge and lets through only CONNECT to
//     the allow-list and the secret-injecting routes.
//
// The network and the gateway are kept per sandbox Name and reused by later
// runs; Down removes them. The agent container is removed after each run.
type DockerSandbox struct {
	Sandbox Sandbox
	Engine  Engine

	// Routes are the gateway's secret-injecting routes (see AnthropicRoute).
	Routes []GatewayRoute
	// Forwards are plain TCP pipes through the gateway to services the
	// caller names (e.g. a test database published on the Docker host). The
	// agent reaches each at gateway:<Port>, given to it as
	// SANDBOX_FWD_<NAME>. The agent's network still has no other route.
	Forwards []TCPForward
	// GatewayPublicOnly makes the gateway refuse to connect to addresses that
	// are not public, except explicitly pinned routes. Off by default:
	// an upstream may be a local service.
	GatewayPublicOnly bool
	// GatewayImage runs the gateway (build it from gateway/Dockerfile).
	// Required when the sandbox uses NetAllow or Routes.
	GatewayImage string
	// Runtime selects an OCI runtime, e.g. "runsc" (gVisor) or "kata" for a
	// VM boundary; empty is the daemon default (runc).
	Runtime string
}

// DefaultGatewayImage is the tag gateway/Dockerfile builds by convention.
const DefaultGatewayImage = "agents/gateway:dev"

const (
	labelSandbox = "cag.sandbox"
	labelRole    = "cag.role"
	labelRun     = "cag.run"
	agentHome    = "/home/agent"
)

// Command is not supported: the Engine API has no local command to build.
// Runner and client use Start (DockerSandbox is a Starter).
func (d DockerSandbox) Command(context.Context, []string, CommandOpts) *exec.Cmd {
	return exec.Command("false") //nolint:gosec // constant
}

func (d DockerSandbox) needsGateway(s Sandbox) bool {
	return s.Network.Mode == NetAllow || len(d.Routes) > 0 || len(d.Forwards) > 0
}

func (d DockerSandbox) netName(s Sandbox) string { return s.Name + "-net" }
func (d DockerSandbox) gwName(s Sandbox) string  { return s.Name + "-gw" }

// spec returns the normalized sandbox or the first configuration error.
func (d DockerSandbox) spec() (Sandbox, error) {
	s, err := d.Sandbox.Normalize()
	if err != nil {
		return s, err
	}
	if d.needsGateway(s) && s.Network.Mode != NetAllow {
		return s, fmt.Errorf("%w: gateway routes need network mode %q (got %q)", ErrSandbox, NetAllow, s.Network.Mode)
	}
	if d.needsGateway(s) && d.GatewayImage == "" {
		return s, fmt.Errorf("%w: GatewayImage is required for an allow-list or routes", ErrSandbox)
	}
	if err := checkDockerForwards(d.Forwards); err != nil {
		return s, err
	}
	return s, nil
}

// Up creates the sandbox's network and gateway if they are missing. Start
// calls it; call it yourself to pay the cost before the first run.
func (d DockerSandbox) Up(ctx context.Context) error {
	s, err := d.spec()
	if err != nil {
		return err
	}
	if err := d.Engine.EnsureImage(ctx, s.Image); err != nil {
		return err
	}
	if !d.needsGateway(s) {
		return nil
	}
	if _, err := d.Engine.CreateNetwork(ctx, NetworkSpec{Name: d.netName(s), Internal: true,
		Labels: map[string]string{labelSandbox: s.Name}}); err != nil {
		return fmt.Errorf("sandbox network: %w", err)
	}
	cfg := d.gatewayCfg(s)
	ids, err := d.currentGateway(ctx, s, cfg)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		// Reuse it; a stopped one (daemon restart) is started again.
		if err := d.Engine.StartContainer(ctx, ids[0]); err != nil && !isNotModified(err) {
			return fmt.Errorf("sandbox gateway start: %w", err)
		}
		return nil
	}
	routes, _ := json.Marshal(d.Routes)
	fwds, _ := json.Marshal(d.Forwards)
	gw := ContainerSpec{
		Image: d.GatewayImage,
		Env: []string{
			"GATEWAY_ADDR=:" + GatewayPort,
			"GATEWAY_ALLOW=" + strings.Join(s.Network.Allow, ","),
			"GATEWAY_ROUTES=" + string(routes),
			"GATEWAY_FORWARDS=" + string(fwds),
			"GATEWAY_PUBLIC_ONLY=" + publicOnlyEnv(d.GatewayPublicOnly),
		},
		User:   "65532",
		Labels: map[string]string{labelSandbox: s.Name, labelRole: "gateway", labelCfg: cfg},
		HostConfig: HostConfig{
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			NetworkMode:    "bridge",
			Memory:         128 << 20,
			MemorySwap:     128 << 20,
			PidsLimit:      256,
			NanoCPUs:       500_000_000,
			Init:           true,
		},
	}
	if err := d.Engine.EnsureImage(ctx, d.GatewayImage); err != nil {
		return err
	}
	id, err := d.Engine.CreateContainer(ctx, d.gwName(s), gw)
	if err != nil {
		return fmt.Errorf("sandbox gateway: %w", err)
	}
	if err := d.Engine.ConnectNetwork(ctx, d.netName(s), id, GatewayHost); err != nil {
		_ = d.Engine.RemoveContainer(ctx, id)
		return fmt.Errorf("sandbox gateway network: %w", err)
	}
	if err := d.Engine.StartContainer(ctx, id); err != nil {
		_ = d.Engine.RemoveContainer(ctx, id)
		return fmt.Errorf("sandbox gateway start: %w", err)
	}
	return nil
}

func isNotModified(err error) bool {
	var ee *EngineError
	return errors.As(err, &ee) && ee.Status == 304
}

// Down removes every container of this sandbox (gateway and any leftover
// runs) and its network.
func (d DockerSandbox) Down(ctx context.Context) error {
	s, err := d.Sandbox.Normalize()
	if err != nil {
		return err
	}
	return d.Engine.removeSandbox(ctx, s.Name)
}

func (e Engine) removeSandbox(ctx context.Context, name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid sandbox name %q", name)
	}
	ids, err := e.ListContainers(ctx, map[string]string{labelSandbox: name})
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, e.RemoveContainer(ctx, id))
	}
	errs = append(errs, e.RemoveNetwork(ctx, name+"-net"))
	return errors.Join(errs...)
}

// agentSpec builds the hardened container for one run.
func (d DockerSandbox) agentSpec(s Sandbox, args []string, opt CommandOpts, runID string) ContainerSpec {
	uid, _, _ := strings.Cut(s.User, ":")
	home := "rw,nosuid,nodev,size=1g,mode=0700"
	if _, err := strconv.Atoi(uid); err == nil {
		home += ",uid=" + uid
	}
	// /tmp allows exec: Docker mounts a tmpfs noexec by default, and `go test`
	// (like other toolchains) builds its test binary there and runs it.
	hc := HostConfig{
		Tmpfs:          map[string]string{"/tmp": "rw,exec,nosuid,nodev,size=512m", agentHome: home},
		ReadonlyRootfs: true,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		NanoCPUs:       int64(s.CPUs * 1e9),
		Memory:         int64(s.MemoryMB) << 20,
		MemorySwap:     int64(s.MemoryMB) << 20,
		PidsLimit:      int64(s.PIDs),
		Init:           true,
		Runtime:        d.Runtime,
	}
	for _, m := range append([]Mount{s.WorkspaceMount()}, s.Mounts...) {
		b := m.HostPath + ":" + m.Target
		if !m.Writable {
			b += ":ro"
		}
		hc.Binds = append(hc.Binds, b)
	}
	env := []string{"HOME=" + agentHome}
	switch {
	case d.needsGateway(s):
		hc.NetworkMode = d.netName(s)
		proxy := "http://" + GatewayHost + ":" + GatewayPort
		env = append(env, "HTTPS_PROXY="+proxy, "https_proxy="+proxy, "HTTP_PROXY="+proxy, "http_proxy="+proxy,
			"NO_PROXY="+GatewayHost, "no_proxy="+GatewayHost)
		for _, f := range d.Forwards {
			env = append(env, ForwardEnv(f.Name)+"="+GatewayHost+":"+strconv.Itoa(f.Port))
		}
		for _, r := range d.Routes {
			if r.Name == "anthropic" {
				env = append(env, "ANTHROPIC_BASE_URL="+GatewayURL("anthropic"),
					"ANTHROPIC_API_KEY=sk-ant-placeholder-gateway-injects")
			}
		}
	case s.Network.Mode == NetOpen:
		hc.NetworkMode = "bridge"
	default:
		hc.NetworkMode = "none"
	}
	env = append(env, s.Env...)
	for _, name := range s.Secrets {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	env = append(env, withRunEnv(CommandOpts{Env: opt.Env, RunID: runID})...)

	workDir := s.WorkDir()
	if opt.WorkDir != "" && s.Workspace.Mode == WorkspaceBind {
		workDir = opt.WorkDir
	}
	cmd := append([]string{s.Binary}, strictMCP(s.Binary, args)...)
	entry := []string(nil)
	if s.Workspace.Mode == WorkspaceClone {
		// Private clone of the read-only host checkout; work leaves by push.
		entry = []string{"sh", "-c",
			`git clone -q "$0" "$1" && cd "$1" && shift && exec "$@"`, CloneSource, workDir}
		workDir = agentHome
	}
	return ContainerSpec{
		Image:        s.Image,
		Entrypoint:   entry,
		Cmd:          cmd,
		Env:          env,
		User:         s.User,
		WorkingDir:   workDir,
		Labels:       map[string]string{labelSandbox: s.Name, labelRole: "agent", labelRun: runID},
		OpenStdin:    true,
		StdinOnce:    true,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		HostConfig:   hc,
	}
}

func (d DockerSandbox) createAgent(ctx context.Context, args []string, opt CommandOpts) (string, error) {
	s, err := d.spec()
	if err != nil {
		return "", err
	}
	if err := d.Up(ctx); err != nil {
		return "", err
	}
	runID := opt.RunID
	if runID == "" {
		runID = NewRunID()
	}
	cctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	id, err := d.Engine.CreateContainer(cctx, s.Name+"-"+runID, d.agentSpec(s, args, opt, runID))
	if err != nil {
		return "", fmt.Errorf("sandbox container: %w", err)
	}
	return id, nil
}

// Start creates the run's container, attaches its stdio, starts it, and
// returns it as a Process. The container is removed when Wait returns.
func (d DockerSandbox) Start(ctx context.Context, args []string, opt CommandOpts, stdio Stdio) (Process, error) {
	id, err := d.createAgent(ctx, args, opt)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	p := &engineProcess{e: d.Engine, id: id, exited: make(chan struct{})}
	fail := func(err error) (Process, error) {
		rctx, rcancel := context.WithTimeout(context.Background(), engineTimeout)
		defer rcancel()
		_ = d.Engine.RemoveContainer(rctx, id)
		return nil, err
	}

	out := stdio.Stdout
	if out == nil {
		pr, pw := io.Pipe()
		p.stdout, p.stdoutW, out = pr, pw, pw
	}
	a, err := d.Engine.Attach(cctx, id, out, stdio.Stderr)
	if err != nil {
		return fail(err)
	}
	p.attach = a
	go func() {
		<-a.Done()
		if p.stdoutW != nil {
			_ = p.stdoutW.CloseWithError(a.Err())
		}
	}()

	// Wait is armed before start so a fast exit is not missed.
	waitReady := make(chan struct{})
	go func() {
		close(waitReady)
		p.code, p.waitErr = d.Engine.WaitContainer(context.Background(), id, "next-exit")
		close(p.exited)
	}()
	<-waitReady
	if err := d.Engine.StartContainer(cctx, id); err != nil {
		_ = a.Close()
		return fail(fmt.Errorf("sandbox start: %w", err))
	}

	if stdio.Stdin != nil {
		go func() {
			_, _ = io.Copy(a, stdio.Stdin)
			_ = a.CloseWrite()
		}()
	} else {
		p.stdin = attachStdin{a}
	}
	return p, nil
}

// attachStdin makes Close end the container's stdin (not the whole stream).
type attachStdin struct{ a *AttachConn }

func (s attachStdin) Write(p []byte) (int, error) { return s.a.Write(p) }
func (s attachStdin) Close() error                { return s.a.CloseWrite() }

// engineProcess is a Process over one Engine API container.
type engineProcess struct {
	e       Engine
	id      string
	attach  *AttachConn
	stdin   io.WriteCloser
	stdout  io.Reader
	stdoutW *io.PipeWriter

	exited  chan struct{}
	code    int
	waitErr error

	waitOnce sync.Once
	err      error
}

func (p *engineProcess) Stdin() io.WriteCloser   { return p.stdin }
func (p *engineProcess) Stdout() io.Reader       { return p.stdout }
func (p *engineProcess) State() *os.ProcessState { return nil }

// Wait waits for the container to exit and its output to drain, then removes it.
func (p *engineProcess) Wait() error {
	p.waitOnce.Do(func() {
		<-p.exited
		select {
		case <-p.attach.Done():
		case <-time.After(5 * time.Second):
			// The daemon normally ends the stream at exit; do not hang if not.
		}
		_ = p.attach.Close()
		ctx, cancel := context.WithTimeout(context.Background(), engineTimeout)
		defer cancel()
		_ = p.e.RemoveContainer(ctx, p.id)
		switch {
		case p.waitErr != nil:
			p.err = p.waitErr
		case p.code != 0:
			p.err = &ContainerExitError{Code: p.code}
		}
	})
	return p.err
}

// Stop sends SIGTERM (the init process forwards it to claude), then SIGKILL
// if done has not closed within grace.
func (p *engineProcess) Stop(grace time.Duration, done <-chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), engineTimeout)
	defer cancel()
	_ = p.e.KillContainer(ctx, p.id, "SIGTERM")
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-done:
	case <-p.exited:
	case <-t.C:
		// A long grace period can outlast the deadline of the first signal.
		killCtx, stop := context.WithTimeout(context.Background(), engineTimeout)
		defer stop()
		_ = p.e.KillContainer(killCtx, p.id, "SIGKILL")
	}
}
