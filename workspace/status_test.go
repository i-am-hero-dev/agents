package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// gitT runs git in dir and fails the test on error.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := New(t.TempDir(), nil).RunGit(context.Background(), dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func writeT(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func commitT(t *testing.T, dir, name, content, msg string) {
	t.Helper()
	writeT(t, dir, name, content)
	gitT(t, dir, "add", name)
	gitT(t, dir, "commit", "-m", msg)
}

// newRepo makes a bare origin plus a clone with one commit on main, pushed.
func newRepo(t *testing.T) (clone string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	clone = filepath.Join(root, "clone")
	gitT(t, root, "init", "--bare", "-b", "main", origin)
	gitT(t, root, "init", "-b", "main", clone)
	gitT(t, clone, "config", "user.email", "t@example.com")
	gitT(t, clone, "config", "user.name", "T")
	gitT(t, clone, "remote", "add", "origin", origin)
	commitT(t, clone, "a.txt", "base\n", "base")
	commitT(t, clone, "b.txt", "base\n", "base b")
	gitT(t, clone, "push", "-u", "origin", "main")
	return clone
}

func requireMergeTree(t *testing.T, dir string) {
	t.Helper()
	st, err := Status(context.Background(), dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !st.MergeChecked {
		t.Skipf("git too old for merge-tree --write-tree: %s", st.MergeError)
	}
}

func TestStatusClean(t *testing.T) {
	clone := newRepo(t)
	requireMergeTree(t, clone)
	st, err := Status(context.Background(), clone, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	if st.Unpushed == nil || *st.Unpushed != 0 {
		t.Errorf("Unpushed = %v, want 0", st.Unpushed)
	}
	if st.Uncommitted != 0 || st.Behind != 0 || len(st.Conflicts) != 0 || !st.MergeChecked {
		t.Errorf("unexpected status: %+v", st)
	}
}

func TestStatusAheadBehindDirty(t *testing.T) {
	clone := newRepo(t)
	requireMergeTree(t, clone)
	ctx := context.Background()

	// main moves on by 2 commits, pushed.
	gitT(t, clone, "checkout", "-b", "feature")
	gitT(t, clone, "checkout", "main")
	commitT(t, clone, "m1.txt", "1", "m1")
	commitT(t, clone, "m2.txt", "2", "m2")
	gitT(t, clone, "push", "origin", "main")

	// feature: push one commit, then add one local commit and a dirty file.
	gitT(t, clone, "checkout", "feature")
	commitT(t, clone, "f1.txt", "1", "f1")
	gitT(t, clone, "push", "-u", "origin", "feature")
	commitT(t, clone, "f2.txt", "2", "f2")
	writeT(t, clone, "dirty.txt", "x")
	writeT(t, clone, "a.txt", "changed\n")

	st, err := Status(ctx, clone, "main")
	if err != nil {
		t.Fatal(err)
	}
	if st.Unpushed == nil || *st.Unpushed != 1 {
		t.Errorf("Unpushed = %v, want 1", st.Unpushed)
	}
	if st.Behind != 2 {
		t.Errorf("Behind = %d, want 2", st.Behind)
	}
	if st.Uncommitted != 2 {
		t.Errorf("Uncommitted = %d, want 2", st.Uncommitted)
	}
	if len(st.Conflicts) != 0 || !st.MergeChecked {
		t.Errorf("want clean merge, got %+v", st)
	}
	// Status must not have touched the working tree.
	if got := gitT(t, clone, "status", "--porcelain"); countLines(got) != 2 {
		t.Errorf("working tree changed by Status: %q", got)
	}
}

func TestStatusConflict(t *testing.T) {
	clone := newRepo(t)
	requireMergeTree(t, clone)
	gitT(t, clone, "checkout", "-b", "feature")
	commitT(t, clone, "a.txt", "feature side\n", "feature a")
	commitT(t, clone, "b.txt", "feature side\n", "feature b")
	commitT(t, clone, "c.txt", "only on feature\n", "feature c")
	gitT(t, clone, "checkout", "main")
	commitT(t, clone, "a.txt", "main side\n", "main a")
	commitT(t, clone, "b.txt", "main side\n", "main b")
	gitT(t, clone, "checkout", "feature")

	st, err := Status(context.Background(), clone, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !st.MergeChecked {
		t.Fatal("MergeChecked = false")
	}
	if want := []string{"a.txt", "b.txt"}; !reflect.DeepEqual(st.Conflicts, want) {
		t.Errorf("Conflicts = %v, want %v", st.Conflicts, want)
	}
	if st.Behind != 2 {
		t.Errorf("Behind = %d, want 2", st.Behind)
	}
	if got := gitT(t, clone, "status", "--porcelain"); got != "" {
		t.Errorf("working tree touched: %q", got)
	}
}

func TestStatusNoUpstream(t *testing.T) {
	clone := newRepo(t)
	gitT(t, clone, "checkout", "-b", "local-only")
	commitT(t, clone, "x.txt", "x", "x")
	st, err := Status(context.Background(), clone, "main")
	if err != nil {
		t.Fatal(err)
	}
	if st.Unpushed != nil {
		t.Errorf("Unpushed = %d, want nil", *st.Unpushed)
	}
}

func TestStatusDetachedHead(t *testing.T) {
	clone := newRepo(t)
	gitT(t, clone, "checkout", "--detach")
	st, err := Status(context.Background(), clone, "main")
	if err != nil {
		t.Fatal(err)
	}
	if st.Unpushed != nil {
		t.Errorf("Unpushed = %v, want nil on detached HEAD", st.Unpushed)
	}
}

func TestStatusErrors(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	ctx := context.Background()
	if _, err := Status(ctx, t.TempDir(), "main"); err == nil {
		t.Error("expected error outside a repo")
	}
	clone := newRepo(t)
	if _, err := Status(ctx, clone, "no-such-branch"); err == nil {
		t.Error("expected error for unknown base")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Status(cctx, clone, "main"); err == nil {
		t.Error("expected error for cancelled context")
	}
}

// TestStatusOldGit runs Status with a fake git that rejects merge-tree like
// git < 2.38 does (usage error, exit 129).
func TestStatusOldGit(t *testing.T) {
	clone := newRepo(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = merge-tree ]; then echo 'usage: git merge-tree' >&2; exit 129; fi\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	st, err := Status(context.Background(), clone, "main")
	if err != nil {
		t.Fatalf("old git must not be an error: %v", err)
	}
	if st.MergeChecked || st.MergeError == "" || len(st.Conflicts) != 0 {
		t.Errorf("want MergeChecked=false with MergeError, got %+v", st)
	}
	if st.Unpushed == nil {
		t.Error("other fields must still be filled")
	}
}

func TestParseMergeTree(t *testing.T) {
	cases := map[string][]string{
		"":                       nil,
		"abc\x00":                nil,
		"abc\x00a\x00sp ace\x00": {"a", "sp ace"},
		"abc\x00a\x00a\x00":      {"a"},
		"abc\x00\x00b":           {"b"},
	}
	for in, want := range cases {
		if got := parseMergeTree(in); !reflect.DeepEqual(got, want) {
			t.Errorf("parseMergeTree(%q) = %v, want %v", in, got, want)
		}
	}
}

func FuzzParseMergeTree(f *testing.F) {
	f.Add("abc\x00a\x00b\x00")
	f.Add("")
	f.Fuzz(func(t *testing.T, in string) {
		seen := map[string]bool{}
		for _, p := range parseMergeTree(in) {
			if p == "" || seen[p] {
				t.Fatalf("empty or duplicate path %q in %q", p, in)
			}
			seen[p] = true
		}
	})
}
