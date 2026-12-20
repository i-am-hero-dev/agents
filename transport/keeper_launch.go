package transport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// KeeperLaunch describes the keeper executable, its arguments and environment.
// The launcher must keep its output independent of the host's open pipes.
type KeeperLaunch struct {
	Path    string
	Args    []string
	Env     []string
	LogPath string
}

// StartedKeeper identifies the actual keeper process, not a launcher shim.
// Stop must affect only this launch. Exited is optional and sends one result
// if the launcher can observe an exit before the keeper becomes ready.
type StartedKeeper struct {
	PID    int
	Exited <-chan error
	Stop   func(context.Context) error
}

// KeeperLauncher starts a keeper outside the host's lifecycle. The context
// bounds startup only. If startup returns an error, the launcher must clean
// up any process it started.
type KeeperLauncher func(context.Context, KeeperLaunch) (StartedKeeper, error)

func startDetachedKeeper(ctx context.Context, spec KeeperLaunch) (StartedKeeper, error) {
	if err := ctx.Err(); err != nil {
		return StartedKeeper{}, err
	}
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Env = spec.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	log, err := os.OpenFile(spec.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return StartedKeeper{}, fmt.Errorf("keeper log: %w", err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return StartedKeeper{}, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return StartedKeeper{
		PID: cmd.Process.Pid, Exited: exited,
		Stop: func(context.Context) error { return cmd.Process.Signal(syscall.SIGTERM) },
	}, nil
}

func abortKeeper(ctx context.Context, started StartedKeeper, cause error) error {
	if started.Stop == nil {
		return cause
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	stopErr := started.Stop(cleanup)
	if errors.Is(stopErr, os.ErrProcessDone) {
		stopErr = nil
	}
	return errors.Join(cause, stopErr)
}
