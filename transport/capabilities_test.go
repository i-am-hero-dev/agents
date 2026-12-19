package transport

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCapabilities(t *testing.T) {
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	home, _ := os.UserHomeDir()
	if c := CapabilitiesOf(nil, ws); !c.Resume || c.TranscriptDir != filepath.Join(home, ".claude", "projects", ProjectSlug(ws)) {
		t.Fatalf("nil = %+v", c)
	}
	if c := (Local{}).Capabilities(""); !c.Resume || c.TranscriptDir != "" {
		t.Fatalf("local, no work dir = %+v", c)
	}
	if d := LocalTranscriptDir("", ws); d != "" {
		t.Fatal(d)
	}
	for name, c := range map[string]struct {
		tr   Transport
		want Capabilities
	}{
		"docker exec":          {DockerExec{}, Capabilities{Resume: true}},
		"docker run":           {DockerRun{}, Capabilities{}},
		"ssh":                  {SSH{}, Capabilities{Resume: true}},
		"sbx (not capable)":    {SbxSandbox{}, Capabilities{}},
		"docker sandbox, bare": {DockerSandbox{Sandbox: Sandbox{Workspace: Workspace{HostPath: ws}}}, Capabilities{}},
	} {
		if got := CapabilitiesOf(c.tr, ws); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
	sb := Sandbox{Workspace: Workspace{HostPath: ws}}
	m, err := SessionMount(t.TempDir(), sb)
	if err != nil {
		t.Fatal(err)
	}
	ro := m
	ro.Writable = false
	sb.Mounts = []Mount{ro}
	if c := (AppleSandbox{Sandbox: sb}).Capabilities(ws); c.Resume {
		t.Fatal("a read-only session mount counts")
	}
	sb.Mounts = []Mount{{HostPath: "/x", Target: "/elsewhere", Writable: true}, m}
	want := Capabilities{Resume: true, TranscriptDir: m.HostPath}
	if c := (DockerSandbox{Sandbox: sb}).Capabilities(ws); c != want {
		t.Fatalf("docker sandbox = %+v", c)
	}
	if c := (AppleSandbox{Sandbox: sb}).Capabilities(ws); c != want {
		t.Fatalf("apple sandbox = %+v", c)
	}
}

// The transcripts of a local CLI are where its own environment puts them:
// CLAUDE_CONFIG_DIR over HOME, Env over this process, a later entry over an
// earlier one.
func TestLocalProjectsDir(t *testing.T) {
	t.Setenv("HOME", "/host-home")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	for _, c := range []struct {
		env  []string
		want string
	}{
		{nil, "/host-home/.claude/projects"},
		{[]string{"HOME=/child"}, "/child/.claude/projects"},
		{[]string{"HOME=/a", "HOME=/b"}, "/b/.claude/projects"},
		{[]string{"HOME=/child", "CLAUDE_CONFIG_DIR=/cfg"}, "/cfg/projects"},
		{[]string{"CLAUDE_CONFIG_DIR=/cfg", "CLAUDE_CONFIG_DIR="}, "/host-home/.claude/projects"},
		{[]string{"CLAUDE_CONFIG_DIR=rel-cfg"}, "/work/rel-cfg/projects"}, // from the CLI's dir
		{[]string{"HOME="}, ""}, // set empty: unknown
	} {
		if got := LocalProjectsDir(c.env, "/work"); got != c.want {
			t.Errorf("LocalProjectsDir(%q) = %q, want %q", c.env, got, c.want)
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "/host-cfg")
	if got := LocalProjectsDir(nil, "/work"); got != "/host-cfg/projects" {
		t.Errorf("with CLAUDE_CONFIG_DIR in this process: %q", got)
	}
	work := t.TempDir()
	real, _ := filepath.EvalSymlinks(work)
	if got := LocalTranscripts([]string{"HOME=/child", "CLAUDE_CONFIG_DIR="}, work); got != filepath.Join("/child/.claude/projects", ProjectSlug(real)) {
		t.Errorf("LocalTranscripts = %q", got)
	}
	if LocalTranscripts(nil, "") != "" {
		t.Error("no workDir, but a folder")
	}
}

// A relative path with ".." goes up from the real work dir, where the CLI is.
func TestLocalProjectsDirSymlinkedWorkDir(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	real := filepath.Join(root, "deep", "work")
	link := filepath.Join(root, "link")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got := LocalProjectsDir([]string{"CLAUDE_CONFIG_DIR=../cfg"}, link)
	if want := filepath.Join(root, "deep", "cfg", "projects"); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
