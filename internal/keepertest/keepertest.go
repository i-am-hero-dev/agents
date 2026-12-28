// Package keepertest ends the keepers that a test started.
package keepertest

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/keeper"
)

// Unattended is for every keeper that a test starts as a process. A test that
// is killed or times out runs no cleanup; its keepers then end by themselves.
const Unattended = 30 * time.Second

// ExitWithParent ends this process when the one that started it is gone. It is
// for a host that a test starts to kill it: with the test gone nobody would.
func ExitWithParent() {
	parent := os.Getppid()
	go func() {
		for ; parent > 1 && os.Getppid() == parent; time.Sleep(200 * time.Millisecond) {
		}
		os.Exit(4)
	}()
}

const (
	termGrace = time.Second     // for the agent to end by itself after SIGTERM
	killWait  = 5 * time.Second // for the end to be seen after SIGKILL
)

// Kill ends the agent of the keeper in dir, which outlives its controllers by
// design, and then the keeper. The agent's process group gets SIGTERM and,
// after a short grace, SIGKILL. The signals go to the group directly, not
// through the keeper: one that hangs or cannot write its journal delivers none.
// The keeper is killed last, as its Unattended is what ends an agent that is
// left. Kill waits for exit.json, the last file the keeper creates, so the
// test can remove dir after it: a keeper still writing there would leave the
// folder behind. A dir without a running keeper is fine; an agent whose keeper
// is gone is killed too.
func Kill(t testing.TB, dir string) {
	t.Helper()
	in, err := keeper.ReadInfo(dir)
	if err != nil {
		return // no keeper got ready here
	}
	recorded := func() bool { _, err := keeper.ReadExit(dir); return err == nil }
	alive := listener(filepath.Join(dir, "sock")) == in.KeeperPID
	ended := recorded() // read before the pid is looked at: the agent may end now
	switch {
	case gone(in.AgentPID):
		// A group without its leader is what the agent left, unless it ended so
		// long ago that its pid had another owner since.
		if alive || time.Since(in.Started) < time.Hour {
			_ = syscall.Kill(-in.AgentPID, syscall.SIGKILL)
		}
		if alive {
			wait(killWait, recorded)
		}
	case ended: // another process has the pid now
	case alive || olderThan(in.AgentPID, in.Started):
		_ = syscall.Kill(-in.AgentPID, syscall.SIGTERM)
		wait(termGrace, func() bool { return recorded() || gone(in.AgentPID) })
		// Also when the agent ended: a child of it may have ignored SIGTERM.
		_ = syscall.Kill(-in.AgentPID, syscall.SIGKILL)
		if !wait(killWait, func() bool { return gone(in.AgentPID) }) {
			t.Errorf("the agent %d of the keeper in %s is still there", in.AgentPID, dir)
		}
		if alive && !wait(killWait, recorded) {
			t.Logf("the keeper in %s did not record the end of its agent", dir)
		}
	default:
		t.Errorf("the process %d runs, but is not known to be the agent of the keeper in %s", in.AgentPID, dir)
	}
	if alive && in.KeeperPID != os.Getpid() {
		_ = syscall.Kill(in.KeeperPID, syscall.SIGKILL)
	}
}

// wait polls until done reports true, at most for d.
func wait(d time.Duration, done func() bool) bool {
	for end := time.Now().Add(d); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			return false
		}
	}
	return true
}
