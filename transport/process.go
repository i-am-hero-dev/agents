package transport

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/i-am-hero-dev/agents/internal/procgroup"
)

// Stdio wires a process's standard streams, with exec.Cmd's semantics: a nil
// Stdin asks for a pipe (Process.Stdin), a nil Stdout asks for a pipe
// (Process.Stdout). Stderr nil discards.
type Stdio struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Process is one started claude process, wherever it runs. The runner and
// client drive every transport through it.
type Process interface {
	// Stdin is the write end of the stdin pipe, or nil if Stdio.Stdin was set.
	Stdin() io.WriteCloser
	// Stdout is the read end of the stdout pipe, or nil if Stdio.Stdout was set.
	Stdout() io.Reader
	// Wait blocks until the process exits. With a Stdout pipe, read it to EOF
	// first (exec.Cmd rules). The error carries ExitCode() for a non-zero exit.
	Wait() error
	// Stop asks the process to end (SIGTERM or the backend's equivalent) and
	// forces it (SIGKILL) if done has not closed within grace. It blocks until
	// done closes or the force has been sent. Safe to call more than once.
	Stop(grace time.Duration, done <-chan struct{})
	// State is the OS record of a finished local process; nil for processes
	// that do not run on this host.
	State() *os.ProcessState
}

// Starter is an optional Transport capability: start the process itself
// instead of handing back an *exec.Cmd. The Docker Engine API backend uses it,
// because its stdio is an HTTP attach stream, not an OS pipe.
type Starter interface {
	Start(ctx context.Context, args []string, opt CommandOpts, stdio Stdio) (Process, error)
}

// Start launches args through t: via t.Start when t is a Starter, otherwise
// via t.Command in its own process group (so Stop reaches the CLI's children).
func Start(ctx context.Context, t Transport, args []string, opt CommandOpts, stdio Stdio) (Process, error) {
	if s, ok := t.(Starter); ok {
		return s.Start(ctx, args, opt, stdio)
	}
	cmd := t.Command(ctx, args, opt)
	procgroup.Setup(cmd)
	p := &execProcess{cmd: cmd}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdio.Stdin, stdio.Stdout, stdio.Stderr
	var err error
	if stdio.Stdin == nil {
		if p.stdin, err = cmd.StdinPipe(); err != nil {
			return nil, fmt.Errorf("stdin pipe: %w", err)
		}
	}
	if stdio.Stdout == nil {
		if p.stdout, err = cmd.StdoutPipe(); err != nil {
			return nil, fmt.Errorf("stdout pipe: %w", err)
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return p, nil
}

// execProcess is Process over a local *exec.Cmd (Local, DockerExec, DockerRun,
// SSH, and any custom Transport).
type execProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.Reader
}

func (p *execProcess) Stdin() io.WriteCloser   { return p.stdin }
func (p *execProcess) Stdout() io.Reader       { return p.stdout }
func (p *execProcess) Wait() error             { return p.cmd.Wait() }
func (p *execProcess) State() *os.ProcessState { return p.cmd.ProcessState }
func (p *execProcess) Stop(grace time.Duration, done <-chan struct{}) {
	procgroup.KillGraceful(p.cmd, grace, done)
}
