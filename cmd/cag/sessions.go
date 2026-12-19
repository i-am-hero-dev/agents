package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/sessions"
)

const sessionsUsage = "usage: cag sessions [-root dir] [-since 168h] [-gap 10m] [repo dir (default .)]"

// busyWindow is how fresh a transcript must be for "waiting on a tool" to
// count as busy; older than that the agent was most likely interrupted.
const busyWindow = 2 * time.Minute

// runningCommands is a seam for tests.
var runningCommands = sessions.RunningCommands

func sessionsCmd(args []string) {
	if err := sessionsRun(args, os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		var ue usageError
		if errors.As(err, &ue) {
			fmt.Fprintln(os.Stderr, sessionsUsage)
			os.Exit(2)
		}
		die("sessions: %v", err)
	}
}

// sessionsRun prints the Claude Code sessions whose cwd is under a repo
// directory, read from the local transcripts (read-only).
func sessionsRun(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, sessionsUsage) }
	root := fs.String("root", "", "transcripts directory (default ~/.claude/projects)")
	since := fs.Duration("since", 7*24*time.Hour, "only sessions with activity in this window (0 = all)")
	gap := fs.Duration("gap", sessions.DefaultGap, "idle time that ends an activity burst")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return usageError{}
	}
	dir := "."
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}
	repo, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	var from time.Time
	if *since > 0 {
		from = time.Now().Add(-*since)
	}
	list, err := (&sessions.Reader{Root: *root, Gap: *gap}).List(from, repo)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no sessions under", repo)
		return nil
	}
	running, err := runningCommands(context.Background())
	if err != nil {
		// Busy then rests on the transcript alone; say so rather than fail.
		fmt.Fprintf(stderr, "cag: running commands unavailable: %v\n", err)
		running = nil
	}
	busy := sessions.Busy(list, running, time.Now(), busyWindow)
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TITLE\tBRANCH\tLAST\tSTATE\tGATES")
	for _, s := range list {
		state := "idle"
		if busy[s.ID] {
			state = "busy"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", clip(sessionTitle(s), 48), clip(dash(strings.Join(s.Branches, ",")), 40), ago(s.Last), state, gateSummary(s.Gates))
	}
	return tw.Flush()
}

func sessionTitle(s sessions.Session) string {
	switch {
	case s.Title != "":
		return s.Title
	case s.Prompt != "":
		return s.Prompt
	}
	return s.ID
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// gateSummary renders "commit 2, push 1, test 3 (1 failed)".
func gateSummary(gates []sessions.Gate) string {
	total := map[string]int{}
	failed := map[string]int{}
	for _, g := range gates {
		total[g.Kind]++
		if !g.OK {
			failed[g.Kind]++
		}
	}
	var kinds []string
	for k := range total {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	var parts []string
	for _, k := range kinds {
		p := fmt.Sprintf("%s %d", k, total[k])
		if failed[k] > 0 {
			p += fmt.Sprintf(" (%d failed)", failed[k])
		}
		parts = append(parts, p)
	}
	return dash(strings.Join(parts, ", "))
}
