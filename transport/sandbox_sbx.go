package transport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// SbxSecret is a credential the sbx proxy injects, so the value never enters
// the microVM. The VM sees only a placeholder in the environment variable Env;
// when a request to one of Hosts carries the placeholder in a header, the
// proxy swaps in the real value (`sbx secret set-custom`). Any header works,
// so x-api-key against an Anthropic-compatible proxy is covered.
//
// The value is read from the host environment variable ValueEnv at Up time and
// handed to sbx on its stdin: it is not in an argv, a kit, or a file.
type SbxSecret struct {
	Env         string   // variable the VM gets, set to Placeholder (e.g. ANTHROPIC_API_KEY)
	Hosts       []string // hosts the proxy substitutes for; must also be allowed by the network policy
	ValueEnv    string   // host environment variable holding the real value
	Placeholder string   // default "cag-placeholder-<Env>"
}

// AnthropicSbxSecret is the SbxSecret for an Anthropic-compatible API at host
// (e.g. "api.anthropic.com", or a proxy host): ANTHROPIC_API_KEY is a
// placeholder inside the VM and the proxy swaps in the value of the host
// variable valueEnv. For a non-default host also set ANTHROPIC_BASE_URL in
// Sandbox.Env.
func AnthropicSbxSecret(host, valueEnv string) SbxSecret {
	return SbxSecret{Env: "ANTHROPIC_API_KEY", Hosts: []string{host}, ValueEnv: valueEnv,
		Placeholder: "sk-ant-placeholder-sbx-injects"}
}

// SbxSandbox runs claude inside a Docker Sandboxes (sbx) microVM built from a
// Sandbox spec. One VM per Name is created by Up, reused by every run (each
// run is an `sbx exec`), and removed by Down.
//
//   - Image, CPUs and MemoryMB become the VM's template and size. sbx has no
//     pids limit; Sandbox.PIDs is not enforced (the VM is the boundary).
//   - The workspace and Mounts are bind mounts at their host paths; read-only
//     is enforced by the mount. WorkspaceClone uses `sbx create --clone`: the
//     VM works on a private clone and the host checkout is read-only.
//   - Network is enforced by sbx's own policy engine: NetNone is a per-sandbox
//     deny of everything, NetAllow is the kit's allow list. A per-sandbox rule
//     cannot widen what the global sbx policy forbids, and cannot narrow it
//     with an allow, so for NetAllow Up checks that the sbx policy really
//     denies a host outside the list and refuses to continue otherwise
//     (`sbx policy init deny-all` or a stricter global policy fixes it).
//   - Secrets are injected by the sbx proxy (see SbxSecret), not a gateway.
//
// The kit spec is written to StateDir, never to the repository.
type SbxSandbox struct {
	Sandbox Sandbox

	// Secrets are proxy-injected credentials (see SbxSecret).
	Secrets []SbxSecret

	// Sbx is the sbx binary (default "sbx").
	Sbx string
	// StateDir holds the generated kit and the fingerprint of the created VM
	// (default: <user cache dir>/agents/sbx).
	StateDir string
	// Pull is sbx's image pull policy: "always", "missing" or "never". Empty
	// takes sbx's default (always for a kit). Use "never" with LoadImage.
	Pull string
}

var (
	sbxNameRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
	sbxImageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)
	// Names the kit runtime reserves for itself.
	sbxReservedEnv = regexp.MustCompile(`^(DASH_.*|SBX_.*|DOCKER_.*|HOME|USER|SHELL|PATH|LD_PRELOAD|LD_LIBRARY_PATH)$`)
)

func (b SbxSandbox) sbxBin() string {
	if b.Sbx == "" {
		return "sbx"
	}
	return b.Sbx
}

func (b SbxSandbox) stateRoot() (string, error) {
	if b.StateDir != "" {
		return b.StateDir, nil
	}
	c, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("%w: no state dir: %v", ErrSandbox, err)
	}
	return filepath.Join(c, "agents", "sbx"), nil
}

// spec validates the sandbox for sbx and returns it normalized.
func (b SbxSandbox) spec() (Sandbox, error) {
	s, err := b.Sandbox.Normalize()
	if err != nil {
		return s, err
	}
	bad := func(format string, a ...any) (Sandbox, error) {
		return Sandbox{}, fmt.Errorf("%w: sbx: "+format, append([]any{ErrSandbox}, a...)...)
	}
	if len(s.Name) < 2 || !sbxNameRe.MatchString(s.Name) {
		return bad("name %q: want 2-63 of a-z 0-9 - . (no underscore)", s.Name)
	}
	if !sbxImageRe.MatchString(s.Image) {
		return bad("image %q", s.Image)
	}
	if s.MemoryMB < 512 {
		return bad("memory %d MB: sbx needs at least 512", s.MemoryMB)
	}
	paths := []string{s.Workspace.HostPath}
	for _, m := range s.Mounts {
		paths = append(paths, m.HostPath, m.Target)
	}
	for _, p := range paths {
		// PATH[:TARGET][:ro] is sbx's mount syntax; a colon would be re-parsed.
		if strings.ContainsAny(p, ":\n\r") {
			return bad("path %q: ':' and newlines are not supported", p)
		}
	}
	for _, e := range s.Env {
		if !utf8.ValidString(e) {
			return bad("env value is not valid UTF-8")
		}
		k, _, _ := strings.Cut(e, "=")
		if len(k) > 128 {
			return bad("env name longer than 128 bytes")
		}
		if sbxReservedEnv.MatchString(k) {
			return bad("env %q is reserved by sbx", k)
		}
	}
	for _, sec := range b.Secrets {
		if !envNameRe.MatchString(sec.Env) || !envNameRe.MatchString(sec.ValueEnv) {
			return bad("secret %q/%q: want environment variable names", sec.Env, sec.ValueEnv)
		}
		if sbxReservedEnv.MatchString(sec.Env) {
			return bad("secret env %q is reserved by sbx", sec.Env)
		}
		if len(sec.Hosts) == 0 {
			return bad("secret %q needs at least one host", sec.Env)
		}
		for _, h := range sec.Hosts {
			if !hostRe.MatchString(h) {
				return bad("secret host %q", h)
			}
		}
		if p := sec.placeholder(); !regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`).MatchString(p) {
			return bad("secret placeholder %q", p)
		}
	}
	switch b.Pull {
	case "", "always", "missing", "never":
	default:
		return bad("pull %q", b.Pull)
	}
	return s, nil
}

func (s SbxSecret) placeholder() string {
	if s.Placeholder != "" {
		return s.Placeholder
	}
	return "cag-placeholder-" + s.Env
}

// workDir is where claude runs in the VM: the workspace at its host path, in
// clone mode too (sbx clones there; the host checkout is at CloneSource).
func sbxWorkDir(s Sandbox) string { return s.Workspace.HostPath }

// yamlQuote renders any string as a YAML double-quoted scalar on one line.
// Quote, backslash and every control or line-separator character is escaped,
// so no value can break out of its line or add a key. v must be valid UTF-8
// (spec checks that).
func yamlQuote(v string) string {
	var w strings.Builder
	w.WriteByte('"')
	for _, r := range v {
		switch {
		case r == '"' || r == '\\':
			w.WriteByte('\\')
			w.WriteRune(r)
		case r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 || r == 0xFEFF:
			fmt.Fprintf(&w, `\u%04X`, r)
		default:
			w.WriteRune(r)
		}
	}
	w.WriteByte('"')
	return w.String()
}

// Kit renders the sbx kit spec (schema v2). Everything that is not a fixed
// word goes through yamlQuote.
func (b SbxSandbox) Kit() (string, error) {
	s, err := b.spec()
	if err != nil {
		return "", err
	}
	var w strings.Builder
	w.WriteString("schemaVersion: \"2\"\nkind: sandbox\n")
	w.WriteString("name: " + yamlQuote(s.Name) + "\n")
	w.WriteString("description: \"agents sandbox (generated; do not edit)\"\n")
	w.WriteString("sandbox:\n  image: " + yamlQuote(s.Image) + "\n")
	// Keep the VM alive; every run is an `sbx exec`.
	w.WriteString("  entrypoint: [\"sleep\", \"infinity\"]\n")
	switch s.Network.Mode {
	case NetAllow:
		w.WriteString("permissions:\n  network:\n    allow:\n")
		for _, h := range s.Network.Allow {
			w.WriteString("      - " + yamlQuote(h) + "\n")
		}
	case NetOpen:
		w.WriteString("permissions:\n  network:\n    allow:\n      - \"**\"\n")
	}
	if len(s.Env) > 0 {
		w.WriteString("environment:\n  variables:\n")
		for _, e := range s.Env {
			k, v, _ := strings.Cut(e, "=")
			w.WriteString("    " + k + ": " + yamlQuote(v) + "\n")
		}
	}
	return w.String(), nil
}

// createArgs is the `sbx create` argv (without the leading --no-input) for
// the kit directory kitDir.
func (b SbxSandbox) createArgs(s Sandbox, kitDir string, denies []string) []string {
	a := []string{"create", "--name", s.Name,
		"--cpus", strconv.Itoa(int(math.Ceil(s.CPUs))),
		"--memory", strconv.Itoa(s.MemoryMB) + "m",
		"--no-progress"}
	if b.Pull != "" {
		a = append(a, "--pull", b.Pull)
	}
	if s.Workspace.Mode == WorkspaceClone {
		a = append(a, "--clone")
	}
	if s.Network.Mode == NetNone {
		// A deny only narrows, so it holds under any global policy.
		a = append(a, "--deny-network", "**")
	}
	for _, d := range denies {
		a = append(a, "--deny-network", d)
	}
	a = append(a, kitDir, s.Workspace.HostPath)
	for _, m := range s.Mounts {
		arg := m.HostPath
		if m.Target != m.HostPath {
			arg += ":" + m.Target
		}
		if !m.Writable {
			arg += ":ro"
		}
		a = append(a, arg)
	}
	return a
}

// fingerprint identifies the VM configuration; a VM created from another one
// is never silently reused.
func (b SbxSandbox) fingerprint(s Sandbox, kit string, create []string) string {
	h := sha256.New()
	h.Write([]byte(kit))
	h.Write([]byte{0})
	h.Write([]byte(strings.Join(create, "\x00")))
	h.Write([]byte{0})
	var secs []string
	for _, sec := range b.Secrets {
		secs = append(secs, sec.Env+"|"+sec.ValueEnv+"|"+sec.placeholder()+"|"+strings.Join(sec.Hosts, ","))
	}
	sort.Strings(secs)
	h.Write([]byte(strings.Join(secs, "\x00")))
	return hex.EncodeToString(h.Sum(nil))
}

// run executes sbx with args (after --no-input, so it never prompts) and
// returns its stdout; a failure carries stderr.
func (b SbxSandbox) run(ctx context.Context, stdin string, args ...string) (string, error) {
	//nolint:gosec // binary is trusted config; args are validated.
	cmd := exec.Command(b.sbxBin(), append([]string{"--no-input"}, args...)...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, se, err := runBounded(ctx, cmd)
	if err != nil {
		msg := strings.TrimSpace(string(se))
		if msg == "" {
			msg = strings.TrimSpace(string(out))
		}
		return string(out), fmt.Errorf("sbx %s: %w: %s", args[0], err, msg)
	}
	return string(out), nil
}

// sbxLocks serialise Up/Down per sandbox name inside this process.
var sbxLocks sync.Map

func lockSbx(name string) func() {
	m, _ := sbxLocks.LoadOrStore(name, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// exists reports whether sbx lists a sandbox of this name.
func (b SbxSandbox) exists(ctx context.Context, name string) (bool, error) {
	out, err := b.run(ctx, "", "ls", "-q")
	if err != nil {
		return false, err
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) == name {
			return true, nil
		}
	}
	return false, nil
}

// Up writes the kit, stores the proxy secrets and creates the VM, or reuses
// it when it was created from the same configuration. Start calls it; call it
// yourself to pay the cost before the first run.
func (b SbxSandbox) Up(ctx context.Context) error {
	s, err := b.spec()
	if err != nil {
		return err
	}
	root, err := b.stateRoot()
	if err != nil {
		return err
	}
	defer lockSbx(s.Name)()

	kit, err := b.Kit()
	if err != nil {
		return err
	}
	dir := filepath.Join(root, s.Name)
	kitDir := filepath.Join(dir, "kit")
	denies, err := b.globalDenies(ctx, s)
	if err != nil {
		return err
	}
	create := b.createArgs(s, kitDir, denies)
	fp := b.fingerprint(s, kit, create)

	have, err := b.exists(ctx, s.Name)
	if err != nil {
		return err
	}
	fpFile := filepath.Join(dir, "fingerprint")
	if have {
		got, _ := os.ReadFile(fpFile)
		if strings.TrimSpace(string(got)) != fp {
			return fmt.Errorf("%w: sbx sandbox %q exists with a different configuration (or was not created by this SDK, or the global sbx network policy changed); call Down first", ErrSandbox, s.Name)
		}
		return b.checkEgress(ctx, s, denies)
	}

	if err := os.MkdirAll(kitDir, 0o700); err != nil {
		return fmt.Errorf("sbx state: %w", err)
	}
	if err := os.WriteFile(filepath.Join(kitDir, "spec.yaml"), []byte(kit), 0o600); err != nil {
		return fmt.Errorf("sbx kit: %w", err)
	}
	if _, err := b.run(ctx, "", "kit", "validate", kitDir, "--offline"); err != nil {
		return err
	}
	for _, sec := range b.Secrets {
		if err := b.setSecret(ctx, s.Name, sec); err != nil {
			b.dropSecrets(s.Name)
			return err
		}
	}
	if _, err := b.run(ctx, "", create...); err != nil {
		b.dropSecrets(s.Name)
		_, _ = b.run(context.Background(), "", "rm", "-f", s.Name)
		return err
	}
	if err := b.checkEgress(ctx, s, denies); err != nil {
		_ = b.down(context.Background(), s, root)
		return err
	}
	if err := os.WriteFile(fpFile, []byte(fp+"\n"), 0o600); err != nil {
		return fmt.Errorf("sbx state: %w", err)
	}
	return nil
}

// setSecret stores one proxy-injected credential for the sandbox. The value
// goes over stdin.
func (b SbxSandbox) setSecret(ctx context.Context, name string, sec SbxSecret) error {
	v, ok := os.LookupEnv(sec.ValueEnv)
	if !ok || v == "" {
		return fmt.Errorf("%w: sbx secret %q: host variable %s is not set", ErrSandbox, sec.Env, sec.ValueEnv)
	}
	a := []string{"secret", "set-custom", "--sandbox", name, "--env", sec.Env,
		"--placeholder", sec.placeholder(), "--value-stdin"}
	for _, h := range sec.Hosts {
		a = append(a, "--host", h)
	}
	if _, err := b.run(ctx, v, a...); err != nil {
		return fmt.Errorf("%w", redact(err, v))
	}
	return nil
}

// redact keeps a secret value out of an error message.
func redact(err error, v string) error {
	if v == "" || !strings.Contains(err.Error(), v) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), v, "[redacted]"))
}

// dropSecrets removes the sandbox's secrets, best effort.
func (b SbxSandbox) dropSecrets(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, sec := range b.Secrets {
		_, _ = b.run(ctx, "", "secret", "rm", "--sandbox", name, "--placeholder", sec.placeholder(), "-f")
	}
}

// Down removes the VM (and with it its secrets) and the generated kit. It
// confirms the removal in `sbx ls`, not in the exit code.
func (b SbxSandbox) Down(ctx context.Context) error {
	s, err := b.spec()
	if err != nil {
		return err
	}
	root, err := b.stateRoot()
	if err != nil {
		return err
	}
	defer lockSbx(s.Name)()
	return b.down(ctx, s, root)
}

// down is Down without the lock (Up holds it).
func (b SbxSandbox) down(ctx context.Context, s Sandbox, root string) error {
	b.dropSecrets(s.Name)
	_, rmErr := b.run(ctx, "", "rm", "-f", s.Name)
	have, err := b.exists(ctx, s.Name)
	if err != nil {
		return errors.Join(rmErr, err)
	}
	if have {
		return errors.Join(rmErr, fmt.Errorf("%w: sbx sandbox %q was not removed", ErrSandbox, s.Name))
	}
	return os.RemoveAll(filepath.Join(root, s.Name))
}

// Command builds `sbx exec` for one claude run. The VM must exist (Up);
// Start calls Up for you.
func (b SbxSandbox) Command(ctx context.Context, args []string, opt CommandOpts) *exec.Cmd {
	s, err := b.spec()
	if err != nil {
		// Command cannot return an error; a command that fails the same way
		// every time is the loud fallback. Start reports the real error.
		return exec.Command("false") //nolint:gosec // constant
	}
	workDir := sbxWorkDir(s)
	if opt.WorkDir != "" && s.Workspace.Mode == WorkspaceBind {
		workDir = opt.WorkDir
	}
	a := []string{"--no-input", "exec", "-i", "-w", workDir, "-u", s.User}
	// Values stay out of the argv: "-e NAME" only, the value rides in the
	// environment of the sbx client (as DockerExec does).
	extra := withRunEnv(opt)
	for _, name := range s.Secrets {
		if v, ok := os.LookupEnv(name); ok {
			extra = append(extra, name+"="+v)
		}
	}
	for _, e := range extra {
		n, _, _ := strings.Cut(e, "=")
		a = append(a, "-e", n)
	}
	a = append(a, s.Name)
	a = append(a, wrapArgv(opt.RunID, s.Binary, strictMCP(s.Binary, args))...)
	//nolint:gosec // binary is trusted config; args are validated.
	cmd := exec.Command(b.sbxBin(), a...)
	if len(extra) > 0 {
		cmd.Env = append(os.Environ(), extra...)
	}
	return cmd
}

// sbxExecOnly hides Start so that Start(ctx, t, ...) runs Command in its own
// process group instead of calling SbxSandbox.Start again.
type sbxExecOnly struct{ b SbxSandbox }

func (e sbxExecOnly) Command(ctx context.Context, args []string, opt CommandOpts) *exec.Cmd {
	return e.b.Command(ctx, args, opt)
}

// Start brings the VM up if needed and runs claude in it.
func (b SbxSandbox) Start(ctx context.Context, args []string, opt CommandOpts, stdio Stdio) (Process, error) {
	if err := b.Up(ctx); err != nil {
		return nil, err
	}
	return Start(ctx, sbxExecOnly{b}, args, opt, stdio)
}

// TerminateCommand builds `sbx exec NAME sh -c <killscript>` for id.
func (b SbxSandbox) TerminateCommand(id string) (*exec.Cmd, error) {
	k, err := killArgv(id)
	if err != nil {
		return nil, err
	}
	s, err := b.spec()
	if err != nil {
		return nil, err
	}
	a := append([]string{"--no-input", "exec", "-u", s.User, s.Name}, k...)
	//nolint:gosec // binary is trusted config; id is validated.
	return exec.Command(b.sbxBin(), a...), nil
}

// Terminate implements Terminator: SIGTERM, then SIGKILL after TermGrace, the
// claude process tree inside the VM. Killing only the local sbx client would
// leave claude running there.
func (b SbxSandbox) Terminate(ctx context.Context, id string) error {
	cmd, err := b.TerminateCommand(id)
	if err != nil {
		return err
	}
	return runTerminate(ctx, cmd, "")
}

// LoadImage copies a local Docker image into sbx's image store (sbx does not
// see the Docker image store): `docker save` then `sbx template load`. Use it
// for an image that is not in a registry, with Pull set to "never".
func (b SbxSandbox) LoadImage(ctx context.Context, docker, image string) error {
	if docker == "" {
		docker = "docker"
	}
	if !sbxImageRe.MatchString(image) {
		return fmt.Errorf("%w: sbx: image %q", ErrSandbox, image)
	}
	tmp, err := os.MkdirTemp("", "cag-sbx-image")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	tar := filepath.Join(tmp, "image.tar")
	//nolint:gosec // docker is trusted config; image is validated.
	save := exec.Command(docker, "save", "-o", tar, image)
	var se bytes.Buffer
	save.Stderr = &se
	if err := save.Run(); err != nil {
		return fmt.Errorf("docker save: %w: %s", err, strings.TrimSpace(se.String()))
	}
	_, err = b.run(ctx, "", "template", "load", tar)
	return err
}

var (
	_ Starter    = SbxSandbox{}
	_ Terminator = SbxSandbox{}
)

// egressCanary is a host that no allow-list built from AnthropicHosts or a
// test would name; the policy must deny it for NetNone and NetAllow.
const egressCanary = "cag-egress-canary.example.net:443"

// withPort adds the default port the sbx policy uses for a bare host.
func withPort(h string) string {
	if strings.Contains(h, ":") {
		return h
	}
	return h + ":443"
}

// globalDenies is what makes NetAllow an allow-list under a global sbx policy
// that already allows hosts (the "balanced" policy allows package registries,
// github.com, AI services...). A sandbox allow only adds to the global one, but
// a sandbox deny beats any allow, so every global allow resource that is not
// exactly one of ours becomes a deny for this sandbox. Resources of ours that
// a broader global pattern covers cannot be kept this way; checkEgress
// reports that.
func (b SbxSandbox) globalDenies(ctx context.Context, s Sandbox) ([]string, error) {
	if s.Network.Mode != NetAllow {
		return nil, nil
	}
	out, err := b.run(ctx, "", "policy", "ls", "--json")
	if err != nil {
		return nil, err
	}
	var ls struct {
		Rules []struct {
			Scope        string   `json:"scope"`
			ResourceType string   `json:"resource_type"`
			Decision     string   `json:"decision"`
			Resources    []string `json:"resources"`
		} `json:"rules"`
	}
	if err := json.Unmarshal([]byte(out), &ls); err != nil {
		return nil, fmt.Errorf("%w: sbx policy ls: %v", ErrSandbox, err)
	}
	ours := map[string]bool{}
	for _, h := range s.Network.Allow {
		ours[withPort(h)] = true
	}
	seen := map[string]bool{}
	var denies []string
	for _, r := range ls.Rules {
		if r.Scope != "global" || r.ResourceType != "network" || r.Decision != "allow" {
			continue
		}
		for _, res := range r.Resources {
			if ours[res] || seen[res] || strings.HasPrefix(res, "-") {
				continue
			}
			seen[res] = true
			denies = append(denies, res)
		}
	}
	sort.Strings(denies)
	return denies, nil
}

func isGlob(h string) bool { return strings.ContainsAny(h, "*?[") }

// verdict asks sbx whether this sandbox may reach target. sbx exits 1 for a
// denied target and still prints the verdict, so stdout decides, not the exit
// code; an unreadable answer is an error, never "denied".
func (b SbxSandbox) verdict(ctx context.Context, name, target string) (bool, error) {
	out, runErr := b.run(ctx, "", "policy", "check", "network", "--sandbox", name, "--json", target)
	allowed, err := policyAllows(out)
	if err != nil {
		return false, fmt.Errorf("%w: sbx policy check %s: %v (%v)", ErrSandbox, target, err, runErr)
	}
	return allowed, nil
}

// checkEgress asks sbx's policy engine, for this sandbox, what it can reach:
// the canary and a sample of globally allowed hosts must be denied, and our own
// concrete allow-list entries must be allowed. A sandbox that would be wider
// (or narrower) than its spec is refused rather than started.
func (b SbxSandbox) checkEgress(ctx context.Context, s Sandbox, denies []string) error {
	if s.Network.Mode == NetOpen {
		return nil
	}
	mustDeny := []string{egressCanary}
	n := 0
	for _, d := range denies {
		if !isGlob(d) && n < 5 {
			mustDeny = append(mustDeny, d)
			n++
		}
	}
	for _, t := range mustDeny {
		allowed, err := b.verdict(ctx, s.Name, t)
		if err != nil {
			return err
		}
		if allowed {
			return fmt.Errorf("%w: sbx policy still allows %s for this sandbox, so it would be wider than network mode %q; tighten the global policy (`sbx policy init deny-all`)", ErrSandbox, t, s.Network.Mode)
		}
	}
	for _, h := range s.Network.Allow {
		if isGlob(h) {
			continue
		}
		allowed, err := b.verdict(ctx, s.Name, withPort(h))
		if err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("%w: sbx policy denies %s although it is on the allow-list (a broader global allow rule it falls under was denied for this sandbox)", ErrSandbox, h)
		}
	}
	return nil
}

// policyAllows reads `sbx policy check network --json`. Anything it does not
// recognise is an error: an unknown answer is never taken as "denied".
func policyAllows(out string) (bool, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return false, fmt.Errorf("unreadable output: %w", err)
	}
	if v, ok := m["allowed"].(bool); ok {
		return v, nil
	}
	return false, fmt.Errorf("no verdict in %q", strings.TrimSpace(out))
}
