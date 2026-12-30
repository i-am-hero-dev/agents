package keepertest

import (
	"context"
	"errors"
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
	reaperEnv = "AGENTS_TEST_REAPER" // "<keeper pid> <keeper start, unix ns> <the file with the agent's pid>"
	holdEnv   = "AGENTS_TEST_HOLD"   // the file a fixture writes its pids to before it holds
)

// armReaper starts a process that kills the agent's group and the keeper when
// the test ends or this test binary dies, at the latest after Unattended. These
// tests stop or kill the keeper, so its own Unattended cannot do it. tellAgent
// gives it the agent and starts that time anew; until then the agent is whatever
// the keeper started and the one that wrote its pid to agentFile.
func armReaper(t *testing.T, keeperPID int, agentFile string) (tellAgent func(*keeper.Info)) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d %d %s", reaperEnv, keeperPID, time.Now().UnixNano(), agentFile))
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
	return func(in *keeper.Info) {
		t.Helper()
		if _, err := fmt.Fprintln(stdin, in.AgentPID, in.Started.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
}

// reap is the reaper process.
func reap(args string) int {
	var keeperPID, agent int
	var keeperNS, agentNS int64
	f := strings.SplitN(args, " ", 3) // the path may have spaces
	if len(f) != 3 {
		return 2
	}
	if _, err := fmt.Sscan(f[0]+" "+f[1], &keeperPID, &keeperNS); err != nil || keeperPID <= 1 {
		return 2
	}
	told, testGone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(testGone)
		if _, err := fmt.Fscanln(os.Stdin, &agent, &agentNS); err != nil {
			return
		}
		close(told)
		_, _ = io.Copy(io.Discard, os.Stdin)
	}()
	known := false
	select {
	case <-told:
		known = true
	case <-testGone:
		select { // both can be ready
		case <-told:
			known = true
		default:
		}
	case <-time.After(Unattended):
	}
	if known {
		select {
		case <-testGone:
		case <-time.After(Unattended):
		}
	}
	// A pid that runs but is younger belongs to another process.
	keeperRuns := olderThan(keeperPID, time.Unix(0, keeperNS))
	var group int // the pid of the agent, which leads it
	var started int64
	if known {
		group, started = agent, agentNS
	} else {
		if keeperRuns {
			_ = syscall.Kill(keeperPID, syscall.SIGSTOP) // it starts nothing more
			for _, pid := range children(keeperPID) {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				_ = syscall.Kill(pid, syscall.SIGKILL) // it may not lead its group yet
			}
		}
		// An agent that ended is no child of the keeper any more, nor is what it left.
		group, started = writtenAgent(f[2])
	}
	// The group of an agent that ended is what it left.
	if group > 1 && (gone(group) || olderThan(group, time.Unix(0, started))) {
		_ = syscall.Kill(-group, syscall.SIGKILL)
	}
	if keeperRuns {
		_ = syscall.Kill(keeperPID, syscall.SIGKILL)
	}
	return 0
}

// writtenAgent is the pid that the agent wrote to file as its first act, and when; 0
// when it did not. The keeper makes each agent the leader of a group.
func writtenAgent(file string) (pid int, ns int64) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, 0
	}
	st, err := os.Stat(file)
	if err != nil {
		return 0, 0
	}
	if pid, err = strconv.Atoi(strings.TrimSpace(string(b))); err != nil {
		return 0, 0
	}
	return pid, st.ModTime().UnixNano()
}

// hold stops here when TestReaper_TheTestBinaryIsKilled runs the fixture: it
// tells the pids that must be gone later and waits to be killed.
func hold(t *testing.T, pids ...int) {
	t.Helper()
	if os.Getenv(holdEnv) == "" {
		return
	}
	ExitWithParent()
	tell(t, pids...)
	time.Sleep(2 * Unattended)
}

// tell writes the pids for holdFixture.
func tell(t *testing.T, pids ...int) {
	t.Helper()
	file := os.Getenv(holdEnv)
	if err := os.WriteFile(file+".tmp", []byte(strings.Trim(fmt.Sprint(pids), "[]")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		t.Fatal(err)
	}
}

// Each fixture is killed with SIGKILL while its keeper is stopped or gone: no
// cleanup runs and the keeper's Unattended cannot either.
func TestReaper_TheTestBinaryIsKilled(t *testing.T) {
	for _, name := range []string{
		"TestKill_AStoppedAgentTheKeeperCannotSignal/its_journal_is_full",
		"TestKill_AStoppedAgentTheKeeperCannotSignal/it_hangs",
		"TestKill_AKeeperThatIsGone",
		"TestKill_WhatAnEndedAgentLeft",
		"TestReaper_TheKeeperIsNotReady/killed",
		"TestReaper_TheKeeperIsNotReady/left_killed",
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

// The agent runs, or it ended and left a child ("left"), but the test does not get to
// know it: the wait for the keeper fails. The test runs itself in a second process, which fails by design.
func TestReaper_TheKeeperIsNotReady(t *testing.T) {
	for _, name := range []string{"runs", "hangs", "killed", "left", "left_killed"} {
		t.Run(name, func(t *testing.T) {
			if os.Getenv(holdEnv) != "" {
				notReady(t, name)
				return
			}
			if strings.HasSuffix(name, "killed") {
				t.Skip("a fixture of TestReaper_TheTestBinaryIsKilled")
			}
			pids, _ := holdFixture(t, "TestReaper_TheKeeperIsNotReady/"+name)
			for _, pid := range pids {
				if !wait(10*time.Second, func() bool { return gone(pid) }) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Errorf("%d outlived the test that did not see its keeper ready", pid)
				}
			}
		})
	}
}

// An agent that cannot record its pid starts nothing: the reaper would not find it.
func TestRecorded_NothingStartsWithoutThePid(t *testing.T) {
	for name, writable := range map[string]bool{"recorded": true, "not recorded": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			agentFile, started := filepath.Join(dir, `a "$b" file`), filepath.Join(dir, "started")
			if !writable {
				if err := os.Mkdir(agentFile, 0o700); err != nil { // nothing can be written to a folder
					t.Fatal(err)
				}
			}
			args := recorded(agentFile, `: > "`+started+`"; exit 0`)
			cmd := exec.Command(args[0], args[1:]...)
			err := cmd.Run()
			if (err == nil) != writable {
				t.Errorf("the agent ended with %v", err)
			}
			if _, err := os.Stat(started); (err == nil) != writable {
				t.Errorf("the script ran: %v, want %v", err == nil, writable)
			}
			if pid, _ := writtenAgent(agentFile); writable && pid != cmd.Process.Pid {
				t.Errorf("recorded pid %d, want %d", pid, cmd.Process.Pid)
			}
		})
	}
}

func notReady(t *testing.T, name string) {
	if strings.HasPrefix(name, "left") {
		notReadyLeft(t, name)
		return
	}
	ready := filepath.Join(t.TempDir(), "ready")
	startKeeperReady(t, func(ctx context.Context, dir string) (*keeper.Info, error) {
		in, err := keeper.WaitReady(ctx, dir)
		if err != nil {
			return nil, err
		}
		appears(t, ready)
		if name != "runs" {
			signal(t, in.KeeperPID, syscall.SIGSTOP)
		}
		if name == "killed" {
			hold(t, in.AgentPID, in.KeeperPID)
		}
		tell(t, in.AgentPID, in.KeeperPID)
		return nil, errors.New("forced: not ready")
	}, `trap '' HUP; : > "`+ready+`"; exec sleep 300`)
}

// notReadyLeft fails, or is killed, after the end of the agent is recorded.
func notReadyLeft(t *testing.T, name string) {
	script, file := leavesAChild(t)
	startKeeperReady(t, func(ctx context.Context, dir string) (*keeper.Info, error) {
		in, err := keeper.WaitReady(ctx, dir)
		if err != nil {
			return nil, err
		}
		child := childLeft(t, dir, file)
		if name == "left_killed" {
			hold(t, child, in.KeeperPID)
		}
		tell(t, child, in.KeeperPID)
		return nil, errors.New("forced: not ready")
	}, script)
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
