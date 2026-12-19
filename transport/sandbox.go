package transport

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Sandbox describes an isolated place for one agent to run: which image, what
// it may see on the host, where it may connect, and how much of the machine it
// may take. It is backend-neutral — the Docker, Sbx and AppleContainer backends
// each map it onto their own runtime — so several agents on one development
// machine can each get their own libraries and resources without fighting.
//
// The zero value of every limit means "the hardened default", not "unlimited":
// see Hardened. A field that would weaken isolation must be set explicitly.
type Sandbox struct {
	// Name identifies the sandbox. Keep it stable per repository (see
	// NameFor) so a second run reconnects instead of creating another one.
	Name string

	// Image is the image the sandbox boots (required).
	Image string

	// Binary is the claude path inside the image (default "claude").
	Binary string

	// Workspace is the one host directory the agent works in.
	Workspace Workspace

	// Mounts are extra host directories. Read-only unless Writable is set:
	// read-only is enforced by the mount, never by instructions to the agent.
	Mounts []Mount

	// Network is where the sandbox may connect. The zero value is NetNone.
	Network Network

	// CPUs, MemoryMB and PIDs cap the sandbox. Zero takes the Hardened value;
	// sbx in particular gives every sandbox half the host RAM by default and
	// silently stops one when they do not all fit, so a cap is always sent.
	CPUs     float64
	MemoryMB int
	PIDs     int

	// Env is plain, non-secret environment ("KEY=VALUE") for the agent.
	Env []string

	// Secrets are environment variable NAMES whose values are read from the
	// host at launch. Values never appear in an argv or a written spec.
	Secrets []string

	// User runs the agent as this user inside the sandbox (default "1000").
	// Root is refused: set AllowRoot to run as uid 0 deliberately.
	User      string
	AllowRoot bool
}

// WorkspaceMode decides how the host workspace reaches the agent.
type WorkspaceMode string

const (
	// WorkspaceBind mounts the host directory read-write: the agent edits
	// your checkout directly.
	WorkspaceBind WorkspaceMode = "bind"
	// WorkspaceClone mounts the host directory read-only at CloneSource and
	// the agent works on a private git clone inside the sandbox, so it cannot
	// dirty, rebase or reset the tree on the host. Work leaves only by push.
	WorkspaceClone WorkspaceMode = "clone"
)

// CloneSource is where WorkspaceClone exposes the read-only host checkout.
const CloneSource = "/run/sandbox/source"

// Workspace is the agent's working directory on the host.
type Workspace struct {
	HostPath string        // absolute host path (required)
	Mode     WorkspaceMode // default WorkspaceBind
}

// Mount is one extra host directory, mounted at the same absolute path inside
// the sandbox unless Target is set (same path keeps references in CLAUDE.md
// and memory valid on both sides).
type Mount struct {
	HostPath string
	Target   string // default: HostPath
	Writable bool
}

// NetMode is how much network a sandbox gets.
type NetMode string

const (
	NetNone  NetMode = "none"  // no network at all (default)
	NetAllow NetMode = "allow" // only the hosts in Network.Allow
	NetOpen  NetMode = "open"  // unrestricted egress; must be chosen explicitly
)

// Network is a sandbox's egress policy. Allow entries are host names or
// "*.domain" wildcards, optionally with ":port" (e.g. "api.anthropic.com:443").
type Network struct {
	Mode  NetMode
	Allow []string
}

// AnthropicHosts is the allow-list a Claude Code session needs to talk to the
// API and log in; append MCP and proxy hosts to it.
var AnthropicHosts = []string{
	"api.anthropic.com:443",
	"claude.ai",
	"console.anthropic.com",
	"statsig.anthropic.com",
}

// Hardened defaults applied by Normalize to every zero limit.
const (
	DefaultCPUs     = 2.0
	DefaultMemoryMB = 4096
	DefaultPIDs     = 1024
	DefaultUser     = "1000"
)

var (
	nameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	hostRe    = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*(:[0-9]{1,5})?$`)
)

// ErrSandbox wraps every validation error from Normalize.
var ErrSandbox = errors.New("sandbox")

// Normalize returns a copy with defaults filled in, or an error naming the
// first field that is invalid or would weaken isolation without being asked.
func (s Sandbox) Normalize() (Sandbox, error) {
	bad := func(format string, a ...any) (Sandbox, error) {
		return Sandbox{}, fmt.Errorf("%w: "+format, append([]any{ErrSandbox}, a...)...)
	}
	if !nameRe.MatchString(s.Name) {
		return bad("name %q: want lowercase [a-z0-9_.-], max 63 chars", s.Name)
	}
	if s.Image == "" {
		return bad("image is required")
	}
	if s.Binary == "" {
		s.Binary = "claude"
	}
	if !filepath.IsAbs(s.Workspace.HostPath) {
		return bad("workspace %q must be an absolute host path", s.Workspace.HostPath)
	}
	s.Workspace.HostPath = filepath.Clean(s.Workspace.HostPath)
	switch s.Workspace.Mode {
	case "":
		s.Workspace.Mode = WorkspaceBind
	case WorkspaceBind, WorkspaceClone:
	default:
		return bad("workspace mode %q", s.Workspace.Mode)
	}

	mounts := make([]Mount, 0, len(s.Mounts))
	seen := map[string]bool{s.workTarget(): true}
	for _, m := range s.Mounts {
		if !filepath.IsAbs(m.HostPath) {
			return bad("mount %q must be an absolute host path", m.HostPath)
		}
		m.HostPath = filepath.Clean(m.HostPath)
		if m.Target == "" {
			m.Target = m.HostPath
		}
		if !filepath.IsAbs(m.Target) {
			return bad("mount target %q must be absolute", m.Target)
		}
		m.Target = filepath.Clean(m.Target)
		if m.HostPath == "/" {
			return bad("mounting the host root is refused")
		}
		if seen[m.Target] {
			return bad("two mounts at %q", m.Target)
		}
		seen[m.Target] = true
		mounts = append(mounts, m)
	}
	s.Mounts = mounts

	switch s.Network.Mode {
	case "":
		s.Network.Mode = NetNone
		fallthrough
	case NetNone, NetOpen:
		if len(s.Network.Allow) > 0 {
			return bad("network allow-list given with mode %q; use %q", s.Network.Mode, NetAllow)
		}
	case NetAllow:
		if len(s.Network.Allow) == 0 {
			return bad("network mode %q needs at least one host", NetAllow)
		}
		for _, h := range s.Network.Allow {
			if !hostRe.MatchString(h) {
				return bad("network host %q", h)
			}
		}
	default:
		return bad("network mode %q", s.Network.Mode)
	}

	if s.CPUs < 0 || s.MemoryMB < 0 || s.PIDs < 0 {
		return bad("negative limit")
	}
	if s.CPUs == 0 {
		s.CPUs = DefaultCPUs
	}
	if s.MemoryMB == 0 {
		s.MemoryMB = DefaultMemoryMB
	}
	if s.PIDs == 0 {
		s.PIDs = DefaultPIDs
	}

	for _, e := range s.Env {
		k, _, ok := strings.Cut(e, "=")
		if !ok || !envNameRe.MatchString(k) {
			return bad("env %q: want KEY=VALUE", e)
		}
	}
	for _, n := range s.Secrets {
		if !envNameRe.MatchString(n) {
			return bad("secret %q: want an environment variable name, not a value", n)
		}
	}

	if s.User == "" {
		s.User = DefaultUser
	}
	if (s.User == "0" || s.User == "root" || strings.HasPrefix(s.User, "0:") || strings.HasPrefix(s.User, "root:")) && !s.AllowRoot {
		return bad("user %q is root; set AllowRoot to mean it", s.User)
	}
	return s, nil
}

// WorkDir is the agent's working directory inside the sandbox: the workspace
// at its host path for WorkspaceBind, the private clone for WorkspaceClone.
func (s Sandbox) WorkDir() string {
	if s.Workspace.Mode == WorkspaceClone {
		return "/home/agent/work"
	}
	return s.Workspace.HostPath
}

// workTarget is where the host workspace itself is mounted.
func (s Sandbox) workTarget() string {
	if s.Workspace.Mode == WorkspaceClone {
		return CloneSource
	}
	return filepath.Clean(s.Workspace.HostPath)
}

// WorkspaceMount is the host workspace as a Mount: read-write at its own path
// for WorkspaceBind, read-only at CloneSource for WorkspaceClone.
func (s Sandbox) WorkspaceMount() Mount {
	return Mount{
		HostPath: s.Workspace.HostPath,
		Target:   s.workTarget(),
		Writable: s.Workspace.Mode != WorkspaceClone,
	}
}

// NameFor derives a stable sandbox name from a prefix and a repository path,
// e.g. NameFor("agent", "/src/My Repo") = "agent-my-repo".
func NameFor(prefix, repoPath string) string {
	base := strings.ToLower(filepath.Base(filepath.Clean(repoPath)))
	var b strings.Builder
	for _, r := range prefix + "-" + base {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	n := strings.Trim(b.String(), "-_.")
	if len(n) > 63 {
		n = strings.TrimRight(n[:63], "-_.")
	}
	return n
}
