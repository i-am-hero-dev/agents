//go:build integration

package sessions

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A real claude is asked to run a 30s sleeping command in a temp git worktree; while it
// sleeps, RunningCommands must report that command under the worktree, and
// the session transcript must show the agent waiting on the tool.
// Needs claude on PATH and CAG_TEST_ANTHROPIC_API_KEY (CAG_TEST_ANTHROPIC_BASE_URL optional).
func TestIntegrationRunningCommandsSeesSleep(t *testing.T) {
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude not on PATH")
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	base, err := filepath.EvalSymlinks(t.TempDir()) // claude reports the resolved path
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	wt := filepath.Join(base, "wt")
	os.MkdirAll(repo, 0o755)
	git(repo, "init", "-q", "-b", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "init")
	git(repo, "worktree", "add", "-q", "-b", "agent-sleep", wt)

	home := t.TempDir() // a throwaway HOME keeps this run's transcript out of the real ~/.claude
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-p", "Use the Bash tool to run exactly this one command, unchanged: python3 -c 'import time; time.sleep(30)'. Then reply done.",
		"--model", "haiku", "--allowedTools", "Bash", "--dangerously-skip-permissions")
	cmd.Dir = wt
	cmd.Env = append(os.Environ(), "HOME="+home, "ANTHROPIC_API_KEY="+key)
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		cmd.Env = append(cmd.Env, "ANTHROPIC_BASE_URL="+u)
	}
	var claudeOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &claudeOut, &claudeOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	var found []Command
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		running, err := RunningCommands(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if found = CommandsIn(wt, running); len(found) > 0 {
			break
		}
		time.Sleep(time.Second)
	}
	if len(found) == 0 {
		running, _ := RunningCommands(ctx)
		t.Fatalf("no running command under %s within 90s; running: %+v\nclaude said: %.500s", wt, running, claudeOut.String())
	}
	if len(found) != 1 || found[0].Command != "python3 -c 'import time; time.sleep(30)'" {
		t.Fatalf("found %+v, want exactly one python sleeping command (wrapper and subshell de-duplicated)", found)
	}
	if time.Since(found[0].StartedAt) > time.Minute {
		t.Errorf("start time looks wrong: %v", found[0].StartedAt)
	}

	// The same moment in the transcript: the Bash tool_use has no result yet.
	list, err := (&Reader{Root: filepath.Join(home, ".claude", "projects")}).List(time.Time{}, wt)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !list[0].MidTool {
		t.Fatalf("sessions = %+v, want one session waiting on its tool", list)
	}
	if !strings.Contains(strings.Join(list[0].Branches, ","), "agent-sleep") {
		t.Errorf("branches = %v, want agent-sleep from gitBranch", list[0].Branches)
	}
	if !Busy(list, map[string][]Command{found[0].Cwd: found}, time.Now(), time.Minute)[list[0].ID] {
		t.Error("session must be busy")
	}
}
