package transport

import (
	"errors"
	"strings"
	"testing"
)

func validSandbox() Sandbox {
	return Sandbox{Name: "agent-repo", Image: "img:1", Workspace: Workspace{HostPath: "/src/repo/"}}
}

func TestSandboxNormalizeDefaults(t *testing.T) {
	s, err := validSandbox().Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if s.Binary != "claude" || s.User != DefaultUser || s.CPUs != DefaultCPUs ||
		s.MemoryMB != DefaultMemoryMB || s.PIDs != DefaultPIDs {
		t.Errorf("defaults not applied: %+v", s)
	}
	if s.Network.Mode != NetNone {
		t.Errorf("network default = %q, want none", s.Network.Mode)
	}
	if s.Workspace.Mode != WorkspaceBind || s.Workspace.HostPath != "/src/repo" {
		t.Errorf("workspace = %+v", s.Workspace)
	}
	if s.WorkDir() != "/src/repo" {
		t.Errorf("workdir = %q", s.WorkDir())
	}
	if m := s.WorkspaceMount(); !m.Writable || m.Target != "/src/repo" {
		t.Errorf("bind mount = %+v", m)
	}
}

func TestSandboxCloneMode(t *testing.T) {
	in := validSandbox()
	in.Workspace.Mode = WorkspaceClone
	s, err := in.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	m := s.WorkspaceMount()
	if m.Writable || m.Target != CloneSource || m.HostPath != "/src/repo" {
		t.Errorf("clone mount = %+v", m)
	}
	if s.WorkDir() == "/src/repo" || s.WorkDir() == CloneSource {
		t.Errorf("clone workdir must be the private clone, got %q", s.WorkDir())
	}
}

func TestSandboxMountsDefaultTarget(t *testing.T) {
	in := validSandbox()
	in.Mounts = []Mount{{HostPath: "/ref/rfcs/"}, {HostPath: "/cache", Target: "/home/agent/.cache", Writable: true}}
	s, err := in.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if s.Mounts[0].Target != "/ref/rfcs" || s.Mounts[0].Writable {
		t.Errorf("ro mount = %+v", s.Mounts[0])
	}
	if s.Mounts[1].Target != "/home/agent/.cache" || !s.Mounts[1].Writable {
		t.Errorf("rw mount = %+v", s.Mounts[1])
	}
}

func TestSandboxAllowList(t *testing.T) {
	in := validSandbox()
	in.Network = Network{Mode: NetAllow, Allow: append(append([]string{}, AnthropicHosts...), "*.iamhero.dev", "mcp.local:8080")}
	if _, err := in.Normalize(); err != nil {
		t.Fatal(err)
	}
	in.Network = Network{Mode: NetOpen}
	if _, err := in.Normalize(); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxRootAllowedExplicitly(t *testing.T) {
	in := validSandbox()
	in.User, in.AllowRoot = "0", true
	if _, err := in.Normalize(); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxNormalizeRejects(t *testing.T) {
	cases := map[string]func(*Sandbox){
		"bad name":           func(s *Sandbox) { s.Name = "Bad Name" },
		"no image":           func(s *Sandbox) { s.Image = "" },
		"relative ws":        func(s *Sandbox) { s.Workspace.HostPath = "repo" },
		"ws mode":            func(s *Sandbox) { s.Workspace.Mode = "copy" },
		"relative mount":     func(s *Sandbox) { s.Mounts = []Mount{{HostPath: "x"}} },
		"relative target":    func(s *Sandbox) { s.Mounts = []Mount{{HostPath: "/x", Target: "y"}} },
		"host root":          func(s *Sandbox) { s.Mounts = []Mount{{HostPath: "/", Target: "/host"}} },
		"dup target":         func(s *Sandbox) { s.Mounts = []Mount{{HostPath: "/a", Target: "/src/repo"}} },
		"allow without mode": func(s *Sandbox) { s.Network.Allow = []string{"a.com"} },
		"allow empty":        func(s *Sandbox) { s.Network = Network{Mode: NetAllow} },
		"bad host":           func(s *Sandbox) { s.Network = Network{Mode: NetAllow, Allow: []string{"a.com/path"}} },
		"bad net mode":       func(s *Sandbox) { s.Network.Mode = "some" },
		"negative":           func(s *Sandbox) { s.MemoryMB = -1 },
		"bad env":            func(s *Sandbox) { s.Env = []string{"NOEQUALS"} },
		"secret value":       func(s *Sandbox) { s.Secrets = []string{"sk-ant-123"} },
		"root":               func(s *Sandbox) { s.User = "root" },
		"root uid gid":       func(s *Sandbox) { s.User = "0:0" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s := validSandbox()
			mutate(&s)
			if _, err := s.Normalize(); !errors.Is(err, ErrSandbox) {
				t.Fatalf("want ErrSandbox, got %v", err)
			}
		})
	}
}

func TestNameFor(t *testing.T) {
	cases := map[[2]string]string{
		{"agent", "/src/My Repo"}:             "agent-my-repo",
		{"agent", "/src/my-app/"}:             "agent-my-app",
		{"x", "/" + strings.Repeat("a", 100)}: "x-" + strings.Repeat("a", 61),
	}
	for in, want := range cases {
		if got := NameFor(in[0], in[1]); got != want {
			t.Errorf("NameFor(%q,%q) = %q, want %q", in[0], in[1], got, want)
		}
		if !nameRe.MatchString(NameFor(in[0], in[1])) {
			t.Errorf("NameFor result %q is not a valid name", NameFor(in[0], in[1]))
		}
	}
}

func FuzzSandboxNormalize(f *testing.F) {
	f.Add("agent-x", "/src/x", "/ref", "api.anthropic.com:443", "1000")
	f.Fuzz(func(t *testing.T, name, ws, mount, host, user string) {
		s, err := Sandbox{
			Name: name, Image: "i", User: user,
			Workspace: Workspace{HostPath: ws},
			Mounts:    []Mount{{HostPath: mount}},
			Network:   Network{Mode: NetAllow, Allow: []string{host}},
		}.Normalize()
		if err != nil {
			return
		}
		if s.User == "0" || s.User == "root" {
			t.Fatalf("root accepted without AllowRoot")
		}
		for _, m := range s.Mounts {
			if m.HostPath == "/" {
				t.Fatalf("host root mount accepted")
			}
		}
		if !nameRe.MatchString(s.Name) {
			t.Fatalf("invalid name accepted: %q", s.Name)
		}
	})
}
