package transport

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectSlug(t *testing.T) {
	for in, want := range map[string]string{
		"/home/alice/code/app":                 "-home-alice-code-app",
		"/private/tmp/claude-501/x_y.z":        "-private-tmp-claude-501-x-y-z",
		"/Users/a/Library/com~apple~CloudDocs": "-Users-a-Library-com-apple-CloudDocs",
	} {
		if got := ProjectSlug(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func TestKnowledgeMounts(t *testing.T) {
	dir := t.TempDir()
	ws := "/w/proj"
	sb := Sandbox{Workspace: Workspace{HostPath: ws + "/"}} // a trailing slash must not change the slug
	mem := filepath.Join(dir, "projects", ProjectSlug(ws), "memory")
	real := filepath.Join(t.TempDir(), "real-skill")
	for _, d := range []string{mem, filepath.Join(dir, "skills", "a"), real, filepath.Join(dir, "agents")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "skills", "README"), []byte("x"), 0o644) // a file: skipped
	_ = os.Symlink(real, filepath.Join(dir, "skills", "linked"))
	_ = os.Symlink("/nonexistent", filepath.Join(dir, "skills", "dangling"))
	realResolved, _ := filepath.EvalSymlinks(real)
	h := "/home/agent/.claude/"

	ms, err := KnowledgeMounts(dir, sb)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range ms {
		if m.Writable {
			t.Errorf("writable mount %+v", m)
		}
		got[m.Target] = m.HostPath
	}
	if len(ms) != 5 || got[h+"CLAUDE.md"] == "" || got[h+"skills/a"] == "" || got[h+"agents"] == "" ||
		got[h+"skills/linked"] != realResolved || got[h+"projects/"+ProjectSlug(ws)+"/memory"] == "" {
		t.Fatalf("mounts %v", got)
	}

	// Clone mode: memory comes from the host slug, lands under the in-box cwd's.
	clone := Sandbox{Workspace: Workspace{HostPath: ws, Mode: WorkspaceClone}}
	ms, err = KnowledgeMounts(dir, clone, "a")
	if err != nil {
		t.Fatal(err)
	}
	got = map[string]string{}
	for _, m := range ms {
		got[m.Target] = m.HostPath
	}
	if got[h+"projects/"+ProjectSlug("/home/agent/work")+"/memory"] == "" || got[h+"skills/linked"] != "" || got[h+"skills/a"] == "" {
		t.Fatalf("clone mounts %v", got)
	}

	for _, bad := range []string{"", "..", "a/b"} {
		if _, err := KnowledgeMounts(dir, sb, bad); err == nil {
			t.Errorf("skill %q accepted", bad)
		}
	}
	odd := t.TempDir()
	_ = os.MkdirAll(filepath.Join(odd, "CLAUDE.md"), 0o755)
	if _, err := KnowledgeMounts(odd, sb); err == nil {
		t.Error("CLAUDE.md directory accepted")
	}
	if ms, err := KnowledgeMounts(t.TempDir(), sb); err != nil || len(ms) != 0 {
		t.Errorf("empty: %v %v", ms, err)
	}
}

func TestSessionMount(t *testing.T) {
	dir := t.TempDir()
	m, err := SessionMount(dir, Sandbox{Workspace: Workspace{HostPath: "/w/proj/"}})
	if err != nil {
		t.Fatal(err)
	}
	want := Mount{HostPath: filepath.Join(dir, "-w-proj"), Target: "/home/agent/.claude/projects/-w-proj", Writable: true}
	if m != want {
		t.Fatalf("got %+v", m)
	}
	if fi, err := os.Stat(m.HostPath); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("host dir: %v %v", fi, err)
	}

	// Clone mode: keyed by the in-box working directory.
	m, err = SessionMount(dir, Sandbox{Workspace: Workspace{HostPath: "/w/proj", Mode: WorkspaceClone}})
	if err != nil || m.Target != "/home/agent/.claude/projects/-home-agent-work" {
		t.Fatalf("clone: %+v %v", m, err)
	}

	if _, err := SessionMount("rel", Sandbox{Workspace: Workspace{HostPath: "/w"}}); err == nil {
		t.Error("relative hostDir accepted")
	}
	file := filepath.Join(dir, "f")
	_ = os.WriteFile(file, nil, 0o600)
	if _, err := SessionMount(file, Sandbox{Workspace: Workspace{HostPath: "/w"}}); err == nil {
		t.Error("hostDir under a file accepted")
	}
}
