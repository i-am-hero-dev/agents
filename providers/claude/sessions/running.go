package sessions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Command is a command Claude Code started in a shell that is still running.
type Command struct {
	PID       int       // the shell that runs it
	Cwd       string    // the shell's working directory
	Command   string    // what the agent asked for, wrapper removed, whitespace collapsed
	StartedAt time.Time // the shell's start time
}

// ExecFunc runs a program and returns its stdout and exit code. err is only
// for failing to run it at all; a non-zero exit is not an error here, because
// lsof exits 1 with a valid answer.
type ExecFunc func(ctx context.Context, name string, args ...string) (out []byte, exit int, err error)

// Scanner finds running agent commands. The zero value uses the real system;
// the fields exist so tests can feed recorded lsof/ps output and a fake /proc.
type Scanner struct {
	Exec    ExecFunc // nil: os/exec
	GOOS    string   // "" means runtime.GOOS
	ProcDir string   // "" means /proc (Linux only)
}

// Full paths: a launchd or cron job starts with a PATH that lacks /usr/sbin.
const (
	lsofPath = "/usr/sbin/lsof"
	psPath   = "/bin/ps"
)

// agentShell marks a shell that Claude Code started for a Bash tool call: it
// sources a snapshot from this directory.
const agentShell = "/.claude/shell-snapshots/"

// RunningCommands lists the commands Claude Code started that are running now,
// keyed by the shell's cwd. It works on macOS (lsof + ps) and Linux (/proc +
// ps); elsewhere it returns an error.
func RunningCommands(ctx context.Context) (map[string][]Command, error) {
	return Scanner{}.Running(ctx)
}

// Running is RunningCommands on this Scanner.
func (s Scanner) Running(ctx context.Context) (map[string][]Command, error) {
	goos := s.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	run := s.Exec
	if run == nil {
		run = osExec
	}
	var cwds map[int]string
	switch goos {
	case "darwin":
		// lsof exits 1 when some listed process has nothing to report; its output is still the answer.
		out, exit, err := run(ctx, lsofPath, "-a", "-d", "cwd", "-c", "zsh", "-c", "bash", "-Fpn")
		if err != nil {
			return nil, fmt.Errorf("sessions: lsof: %w", err)
		}
		if exit != 0 && !(exit == 1 && len(out) > 0) {
			return nil, fmt.Errorf("sessions: lsof exited %d", exit)
		}
		cwds = parseLsof(out)
	case "linux":
		var err error
		if cwds, err = s.procCwds(); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("sessions: RunningCommands is not supported on %s", goos)
	}
	res := map[string][]Command{}
	if len(cwds) == 0 {
		return res, nil
	}
	pids := make([]int, 0, len(cwds))
	for p := range cwds {
		pids = append(pids, p)
	}
	sort.Ints(pids)
	ids := make([]string, len(pids))
	for i, p := range pids {
		ids[i] = strconv.Itoa(p)
	}
	out, exit, err := run(ctx, psPath, "-o", "pid=,lstart=,command=", "-p", strings.Join(ids, ","))
	if err != nil {
		return nil, fmt.Errorf("sessions: ps: %w", err)
	}
	// ps exits 1 when some pid is already gone; the rows it did print are valid.
	if exit != 0 && exit != 1 {
		return nil, fmt.Errorf("sessions: ps exited %d", exit)
	}
	for _, c := range parsePS(out, cwds) {
		dup := false
		// The wrapper shell and the subshell it forks both match; list one.
		for _, o := range res[c.Cwd] {
			if o.Command == c.Command && o.StartedAt.Equal(c.StartedAt) {
				dup = true
				break
			}
		}
		if !dup {
			res[c.Cwd] = append(res[c.Cwd], c)
		}
	}
	return res, nil
}

// CommandsIn returns the commands running in worktree or a directory under it.
func CommandsIn(worktree string, running map[string][]Command) []Command {
	var out []Command
	worktree = strings.TrimSuffix(worktree, "/")
	prefix := worktree + "/"
	for cwd, list := range running {
		if cwd == worktree || strings.HasPrefix(cwd, prefix) {
			out = append(out, list...)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].PID < out[j].PID
	})
	return out
}

func osExec(ctx context.Context, name string, args ...string) ([]byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return stdout.Bytes(), ee.ExitCode(), nil
	}
	return stdout.Bytes(), 0, err
}

// parseLsof reads `lsof -Fpn` output: "p<pid>" then "n<path>" lines.
func parseLsof(out []byte) map[int]string {
	cwds := map[int]string{}
	pid := 0
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			pid, _ = strconv.Atoi(line[1:])
		case strings.HasPrefix(line, "n") && pid > 0:
			cwds[pid] = line[1:]
		}
	}
	return cwds
}

// procCwds is the Linux counterpart of lsof: the cwd of every zsh/bash process.
func (s Scanner) procCwds() (map[int]string, error) {
	dir := s.ProcDir
	if dir == "" {
		dir = "/proc"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("sessions: %w", err)
	}
	cwds := map[int]string{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(dir, e.Name(), "comm"))
		if err != nil {
			continue
		}
		if c := strings.TrimSpace(string(comm)); c != "zsh" && c != "bash" {
			continue
		}
		cwd, err := os.Readlink(filepath.Join(dir, e.Name(), "cwd"))
		if err != nil {
			continue
		}
		cwds[pid] = cwd
	}
	return cwds, nil
}

var (
	psLine = regexp.MustCompile(`^\s*(\d+)\s+(\w{3}\s+\w{3}\s+\d+\s+\d+:\d+:\d+\s+\d{4})\s+(.*)$`)
	// The agent's command sits in eval '…', optionally followed by < /dev/null and the cwd probe.
	agentEval = regexp.MustCompile(`(?s)eval '(.*)'(?: \\?< /dev/null)?(?: && pwd -P.*)?$`)
)

// parsePS keeps the rows of cwds' pids whose command line mentions the agent shell snapshot.
func parsePS(out []byte, cwds map[int]string) []Command {
	var res []Command
	for _, line := range strings.Split(string(out), "\n") {
		m := psLine.FindStringSubmatch(line)
		if m == nil || !strings.Contains(m[3], agentShell) {
			continue
		}
		pid, _ := strconv.Atoi(m[1])
		cwd, ok := cwds[pid]
		if !ok {
			continue
		}
		started, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", strings.Join(strings.Fields(m[2]), " "), time.Local)
		if err != nil {
			continue
		}
		res = append(res, Command{PID: pid, Cwd: cwd, Command: agentCommand(m[3]), StartedAt: started})
	}
	return res
}

// agentCommand strips the wrapper: the eval '…' payload, with ps's \012 for
// newline and the shell's '"'"' for a quote undone, whitespace collapsed.
func agentCommand(cmdline string) string {
	cmd := cmdline
	if m := agentEval.FindStringSubmatch(cmdline); m != nil {
		cmd = strings.ReplaceAll(m[1], `'"'"'`, `'`)
	}
	cmd = strings.ReplaceAll(cmd, `\012`, "\n")
	return strings.Join(strings.Fields(cmd), " ")
}
