package keepertest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/keeper"
)

func TestMain(m *testing.M) {
	if args := os.Getenv(reaperEnv); args != "" {
		os.Exit(reap(args))
	}
	if os.Getenv("AGENTS_TEST_KEEPER") == "1" {
		os.Exit(keeper.Main(os.Args[1:], os.Stderr))
	}
	os.Exit(m.Run())
}

// startKeeper starts a keeper as a process of its own and returns its pid and
// the agent's. A reaper ends what is left of both after the test.
func startKeeper(t *testing.T, script string, flags ...string) (dir string, in *keeper.Info) {
	t.Helper()
	return startKeeperReady(t, keeper.WaitReady, script, flags...)
}

// startKeeperReady is startKeeper with another way to wait for the keeper.
func startKeeperReady(t *testing.T, waitReady func(context.Context, string) (*keeper.Info, error), script string, flags ...string) (dir string, in *keeper.Info) {
	t.Helper()
	root, err := os.MkdirTemp("", "kt") // short: the path of a socket has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dir = filepath.Join(root, "k")
	agentFile := filepath.Join(root, "agent") // for the reaper
	args := append([]string{"-dir", dir, "-linger", "10s", "-unattended", Unattended.String()}, flags...)
	cmd := exec.Command(os.Args[0], append(append(args, "--"), recorded(agentFile, script)...)...)
	cmd.Env = append(os.Environ(), "AGENTS_TEST_KEEPER=1")
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	tellAgent := armReaper(t, cmd.Process.Pid, agentFile) // first: the agent may run although the wait fails
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	in, err = waitReady(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	tellAgent(in)
	return dir, in
}

// recorded is the command of an agent that runs the script only after it wrote its pid to
// agentFile: the reaper could not find what an agent without that leaves.
func recorded(agentFile, script string) []string {
	return []string{"/bin/sh", "-c", `echo $$ > "$1" || exit 1; ` + script, "sh", agentFile}
}

// startLasting starts a keeper with an agent that outlives it: the system sends
// SIGHUP to a stopped process that is left alone, and this one ignores it.
func startLasting(t *testing.T, flags ...string) (dir string, in *keeper.Info) {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	dir, in = startKeeper(t, `trap '' HUP; : > "`+ready+`"; exec sleep 300`, flags...)
	appears(t, ready)
	return dir, in
}

func appears(t *testing.T, file string) {
	t.Helper()
	if !wait(10*time.Second, func() bool { _, err := os.Stat(file); return err == nil }) {
		t.Fatal("the agent did not write ", file)
	}
}

func signal(t *testing.T, pid int, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(pid, sig); err != nil {
		t.Fatal(err)
	}
}

func bothGone(t *testing.T, in *keeper.Info) {
	t.Helper()
	for name, pid := range map[string]int{"agent": in.AgentPID, "keeper": in.KeeperPID} {
		if !wait(5*time.Second, func() bool { return gone(pid) }) {
			_ = syscall.Kill(-in.AgentPID, syscall.SIGKILL)
			t.Errorf("the %s %d is still there", name, pid)
		}
	}
}

// A stopped agent does not see SIGTERM, and the keeper cannot deliver a signal.
// Without the keeper nothing would ever end the agent.
func TestKill_AStoppedAgentTheKeeperCannotSignal(t *testing.T) {
	t.Run("its journal is full", func(t *testing.T) {
		dir, in := startLasting(t, "-max-journal", "1")
		c, err := keeper.Attach(t.Context(), dir, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.Signal(t.Context(), "s1", keeper.SigKill); err == nil {
			t.Fatal("the keeper delivered the signal, so this test shows nothing")
		}
		_ = c.Close()
		signal(t, in.AgentPID, syscall.SIGSTOP)
		hold(t, in.AgentPID, in.KeeperPID)
		Kill(t, dir)
		bothGone(t, in)
	})
	t.Run("it hangs", func(t *testing.T) {
		dir, in := startLasting(t)
		signal(t, in.AgentPID, syscall.SIGSTOP)
		signal(t, in.KeeperPID, syscall.SIGSTOP)
		hold(t, in.AgentPID, in.KeeperPID)
		Kill(t, dir)
		bothGone(t, in)
	})
}

func TestKill_AKeeperThatIsGone(t *testing.T) {
	dir, in := startLasting(t)
	signal(t, in.AgentPID, syscall.SIGSTOP)
	signal(t, in.KeeperPID, syscall.SIGKILL)
	if !wait(5*time.Second, func() bool { return gone(in.KeeperPID) }) {
		t.Fatal("the keeper is still there")
	}
	time.Sleep(200 * time.Millisecond)
	if gone(in.AgentPID) {
		t.Fatal("the agent ended with its keeper, so this test shows nothing")
	}
	hold(t, in.AgentPID)
	Kill(t, dir)
	bothGone(t, in)
}

// An agent that ends on SIGTERM gets the time to.
func TestKill_LetsTheAgentEnd(t *testing.T) {
	out := filepath.Join(t.TempDir(), "ended")
	ready := out + ".ready"
	dir, in := startKeeper(t, `trap 'echo yes > "`+out+`"; exit 0' TERM; : > "`+ready+`"; while :; do sleep 0.05; done`)
	appears(t, ready)
	Kill(t, dir)
	if _, err := os.Stat(out); err != nil {
		t.Error("the agent was killed before it could end: ", err)
	}
	if _, err := keeper.ReadExit(dir); err != nil {
		t.Error("the end is not recorded: ", err)
	}
	bothGone(t, in)
}

// The agent ended and its end is recorded, but a child of it runs on and the
// keeper hangs.
func TestKill_WhatAnEndedAgentLeft(t *testing.T) {
	script, file := leavesAChild(t)
	dir, in := startKeeper(t, script)
	child := childLeft(t, dir, file)
	signal(t, in.KeeperPID, syscall.SIGSTOP)
	hold(t, child, in.KeeperPID)
	Kill(t, dir)
	bothGone(t, in)
	if !wait(5*time.Second, func() bool { return gone(child) }) {
		_ = syscall.Kill(child, syscall.SIGKILL)
		t.Errorf("the child %d of the agent is still there", child)
	}
}

// leavesAChild is a script that ends while a child of it, whose pid is in file, runs on.
func leavesAChild(t *testing.T) (script, file string) {
	t.Helper()
	file = filepath.Join(t.TempDir(), "child")
	return `sleep 300 >/dev/null 2>&1 </dev/null & echo $! > "` + file + `.tmp"; mv "` + file + `.tmp" "` + file + `"; exit 0`, file
}

// childLeft waits for the recorded end of such an agent and returns the pid of the child.
func childLeft(t *testing.T, dir, file string) int {
	t.Helper()
	appears(t, file)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if !wait(10*time.Second, func() bool { _, err := keeper.ReadExit(dir); return err == nil }) {
		t.Fatal("the end is not recorded")
	}
	return child
}

// The pid of an agent may belong to a process that started after it.
func TestOlderThan(t *testing.T) {
	started := time.Now()
	_, in := startLasting(t)
	if !olderThan(in.AgentPID, in.Started) {
		t.Error("the agent is not taken for the one that the keeper started")
	}
	if olderThan(in.AgentPID, started.Add(-time.Minute)) {
		t.Error("a later process is taken for the agent")
	}
}
