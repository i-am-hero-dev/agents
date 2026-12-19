package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/i-am-hero-dev/agents/providers/claude/client"
)

const attachUsage = "usage: cag attach [-dir workdir] [-claude binary] <session-id> [extra claude args]"

// attachCmd opens a session in this terminal the way client.Session expects:
// it takes the session's lock (next to its transcript), runs claude --resume
// <id> on this terminal, and drops the lock when claude exits. A host that
// Released the session gets a held-elsewhere error until then.
func attachCmd(args []string) {
	code, err := attachRun(args, os.Stdin, os.Stdout, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	var ue usageError
	if errors.As(err, &ue) {
		fmt.Fprintln(os.Stderr, attachUsage)
		os.Exit(2)
	}
	if err != nil {
		die("attach: %v", err)
	}
	os.Exit(code)
}

func attachRun(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("attach", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "the session's working directory (its transcript folder holds the lock)")
	bin := fs.String("claude", "claude", "claude binary")
	if err := fs.Parse(args); err != nil {
		return 0, err
	}
	if fs.NArg() < 1 {
		return 0, usageError{}
	}
	id := fs.Arg(0)
	lockDir, err := client.ProjectDir(*dir)
	if err != nil {
		return 0, err
	}
	lock, err := client.LockSession(lockDir, id, fmt.Sprintf("cag attach pid %d", os.Getpid()))
	if err != nil {
		return 0, err
	}
	defer lock.Unlock()

	cmd := exec.Command(*bin, append([]string{"--resume", id}, fs.Args()[1:]...)...)
	cmd.Dir = *dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 0, err
}
