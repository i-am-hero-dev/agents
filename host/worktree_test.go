package host_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/i-am-hero-dev/agents/agent"
	"github.com/i-am-hero-dev/agents/host"
	"github.com/i-am-hero-dev/agents/host/hosttest"
)

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", dir},
		{"-C", dir, "-c", "user.email=a@example.com", "-c", "user.name=a", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=a@example.com", "-c", "user.name=a"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestHostWorktree(t *testing.T) {
	repo := gitRepo(t)
	reg, _ := host.OpenRegistry(t.TempDir())
	var opened []host.Spec
	h, _ := host.New(host.Config{Registry: reg, WorktreeDir: filepath.Join(t.TempDir(), "wt"), Open: func(s host.Spec) (agent.Session, error) {
		opened = append(opened, s)
		if s.ID == "fail" {
			return nil, errors.New("no")
		}
		return hosttest.New(s.ID), nil
	}})
	defer h.Shutdown(context.Background())

	// The opener sees the worktree as WorkDir; it is a checkout on a new branch.
	if _, err := h.Create(host.Spec{ID: "a", Worktree: &host.Worktree{Repo: repo}}); err != nil {
		t.Fatal(err)
	}
	w := opened[0].Worktree
	if opened[0].WorkDir != w.Dir || !strings.HasPrefix(w.Branch, "session/") {
		t.Fatalf("spec = %+v, worktree %+v", opened[0], w)
	}
	if b := git(t, w.Dir, "branch", "--show-current"); b != w.Branch {
		t.Fatalf("worktree on %q", b)
	}
	if l := h.List(); l[0].Spec.Worktree.Dir != w.Dir {
		t.Fatal("the worktree is not in the recorded spec")
	}

	// Clean: Remove deletes the worktree and its branch.
	if err := h.Remove("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.Dir); !os.IsNotExist(err) {
		t.Fatal("clean worktree left behind")
	}
	if out := git(t, repo, "branch", "--list", w.Branch); out != "" {
		t.Fatalf("branch left: %q", out)
	}

	// With a commit of its own: Remove keeps it and says why.
	_, _ = h.Create(host.Spec{ID: "b", Worktree: &host.Worktree{Repo: repo, Branch: "feature-b"}})
	wb := opened[1].Worktree
	git(t, wb.Dir, "commit", "-q", "--allow-empty", "-m", "work")
	err := h.Remove("b")
	var kept *host.WorktreeKeptError
	if !errors.Is(err, host.ErrWorktreeKept) || !errors.As(err, &kept) || kept.Reason != "1 commits not in HEAD" || kept.Branch != "feature-b" {
		t.Fatalf("Remove with a commit = %v", err)
	}
	if _, err := os.Stat(wb.Dir); err != nil {
		t.Fatal("worktree with work removed")
	}

	// Uncommitted changes keep it too.
	_, _ = h.Create(host.Spec{ID: "c", Worktree: &host.Worktree{Repo: repo}})
	wc := opened[2].Worktree
	_ = os.WriteFile(filepath.Join(wc.Dir, "x"), []byte("x"), 0o644)
	if err := h.Remove("c"); !errors.As(err, &kept) || kept.Reason != "uncommitted changes" || !strings.Contains(err.Error(), wc.Dir) {
		t.Fatalf("Remove with changes = %v", err)
	}

	// Ignored files (a .env, build output) keep it: removing would delete them.
	_ = os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte(".env\n"), 0o644)
	_, _ = h.Create(host.Spec{ID: "e", Worktree: &host.Worktree{Repo: repo}})
	we := opened[3].Worktree
	_ = os.WriteFile(filepath.Join(we.Dir, ".env"), []byte("KEY=1"), 0o600)
	if err := h.Remove("e"); !errors.As(err, &kept) || kept.Reason != "ignored files (.env)" {
		t.Fatalf("Remove with an ignored file = %v", err)
	}
	if _, err := os.Stat(filepath.Join(we.Dir, ".env")); err != nil {
		t.Fatal("ignored file deleted")
	}
	opened = append(opened[:3], opened[4:]...)

	// The opener fails: the fresh worktree and branch go away again.
	if _, err := h.Create(host.Spec{ID: "fail", Worktree: &host.Worktree{Repo: repo, Branch: "gone"}}); err == nil {
		t.Fatal("Create succeeded")
	}
	if _, err := os.Stat(opened[3].Worktree.Dir); !os.IsNotExist(err) || git(t, repo, "branch", "--list", "gone") != "" {
		t.Fatal("worktree of a failed Create left behind")
	}

	// Bad specs.
	for _, w := range []*host.Worktree{{}, {Repo: t.TempDir()}} {
		if _, err := h.Create(host.Spec{ID: "x", Worktree: w}); err == nil {
			t.Fatalf("Create with %+v succeeded", w)
		}
	}
	if _, err := h.Create(host.Spec{ID: "x", WorkDir: "/tmp", Worktree: &host.Worktree{Repo: repo}}); err == nil {
		t.Fatal("WorkDir and Worktree both accepted")
	}

	// A relative WorktreeDir is taken from the host's working directory,
	// not the repo's.
	t.Chdir(t.TempDir())
	h3, _ := host.New(host.Config{WorktreeDir: "rel-wt", Open: func(s host.Spec) (agent.Session, error) { opened = append(opened, s); return hosttest.New(s.ID), nil }})
	defer h3.Shutdown(context.Background())
	if _, err := h3.Create(host.Spec{ID: "r", Worktree: &host.Worktree{Repo: repo}}); err != nil {
		t.Fatal(err)
	}
	wr := opened[len(opened)-1].Worktree.Dir
	cwd, _ := os.Getwd()
	if !filepath.IsAbs(wr) || filepath.Dir(wr) != filepath.Join(cwd, "rel-wt") {
		t.Fatalf("relative root gave %s", wr)
	}
	if _, err := os.Stat(wr); err != nil {
		t.Fatal(err)
	}
	if err := h3.Remove("r"); err != nil {
		t.Fatal(err)
	}

	// Default root: "<repo>-sessions" next to the repo.
	h2, _ := host.New(host.Config{Open: func(s host.Spec) (agent.Session, error) { opened = append(opened, s); return hosttest.New(s.ID), nil }})
	defer h2.Shutdown(context.Background())
	_, _ = h2.Create(host.Spec{ID: "d", Worktree: &host.Worktree{Repo: repo, Base: "main"}})
	if d := opened[len(opened)-1].Worktree.Dir; filepath.Dir(d) != repo+"-sessions" {
		t.Fatalf("default dir %s", d)
	}
	if err := h2.Remove("d"); err != nil {
		t.Fatal(err)
	}
}
