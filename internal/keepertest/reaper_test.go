package keepertest

import (
	"context"
	"fmt"
	"io"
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

const (
	reaperEnv = "AGENTS_TEST_REAPER" // "<agent pid> <keeper pid> <agent start, unix ns>"
	holdEnv   = "AGENTS_TEST_HOLD"   // the file a fixture writes its pids to before it holds
)

// armReaper starts a process that kills the agent's group and the keeper when
// the test ends or this test binary dies, at the latest after Unattended. These
// tests stop or kill the keeper, so its own Unattended cannot do it.
func armReaper(t *testing.T, in *keeper.Info) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d %d %d", reaperEnv, in.AgentPID, in.KeeperPID, in.Started.UnixNano()))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // a signal to the group of the test spares it
	stdin, err := cmd.StdinPipe()                        // the system closes it when this process dies
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // whatever Kill left
		_ = stdin.Close()
		_ = cmd.Wait()
	})
}

// reap is the reaper process.
func reap(args string) int {
	var agent, keeperPID int
	var ns int64
	if _, err := fmt.Sscan(args, &agent, &keeperPID, &ns); err != nil || agent <= 1 || keeperPID <= 1 {
		return 2
	}
	testGone := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); close(testGone) }()
	select {
	case <-testGone:
	case <-time.After(Unattended):
	}
	started := time.Unix(0, ns)
	// A pid that runs but is younger belongs to another process. The group of an
	// agent that ended is what it left.
	if gone(agent) || olderThan(agent, started) {
		_ = syscall.Kill(-agent, syscall.SIGKILL)
	}
	if olderThan(keeperPID, started) {
		_ = syscall.Kill(keeperPID, syscall.SIGKILL)
	}
	return 0
}

// hold stops here when TestReaper_TheTestBinaryIsKilled runs the fixture: it
// tells the pids that must be gone later and waits to be killed.
func hold(t *testing.T, pids ...int) {
	t.Helper()
	file := os.Getenv(holdEnv)
	if file == "" {
		return
	}
	ExitWithParent()
	if err := os.WriteFile(file+".tmp", []byte(strings.Trim(fmt.Sprint(pids), "[]")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * Unattended)
}

// Each fixture is killed with SIGKILL while its keeper is stopped or gone: no
// cleanup runs and the keeper's Unattended cannot either.
func TestReaper_TheTestBinaryIsKilled(t *testing.T) {
	for _, name := range []string{
		"TestKill_AStoppedAgentTheKeeperCannotSignal/its_journal_is_full",
		"TestKill_AStoppedAgentTheKeeperCannotSignal/it_hangs",
		"TestKill_AKeeperThatIsGone",
		"TestKill_WhatAnEndedAgentLeft",
	} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			pids, kill := holdFixture(t, name)
			for _, pid := range pids {
				if gone(pid) {
					t.Fatalf("%d ended before the test binary was killed, so this test shows nothing", pid)
				}
			}
			kill()
			for _, pid := range pids {
				if !wait(10*time.Second, func() bool { return gone(pid) }) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Errorf("%d outlived the test binary", pid)
				}
			}
		})
	}
}

// The bound holds also when the test binary neither ends nor cleans up.
func TestReaper_TheTestBinaryHangs(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for Unattended")
	}
	t.Parallel()
	pids, _ := holdFixture(t, "TestKill_AStoppedAgentTheKeeperCannotSignal/it_hangs")
	for _, pid := range pids {
		if !wait(Unattended+10*time.Second, func() bool { return gone(pid) }) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("%d is still there", pid)
		}
	}
}

// holdFixture runs one test of this package in a process of its own until it
// holds. It returns the pids the fixture named and what kills the process.
func holdFixture(t *testing.T, name string) (pids []int, kill func()) {
	t.Helper()
	tmp, err := os.MkdirTemp("", "kr") // for the fixture's files too: it removes none
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	file := filepath.Join(tmp, "pids")
	ctx, cancel := context.WithCancel(context.Background())
	pattern := "^" + filepath.Dir(name) + "$/^" + filepath.Base(name) + "$"
	if filepath.Dir(name) == "." {
		pattern = "^" + name + "$"
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run", pattern)
	cmd.Env = append(os.Environ(), holdEnv+"="+file, "TMPDIR="+tmp)
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	kill = func() { cancel(); _ = cmd.Wait() } // SIGKILL
	t.Cleanup(kill)
	appears(t, file)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids, kill
}
