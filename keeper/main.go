package keeper

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Main runs a keeper from command-line arguments and returns the exit code,
// for a host app's own subcommand (e.g. `myapp keep ...`):
//
//	-dir DIR [-tracker claude|pi] [-workdir DIR] [-linger 10m] [-unattended D]
//	[-max-journal N] [-max-stderr N] [-sync] -- AGENT ARGV...
//
// The agent gets the keeper's environment. SIGTERM or SIGINT to the keeper
// ends the agent too. Errors go to stderr.
func Main(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("keep", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfg Config
	tracker := fs.String("tracker", "", `control protocol to track ("claude", "pi" or empty)`)
	fs.StringVar(&cfg.Dir, "dir", "", "keeper directory (created 0700, must be empty)")
	fs.StringVar(&cfg.WorkDir, "workdir", "", "agent working directory")
	fs.DurationVar(&cfg.Linger, "linger", 0, "keep serving this long after the agent exited (default 10m)")
	fs.DurationVar(&cfg.Unattended, "unattended", 0, "end the agent when no controller was attached for this long (default never)")
	fs.Int64Var(&cfg.MaxJournal, "max-journal", 0, "journal size cap in bytes (default 1 GiB)")
	fs.Int64Var(&cfg.MaxStderr, "max-stderr", 0, "stderr.log cap in bytes (default 4 MiB)")
	fs.BoolVar(&cfg.Sync, "sync", false, "fsync every journal record")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if cfg.Unattended < 0 {
		fmt.Fprintln(stderr, "keep: -unattended must not be negative")
		return 2
	}
	cfg.Args = fs.Args()
	t, ok := NewTracker(*tracker)
	if !ok {
		fmt.Fprintf(stderr, "keep: unknown tracker %q\n", *tracker)
		return 2
	}
	cfg.Tracker = t
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := Run(ctx, cfg); err != nil {
		fmt.Fprintln(stderr, "keep:", err)
		return 1
	}
	return 0
}

// WaitReady waits until the keeper in dir wrote keeper.json (its socket
// listens) or ctx ends.
func WaitReady(ctx context.Context, dir string) (*Info, error) {
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for {
		if in, err := ReadInfo(dir); err == nil {
			return in, nil
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("keeper: not ready in %s: %w", dir, ctx.Err())
		case <-t.C:
		}
	}
}
