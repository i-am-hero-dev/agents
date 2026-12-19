package transport

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/i-am-hero-dev/agents/gateway"
)

// AppleSandbox runs every claude invocation in a fresh container of Apple's
// `container` runtime (https://github.com/apple/container): one lightweight VM
// per container, so the isolation boundary is a hypervisor, not a shared
// kernel. It builds the same hardened run as DockerSandbox from the same
// Sandbox spec, as a plain `container run --rm -i ...` command:
//
//   - root filesystem read-only, tmpfs /tmp and $HOME, all capabilities
//     dropped, an init process, cpu/memory caps, a non-root user; only the
//     workspace and the listed mounts are seen (read-only unless Writable).
//   - NetNone: --network none, no interface at all. NetOpen: the default
//     (NAT) network.
//   - NetAllow, or any Routes: the container sits on a host-only ("internal")
//     network with no route out, whose only other member is the gateway
//     container (see the gateway package), which is also on the default
//     network. The agent gets no DNS, and before it starts, as root, its
//     routing table is cut down to the single route to the gateway, then
//     privileges are dropped. That second step is what keeps the agent off the
//     host: Apple's host-only network puts the host itself on the network
//     (the vmnet bridge), so without it every service the host listens on at
//     0.0.0.0 would be reachable. It needs `ip` and `setpriv` in the image;
//     if either is missing the run fails closed, it never starts open.
//
// Differences from DockerSandbox, all forced by the runtime: no pids limit
// (--ulimit nproc is used, which is per user), no no-new-privileges flag, no
// swap setting, whole CPUs only (rounded up), a gateway addressed by IP (user
// networks have no name resolution for containers).
//
// The network and gateway are kept per sandbox Name and reused; Down removes
// them. The agent container is removed when it exits, or by Terminate.
//
// Concurrent runs of one sandbox from one process are safe; from several
// processes, call Up once first.
type AppleSandbox struct {
	Sandbox Sandbox

	// Routes are the gateway's secret-injecting routes (see AnthropicRoute).
	Routes []GatewayRoute
	// Forwards are plain TCP pipes through the gateway to services the
	// caller names (e.g. a test database on the host). The agent reaches
	// each at the gateway's IP and Port, given to it as
	// SANDBOX_FWD_<NAME>=<ip>:<port> (name upper-cased, "-" → "_"). The
	// agent still has only its one route, to the gateway. Needs NetAllow.
	Forwards []TCPForward
	// GatewayPublicOnly makes the gateway refuse to connect to addresses that
	// are not public, checked at connect time (DNS rebinding). Off by default:
	// an upstream may be a local service.
	GatewayPublicOnly bool
	// GatewayImage runs the gateway. It must be in the `container` image store:
	// `container build -f gateway/Dockerfile -t agents/gateway:dev .`
	// Required when the sandbox uses NetAllow or Routes.
	GatewayImage string
	// Container is the `container` binary (default "container").
	Container string

	// ready waits until the gateway at addr accepts connections; tests replace it.
	ready func(ctx context.Context, addr string) error
	// probe checks that the gateway at addr can reach target (host:port); tests replace it.
	probe func(ctx context.Context, addr, target string) error
}

// appleNameMax keeps "<name>-gw" within the 63 characters a container ID may have.
const appleNameMax = 56

var appleUpMu sync.Mutex

// appleReadyTimeout is how long Up waits for a started gateway to listen.
var appleReadyTimeout = 15 * time.Second

// appleProbeTimeout bounds the gateway egress probe in Up.
var appleProbeTimeout = 20 * time.Second

var numericUser = regexp.MustCompile(`^[0-9]+(:[0-9]+)?$`)

var (
	_ Transport  = AppleSandbox{}
	_ Terminator = AppleSandbox{}
)

func (a AppleSandbox) bin() string {
	if a.Container == "" {
		return "container"
	}
	return a.Container
}

func (a AppleSandbox) needsGateway(s Sandbox) bool {
	return s.Network.Mode == NetAllow || len(a.Routes) > 0 || len(a.Forwards) > 0
}

func (a AppleSandbox) netName(s Sandbox) string { return s.Name + "-net" }
func (a AppleSandbox) gwName(s Sandbox) string  { return s.Name + "-gw" }

// runName is the container name of one run; Terminate derives the same name.
func appleRunName(runID string) string { return "cag-" + runID }

// spec returns the normalized sandbox or the first configuration error.
func (a AppleSandbox) spec() (Sandbox, error) {
	s, err := a.Sandbox.Normalize()
	if err != nil {
		return s, err
	}
	bad := func(format string, v ...any) (Sandbox, error) {
		return s, fmt.Errorf("%w: "+format, append([]any{ErrSandbox}, v...)...)
	}
	if len(s.Name) > appleNameMax {
		return bad("name %q: the apple backend allows at most %d characters", s.Name, appleNameMax)
	}
	if a.needsGateway(s) && s.Network.Mode != NetAllow {
		return bad("gateway routes need network mode %q (got %q)", NetAllow, s.Network.Mode)
	}
	if a.needsGateway(s) && a.GatewayImage == "" {
		return bad("GatewayImage is required for an allow-list or routes")
	}
	if err := gateway.CheckForwards(a.Forwards); err != nil {
		return bad("%v", err)
	}
	for _, f := range a.Forwards {
		if strconv.Itoa(f.Port) == GatewayPort {
			return bad("forward %q: port %d is the gateway's own", f.Name, f.Port)
		}
	}
	if a.needsGateway(s) && !numericUser.MatchString(s.User) {
		// The lock-down wrapper drops root with setpriv, which needs ids.
		return bad("user %q: with an allow-list the user must be numeric uid or uid:gid", s.User)
	}
	for _, m := range append([]Mount{s.WorkspaceMount()}, s.Mounts...) {
		// -v splits on ':'. A path with one cannot be expressed safely.
		if strings.Contains(m.HostPath, ":") || strings.Contains(m.Target, ":") {
			return bad("mount %q -> %q: ':' in a path is not supported by the apple backend", m.HostPath, m.Target)
		}
	}
	return s, nil
}

// exec runs the container CLI to completion and returns stdout, stderr.
func (a AppleSandbox) exec(ctx context.Context, env []string, args ...string) (string, string, error) {
	//nolint:gosec // the binary is trusted config; args are built here.
	cmd := exec.Command(a.bin(), args...)
	cmd.Env = append(os.Environ(), env...)
	so, se, err := runBounded(ctx, cmd)
	return string(so), strings.TrimSpace(string(se)), err
}

// containerInfo is the part of `container inspect` this backend reads.
type containerInfo struct {
	Configuration struct {
		Labels map[string]string `json:"labels"`
	} `json:"configuration"`
	Status struct {
		State    string `json:"state"`
		Networks []struct {
			Network     string `json:"network"`
			IPv4Address string `json:"ipv4Address"`
		} `json:"networks"`
	} `json:"status"`
}

// inspect returns nil, nil when the container does not exist.
func (a AppleSandbox) inspect(ctx context.Context, name string) (*containerInfo, error) {
	out, se, err := a.exec(ctx, nil, "inspect", name)
	if err != nil {
		if strings.Contains(se, "not found") {
			return nil, nil
		}
		return nil, fmt.Errorf("container inspect %s: %w: %s", name, err, se)
	}
	var infos []containerInfo
	if err := json.Unmarshal([]byte(out), &infos); err != nil || len(infos) != 1 {
		return nil, fmt.Errorf("container inspect %s: unexpected output %q", name, out)
	}
	return &infos[0], nil
}

// ip is the container's IPv4 address on a network.
func (c *containerInfo) ip(network string) string {
	for _, n := range c.Status.Networks {
		if n.Network == network {
			ip, _, _ := strings.Cut(n.IPv4Address, "/")
			return ip
		}
	}
	return ""
}

const labelCfg = "cag.cfg"

// gatewayCfg identifies what the gateway was started with, so a changed
// allow-list, route (or secret) or image replaces the gateway instead of
// silently reusing the old one. A hash, so the label does not carry secrets.
func (a AppleSandbox) gatewayCfg(s Sandbox) string {
	b, _ := json.Marshal([]any{a.GatewayImage, s.Network.Allow, a.Routes, a.Forwards, a.GatewayPublicOnly})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// Up creates the sandbox's network and gateway if they are missing, and
// replaces the gateway if its configuration changed. Command calls it; call it
// yourself to pay the cost before the first run. It does nothing for NetNone
// and NetOpen without routes.
func (a AppleSandbox) Up(ctx context.Context) error {
	_, err := a.up(ctx)
	return err
}

// up returns the gateway's IP on the sandbox network ("" when none is needed).
func (a AppleSandbox) up(ctx context.Context) (string, error) {
	s, err := a.spec()
	if err != nil {
		return "", err
	}
	if !a.needsGateway(s) {
		return "", nil
	}
	appleUpMu.Lock()
	defer appleUpMu.Unlock()

	netName := a.netName(s)
	if _, se, err := a.exec(ctx, nil, "network", "create", "--internal", "--label", labelSandbox+"="+s.Name, netName); err != nil &&
		!strings.Contains(se, "already exists") {
		return "", fmt.Errorf("sandbox network: %w: %s", err, se)
	}

	gw := a.gwName(s)
	cfg := a.gatewayCfg(s)
	info, err := a.inspect(ctx, gw)
	if err != nil {
		return "", err
	}
	if info != nil && info.Configuration.Labels[labelCfg] != cfg {
		if _, se, err := a.exec(ctx, nil, "rm", "-f", gw); err != nil {
			return "", fmt.Errorf("sandbox gateway replace: %w: %s", err, se)
		}
		info = nil
	}
	switch {
	case info == nil:
		if _, se, err := a.exec(ctx, nil, "image", "inspect", a.GatewayImage); err != nil {
			return "", fmt.Errorf("sandbox gateway image %q is not in the container image store (build it: container build -f gateway/Dockerfile -t %s .): %w: %s",
				a.GatewayImage, a.GatewayImage, err, se)
		}
		routes, _ := json.Marshal(a.Routes)
		args := []string{"run", "-d", "--progress", "none", "--name", gw,
			"--label", labelSandbox + "=" + s.Name, "--label", labelRole + "=gateway", "--label", labelCfg + "=" + cfg,
			"--network", "default", "--network", netName,
			"--read-only", "--cap-drop", "ALL", "-u", "65532", "--cpus", "1", "-m", "256M",
			"-e", "GATEWAY_ADDR=:" + GatewayPort,
			"-e", "GATEWAY_ALLOW=" + strings.Join(s.Network.Allow, ","),
			"-e", "GATEWAY_ROUTES", // value via the environment, not argv: it holds secrets
			"-e", "GATEWAY_FORWARDS",
			"-e", "GATEWAY_PUBLIC_ONLY=" + publicOnlyEnv(a.GatewayPublicOnly),
			a.GatewayImage}
		fwds, _ := json.Marshal(a.Forwards)
		if _, se, err := a.exec(ctx, []string{"GATEWAY_ROUTES=" + string(routes), "GATEWAY_FORWARDS=" + string(fwds)}, args...); err != nil {
			return "", fmt.Errorf("sandbox gateway: %w: %s", err, se)
		}
	case info.Status.State != "running":
		if _, se, err := a.exec(ctx, nil, "start", gw); err != nil {
			return "", fmt.Errorf("sandbox gateway start: %w: %s", err, se)
		}
	}

	// A restarted gateway may get a new address, so read it every time.
	info, err = a.inspect(ctx, gw)
	if err != nil {
		return "", err
	}
	if info == nil {
		return "", fmt.Errorf("sandbox gateway %s vanished after start", gw)
	}
	ip := info.ip(netName)
	if checkIP(ip) != nil {
		return "", fmt.Errorf("sandbox gateway %s has no address on %s", gw, netName)
	}
	ready := a.ready
	if ready == nil {
		ready = waitListening
	}
	addr := net.JoinHostPort(ip, GatewayPort)
	if err := ready(ctx, addr); err != nil {
		return "", err
	}
	probe := a.probe
	if probe == nil {
		probe = probeEgress
	}
	if target := probeTarget(s.Network.Allow); target != "" {
		if err := probe(ctx, addr, target); err != nil {
			return "", err
		}
	}
	return ip, nil
}

// probeTarget is the first allow-list entry that names one host (no wildcard),
// as host:port (443 when the entry has no port); "" if there is none.
func probeTarget(allow []string) string {
	for _, h := range allow {
		if strings.HasPrefix(h, "*.") {
			continue
		}
		if _, _, err := net.SplitHostPort(h); err != nil {
			h = net.JoinHostPort(h, "443")
		}
		return h
	}
	return ""
}

// probeEgress asks the gateway to open a CONNECT tunnel to target. The gateway
// answers 200 only after it has connected upstream, so this proves the gateway
// itself has a working way out. If the default network's NAT is gone (seen with
// Apple's vmnet after host-only networks come and go), it says how to recover
// instead of letting every agent request hang.
func probeEgress(ctx context.Context, addr, target string) error {
	fail := func(err error) error {
		return fmt.Errorf("sandbox gateway at %s cannot reach %s (%w). The container runtime's default network may have lost its NAT; try: container system stop && container system start", addr, target, err)
	}
	var d net.Dialer
	dctx, cancel := context.WithTimeout(ctx, appleProbeTimeout)
	defer cancel()
	c, err := d.DialContext(dctx, "tcp", addr)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(appleProbeTimeout))
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return fail(err)
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return fail(err)
	}
	if !strings.Contains(line, " 200 ") {
		return fail(fmt.Errorf("gateway answered %q", strings.TrimSpace(line)))
	}
	return nil
}

func checkIP(s string) error {
	if net.ParseIP(s) == nil {
		return fmt.Errorf("bad ip %q", s)
	}
	return nil
}

// waitListening waits until the gateway accepts connections (the host sits on
// the sandbox network, so it can dial it), so the first agent request does not
// race the gateway's start.
func waitListening(ctx context.Context, addr string) error {
	deadline := time.Now().Add(appleReadyTimeout)
	var last error
	for time.Now().Before(deadline) {
		var d net.Dialer
		dctx, cancel := context.WithTimeout(ctx, time.Second)
		c, err := d.DialContext(dctx, "tcp", addr)
		cancel()
		if err == nil {
			_ = c.Close()
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("sandbox gateway at %s not accepting connections: %w", addr, last)
}

// Down removes every container of this sandbox (gateway and any leftover
// runs) and its network. Missing pieces are not an error.
func (a AppleSandbox) Down(ctx context.Context) error {
	s, err := a.Sandbox.Normalize()
	if err != nil {
		return err
	}
	out, se, err := a.exec(ctx, nil, "ls", "-a", "--format", "json")
	if err != nil {
		return fmt.Errorf("container ls: %w: %s", err, se)
	}
	var list []struct {
		ID            string `json:"id"`
		Configuration struct {
			Labels map[string]string `json:"labels"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return fmt.Errorf("container ls: %w", err)
	}
	var errs []error
	for _, c := range list {
		if c.Configuration.Labels[labelSandbox] != s.Name {
			continue
		}
		if _, se, err := a.exec(ctx, nil, "rm", "-f", c.ID); err != nil && !strings.Contains(se, "not found") {
			errs = append(errs, fmt.Errorf("container rm %s: %w: %s", c.ID, err, se))
		}
	}
	if _, se, err := a.exec(ctx, nil, "network", "rm", a.netName(s)); err != nil && !strings.Contains(se, "not found") && !strings.Contains(se, "failed to delete") {
		errs = append(errs, fmt.Errorf("network rm: %w: %s", err, se))
	}
	return errors.Join(errs...)
}

// lockdownScript runs as root inside the agent's VM before the agent starts.
// The agent command is "$@" after the working directory ($1). It fails closed:
// any failing step stops the run. Only the route to the gateway is kept (no
// default route, no route to the host on the vmnet bridge, no IPv6), then root
// is dropped for good: no capabilities, no way to get them back (no_new_privs).
//
// While it is root it must not run anything the agent could have planted: the
// working directory is the writable workspace and the image's PATH may contain
// "." or relative entries. So PATH is fixed and cwd is / for ip and setpriv; the
// image's PATH and the workspace are restored only after privileges are gone.
const lockdownScript = `set -e
O=$PATH
PATH=/usr/sbin:/usr/bin:/sbin:/bin
cd /
ip route flush dev eth0
ip route add %[1]s/32 dev eth0
ip -6 route flush dev eth0 2>/dev/null || true
W=$1; shift
exec setpriv --reuid=%[2]s --regid=%[3]s --clear-groups --bounding-set=-all --inh-caps=-all --no-new-privs -- sh -c 'cd "$1" && PATH=$2 && shift 2 && exec "$@"' sh "$W" "$O" "$@"`

// cloneScript: private clone of the read-only checkout, then run the command.
// $0 = source, $1 = target, the rest ($2...) is the command.
const cloneScript = `git clone -q "$0" "$1" && cd "$1" && shift && exec "$@"`

// runArgv builds the `container run` argument list for one run (without the
// binary name) and the "KEY=VALUE" pairs the client process must carry in its
// environment: those variables are passed with `-e KEY` so their values (keys,
// tokens) never show up in an argv.
func (a AppleSandbox) runArgv(s Sandbox, args []string, opt CommandOpts, runID, gatewayIP string) (argv, inherit []string, err error) {
	if !validID.MatchString(runID) {
		return nil, nil, fmt.Errorf("%w: invalid run id %q", ErrSandbox, runID)
	}
	if a.needsGateway(s) && checkIP(gatewayIP) != nil {
		return nil, nil, fmt.Errorf("%w: gateway address %q", ErrSandbox, gatewayIP)
	}
	cpus := int(math.Ceil(s.CPUs))
	argv = []string{"run", "--rm", "-i", "--progress", "none",
		"--name", appleRunName(runID),
		"--label", labelSandbox + "=" + s.Name, "--label", labelRole + "=agent", "--label", labelRun + "=" + runID,
		"--read-only", "--init", "--cap-drop", "ALL",
		"--cpus", strconv.Itoa(cpus), "-m", strconv.Itoa(s.MemoryMB) + "M",
		"--ulimit", "nproc=" + strconv.Itoa(s.PIDs),
		"--tmpfs", "/tmp", "--tmpfs", agentHome,
	}
	for _, m := range append([]Mount{s.WorkspaceMount()}, s.Mounts...) {
		v := m.HostPath + ":" + m.Target
		if !m.Writable {
			v += ":ro"
		}
		argv = append(argv, "-v", v)
	}

	env := []string{"HOME=" + agentHome}
	user := s.User
	lock := false
	switch {
	case a.needsGateway(s):
		argv = append(argv, "--network", a.netName(s), "--no-dns")
		proxy := "http://" + net.JoinHostPort(gatewayIP, GatewayPort)
		env = append(env, "HTTPS_PROXY="+proxy, "https_proxy="+proxy, "HTTP_PROXY="+proxy, "http_proxy="+proxy,
			"NO_PROXY="+gatewayIP, "no_proxy="+gatewayIP)
		for _, f := range a.Forwards {
			env = append(env, ForwardEnv(f.Name)+"="+net.JoinHostPort(gatewayIP, strconv.Itoa(f.Port)))
		}
		for _, r := range a.Routes {
			if r.Name == "anthropic" {
				env = append(env, "ANTHROPIC_BASE_URL="+proxy+"/r/anthropic",
					"ANTHROPIC_API_KEY=sk-ant-placeholder-gateway-injects")
			}
		}
		// Start as root with just enough capability to cut the routes and to
		// drop privileges; lockdownScript removes all of it.
		lock = true
		user = "0"
		argv = append(argv, "--cap-add", "NET_ADMIN", "--cap-add", "SETUID", "--cap-add", "SETGID", "--cap-add", "SETPCAP")
	case s.Network.Mode == NetOpen:
		// the default network
	default:
		argv = append(argv, "--network", "none", "--no-dns")
	}
	env = append(env, s.Env...)
	for _, kv := range env {
		argv = append(argv, "-e", kv)
	}

	// Values that may be secret: by name only in argv.
	for _, name := range s.Secrets {
		if v, ok := os.LookupEnv(name); ok {
			inherit = append(inherit, name+"="+v)
		}
	}
	inherit = append(inherit, withRunEnv(CommandOpts{Env: opt.Env, RunID: runID})...)
	for _, kv := range inherit {
		name, _, _ := strings.Cut(kv, "=")
		argv = append(argv, "-e", name)
	}

	workDir := s.WorkDir()
	if opt.WorkDir != "" && s.Workspace.Mode == WorkspaceBind {
		workDir = opt.WorkDir
	}
	args = append([]string(nil), strictMCP(s.Binary, args)...) // a copy: rewritten below
	if lock {
		// The agent has no DNS here, so "gateway" (as in GatewayURL, e.g. an
		// --mcp-config from MCPRoutes) does not resolve: point it at the IP.
		named := "http://" + net.JoinHostPort(GatewayHost, GatewayPort)
		byIP := "http://" + net.JoinHostPort(gatewayIP, GatewayPort)
		for i, a := range args {
			args[i] = strings.ReplaceAll(a, named, byIP)
		}
	}
	cmd := append([]string{s.Binary}, args...)
	var entry []string
	if s.Workspace.Mode == WorkspaceClone {
		cmd = append([]string{"sh", "-c", cloneScript, CloneSource, workDir}, cmd...)
		workDir = agentHome
	}
	if lock {
		uid, gid, _ := strings.Cut(s.User, ":")
		if gid == "" {
			gid = uid
		}
		entry = append([]string{"-c", fmt.Sprintf(lockdownScript, gatewayIP, uid, gid), "sh", workDir}, cmd...)
		argv = append(argv, "--entrypoint", "sh")
		cmd = nil
	} else if s.Workspace.Mode == WorkspaceClone {
		argv = append(argv, "--entrypoint", cmd[0])
		entry, cmd = cmd[1:], nil
	}
	argv = append(argv, "-u", user, "-w", workDir, s.Image)
	argv = append(argv, entry...)
	argv = append(argv, cmd...)
	return argv, inherit, nil
}

// Command builds `container run --rm -i ...` for one run, after making sure
// the network and gateway it needs are up. A failure is reported by the
// returned command's Start.
func (a AppleSandbox) Command(ctx context.Context, args []string, opt CommandOpts) *exec.Cmd {
	fail := func(err error) *exec.Cmd { return &exec.Cmd{Path: a.bin(), Err: err} }
	s, err := a.spec()
	if err != nil {
		return fail(err)
	}
	gw, err := a.up(ctx)
	if err != nil {
		return fail(err)
	}
	runID := opt.RunID
	if runID == "" {
		runID = NewRunID()
	}
	argv, inherit, err := a.runArgv(s, args, opt, runID, gw)
	if err != nil {
		return fail(err)
	}
	//nolint:gosec // the binary is trusted config; argv is built by runArgv.
	cmd := exec.Command(a.bin(), argv...)
	cmd.Env = append(os.Environ(), inherit...)
	return cmd
}

// TerminateCommand builds `container stop -t <grace> cag-<id>`.
func (a AppleSandbox) TerminateCommand(id string) (*exec.Cmd, error) {
	if !validID.MatchString(id) {
		return nil, fmt.Errorf("transport: invalid run id %q", id)
	}
	//nolint:gosec // the binary is trusted config; the name is from a validated id.
	return exec.Command(a.bin(), "stop", "-t", strconv.Itoa(TermGrace), appleRunName(id)), nil
}

// Terminate implements Terminator. Killing the local `container run` client
// does not stop the container (it lives in its own VM), and --rm is carried out
// by that client, so a run whose client was killed would stay behind stopped.
// Terminate therefore stops the container (SIGTERM, then SIGKILL after
// TermGrace) and then removes it. A container that is already gone is not an
// error.
func (a AppleSandbox) Terminate(ctx context.Context, id string) error {
	cmd, err := a.TerminateCommand(id)
	if err != nil {
		return err
	}
	stopErr := runTerminate(ctx, cmd, "not found")
	//nolint:gosec // the binary is trusted config; the name is from a validated id.
	rm := exec.Command(a.bin(), "rm", "-f", appleRunName(id))
	return errors.Join(stopErr, runTerminate(ctx, rm, "not found"))
}
