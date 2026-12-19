package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/i-am-hero-dev/agents/workspace"
)

// Worktree asks Create for a git worktree of its own for the session: a new
// checkout of Repo on a new branch, which becomes the session's WorkDir.
type Worktree struct {
	Repo string `json:"repo"` // the repository's directory
	// Branch is the new branch; "" names it session/<random>. Base is what
	// it starts from; "" is the repo's HEAD.
	Branch string `json:"branch,omitempty"`
	Base   string `json:"base,omitempty"`
	// Dir is the worktree's directory, set by Create.
	Dir string `json:"dir,omitempty"`
}

// addWorktree creates spec.Worktree under root (default: a "<repo>-sessions"
// folder next to the repo) and returns the spec with WorkDir and
// Worktree.Dir set, plus a function that undoes it.
func addWorktree(ctx context.Context, root string, spec Spec) (Spec, func(), error) {
	w := *spec.Worktree
	if w.Repo == "" {
		return spec, nil, errors.New("host: Worktree.Repo is empty")
	}
	if spec.WorkDir != "" {
		return spec, nil, errors.New("host: set WorkDir or Worktree, not both")
	}
	repo, err := filepath.Abs(w.Repo)
	if err != nil {
		return spec, nil, err
	}
	if root == "" {
		root = filepath.Join(filepath.Dir(repo), filepath.Base(repo)+"-sessions")
	}
	if root, err = filepath.Abs(root); err != nil { // git would take it relative to the repo
		return spec, nil, err
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := hex.EncodeToString(b)
	if w.Branch == "" {
		w.Branch = "session/" + name
	}
	w.Dir = filepath.Join(root, name)
	git := workspace.New("", nil)
	args := []string{"worktree", "add", "-b", w.Branch, w.Dir}
	if w.Base != "" {
		args = append(args, w.Base)
	}
	if _, err := git.RunGit(ctx, repo, args...); err != nil {
		return spec, nil, fmt.Errorf("host: worktree: %w", err)
	}
	undo := func() {
		_, _ = git.RunGit(context.Background(), repo, "worktree", "remove", "--force", w.Dir)
		_, _ = git.RunGit(context.Background(), repo, "branch", "-D", w.Branch)
	}
	w.Repo = repo
	spec.Worktree, spec.WorkDir = &w, w.Dir
	return spec, undo, nil
}

// worktreeBusy reports why a worktree should not be removed: uncommitted
// changes, ignored files (git worktree remove would delete them: a .env,
// build output), or commits on its branch not in Base (or the repo's HEAD at
// the time of the call). "" means it holds nothing.
func worktreeBusy(ctx context.Context, w *Worktree) string {
	git := workspace.New("", nil)
	out, err := git.RunGit(ctx, w.Dir, "status", "--porcelain", "--ignored")
	if err != nil {
		return err.Error()
	}
	var ignored string
	for line := range strings.Lines(out) {
		path, isIgnored := strings.CutPrefix(strings.TrimRight(line, "\n"), "!! ")
		if !isIgnored {
			return "uncommitted changes"
		}
		if ignored == "" {
			ignored = path
		}
	}
	if ignored != "" {
		return "ignored files (" + ignored + ")"
	}
	base := w.Base
	if base == "" {
		base = "HEAD"
	}
	head, err := git.RunGit(ctx, w.Repo, "rev-parse", base)
	if err != nil {
		return err.Error()
	}
	ahead, err := git.RunGit(ctx, w.Dir, "rev-list", "--count", head+"..HEAD")
	if err != nil {
		return err.Error()
	}
	if strings.TrimSpace(ahead) != "0" {
		return ahead + " commits not in " + base
	}
	return ""
}
