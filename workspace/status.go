package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// WorktreeStatus describes how a worktree relates to its upstream and to a
// base branch. It is computed without checking anything out and without
// touching the working tree.
type WorktreeStatus struct {
	// Unpushed is the number of commits ahead of origin/<branch>. Nil when
	// there is no such remote-tracking branch (never pushed, detached HEAD).
	Unpushed *int
	// Uncommitted is the number of lines of `git status --porcelain`.
	Uncommitted int
	// Behind is the number of commits in base that HEAD does not have.
	Behind int
	// Conflicts lists the paths a merge of HEAD into base would conflict on.
	Conflicts []string
	// MergeChecked is true when the merge simulation ran. It is false on a
	// git too old for `merge-tree --write-tree` (before 2.38); MergeError says why.
	MergeChecked bool
	// MergeError is the reason MergeChecked is false. Empty otherwise.
	MergeError string
}

// Status inspects the worktree in dir against the ref base (for example
// "origin/main" or "main"). Conflict detection uses `git merge-tree
// --write-tree`, which writes objects but never touches the index or the
// working tree. An old git is not an error: MergeChecked is false and
// MergeError explains it. Any other git failure is returned.
func Status(ctx context.Context, dir, base string) (WorktreeStatus, error) {
	var st WorktreeStatus

	porcelain, _, err := gitOut(ctx, dir, "status", "--porcelain")
	if err != nil {
		return st, err
	}
	st.Uncommitted = countLines(porcelain)

	branch, _, err := gitOut(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return st, err
	}
	branch = strings.TrimSpace(branch)
	if branch != "" && branch != "HEAD" {
		upstream := "refs/remotes/origin/" + branch
		if _, code, _ := gitOut(ctx, dir, "rev-parse", "--verify", "--quiet", upstream); code == 0 {
			out, _, err := gitOut(ctx, dir, "rev-list", "--count", upstream+"..HEAD")
			if err != nil {
				return st, err
			}
			n, err := strconv.Atoi(strings.TrimSpace(out))
			if err != nil {
				return st, fmt.Errorf("workspace: parse ahead count %q: %w", out, err)
			}
			st.Unpushed = &n
		}
	}

	out, _, err := gitOut(ctx, dir, "rev-list", "--count", "HEAD.."+base)
	if err != nil {
		return st, err
	}
	if st.Behind, err = strconv.Atoi(strings.TrimSpace(out)); err != nil {
		return st, fmt.Errorf("workspace: parse behind count %q: %w", out, err)
	}

	mt, code, err := gitOutAllowFail(ctx, dir, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", base, "HEAD")
	if err != nil {
		return st, err
	}
	switch code {
	case 0, 1:
		st.MergeChecked = true
		st.Conflicts = parseMergeTree(mt)
	default:
		// Git before 2.38 rejects --write-tree with a usage error.
		st.MergeError = fmt.Sprintf("git merge-tree --write-tree failed (exit %d); git 2.38 or newer is required", code)
	}
	return st, nil
}

// parseMergeTree reads the -z output of `merge-tree --write-tree --name-only
// --no-messages`: the tree id, then one NUL-terminated path per conflicted
// file. It returns the unique paths in order; a clean merge has none.
func parseMergeTree(out string) []string {
	parts := strings.Split(out, "\x00")
	var paths []string
	seen := map[string]bool{}
	for _, p := range parts[1:] { // parts[0] is the tree id
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		paths = append(paths, p)
	}
	return paths
}

func countLines(s string) int {
	n := 0
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

// gitOut runs git in dir and treats a non-zero exit as an error, except for
// `rev-parse --verify` probes, whose exit code the caller reads.
func gitOut(ctx context.Context, dir string, args ...string) (string, int, error) {
	out, code, err := gitOutAllowFail(ctx, dir, args...)
	if err != nil {
		return "", code, err
	}
	if code != 0 {
		if len(args) > 0 && args[0] == "rev-parse" && containsArg(args, "--verify") {
			return out, code, nil
		}
		return out, code, fmt.Errorf("git %s: exit %d", strings.Join(args, " "), code)
	}
	return out, 0, nil
}

// gitOutAllowFail returns stdout and the exit code. err is set only when git
// could not be run or was killed (context), not for a plain non-zero exit.
func gitOutAllowFail(ctx context.Context, dir string, args ...string) (string, int, error) {
	//nolint:gosec // args are fixed by this package.
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ctx.Err() == nil {
		return stdout.String(), ee.ExitCode(), nil
	}
	return "", -1, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}
