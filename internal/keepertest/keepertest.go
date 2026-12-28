// Package keepertest ends the keepers that a test started.
package keepertest

import (
	"context"
	"os"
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

// Kill kills the agent of the keeper in dir, which outlives its controllers
// by design, with its process group, waits for exit.json, the last file the
// keeper creates, and kills the keeper. After it the test can remove dir: a
// keeper still writing there would leave the folder behind. A dir without a
// running keeper is fine; an agent whose keeper is gone is killed too.
func Kill(t testing.TB, dir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := keeper.Attach(ctx, dir, 0)
	in, ierr := keeper.ReadInfo(dir)
	if err != nil {
		if _, xerr := keeper.ReadExit(dir); ierr == nil && xerr != nil {
			_ = syscall.Kill(-in.AgentPID, syscall.SIGKILL)
		}
		return
	}
	defer c.Close()
	if ierr == nil && in.KeeperPID != os.Getpid() {
		// It answered just now, so the pid is still the keeper's.
		defer func() { _ = syscall.Kill(in.KeeperPID, syscall.SIGKILL) }()
	}
	_, _, _ = c.Signal(ctx, "cleanup", keeper.SigKill)
	for {
		if _, err := keeper.ReadExit(dir); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Errorf("the keeper in %s did not record the end of its agent", dir)
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}
