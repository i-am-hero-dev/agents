// Command cag is a command-line runner for Claude Code agents — the CLI over
// the agents library. It runs agents locally, in containers, or over SSH,
// and fans batches of tasks across a fleet from a YAML file, without writing Go.
//
//	cag run --transport ssh --host gpu-box "summarize the test failures"
//	cag fleet tasks.yaml
//
// Note: the SDK library packages have no external runtime deps; this CLI binary
// additionally uses gopkg.in/yaml.v3 for the fleet config.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
)

// quietLogger suppresses the SDK's info logs so the CLI prints only its own
// output; SDK warnings/errors still surface on stderr.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

const usage = `cag — a runner for Claude Code agents (local, docker, ssh, fleet)

usage:
  cag run [flags] "<prompt>"     run a single agent
  cag fleet <config.yaml>        run a batch of tasks across a fleet
  cag trace <rec.jsonl | dir>    render a recording (or dir) as an HTML trace page
  cag runs <store dir> [runID]   list durable graph runs (running/crashed/paused/done) or print one run's log
  cag pause <store dir> <runID> ask a durable graph run to stop before its next node
  cag attach <session-id>        open a client.Session in this terminal (takes its lock, runs claude --resume)
  cag sessions [dir]             list the Claude Code sessions of a repo (title, branches, last activity, busy/idle, gates)
  cag version                    print version

run 'cag run -h' or 'cag fleet -h' for flags.`

var version = "dev" // stamped by goreleaser via -ldflags on release builds

// resolveVersion reports the binary's version. Release builds carry it in
// version; `go install`-built ones do not (no ldflags), so fall back to the
// module version the go tool recorded — otherwise `go install ...@v0.2.0`, the
// primary install path, reports "dev". A build from a working tree yields a
// pseudo-version (suffixed "+dirty" for uncommitted changes), which is a
// truthful answer to "what am I running". "(devel)" comes back instead when the
// go tool has no VCS info to work from (e.g. -buildvcs=false).
func resolveVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return version
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		runCmd(os.Args[2:])
	case "fleet":
		fleetCmd(os.Args[2:])
	case "trace":
		traceCmd(os.Args[2:])
	case "pause":
		pauseCmd(os.Args[2:])
	case "runs":
		runsCmd(os.Args[2:])
	case "sessions":
		sessionsCmd(os.Args[2:])
	case "attach":
		attachCmd(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Printf("cag %s\n", resolveVersion())
	case "help", "-h", "--help":
		fmt.Println(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s\n", os.Args[1], usage)
		os.Exit(2)
	}
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "cag: "+format+"\n", args...)
	os.Exit(1)
}
