package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Recorded shapes of `lsof -a -d cwd -c zsh -c bash -Fpn` and `ps -o pid=,lstart=,command=`.
const recordedLsof = `p449
fcwd
n/Users/me
p17595
fcwd
n/work/app
p17600
fcwd
n/work/app
p17700
fcwd
n/work/app/pkg
p17800
fcwd
n/work/other
`

const snap = `/bin/zsh -c source /Users/me/.claude/shell-snapshots/snapshot-zsh-1.sh 2>/dev/null || true && \builtin setopt NO_EXTENDED_GLOB 2>/dev/null || true && `

var recordedPS = strings.Join([]string{
	`  449 Sat Nov 28 09:00:00 2026     -zsh`,
	` 17595 Sat Nov 28 12:29:13 2026     ` + snap + `eval 'sleep 30' \< /dev/null && pwd -P >| /tmp/claude-1-cwd`,
	` 17600 Sat Nov 28 12:29:13 2026     ` + snap + `eval 'sleep 30' \< /dev/null && pwd -P >| /tmp/claude-1-cwd`,
	` 17700 Sat Nov  8 08:05:09 2026     ` + snap + `eval 'echo '"'"'hi'"'"'\012go test ./...' < /dev/null`,
	` 17800 Sat Nov 28 12:30:00 2026     ` + snap + `eval 'tail -f log' && pwd -P >| /tmp/claude-2-cwd`,
	` 17900 Sat Nov 28 12:30:00 2026     ` + snap + `no wrapper here`,
}, "\n") + "\n"

// fakeExec answers lsof and ps from recordings and records the argv.
type fakeExec struct {
	calls            [][]string
	lsofOut, psOut   string
	lsofExit, psExit int
	lsofErr, psErr   error
}

func (f *fakeExec) run(_ context.Context, name string, args ...string) ([]byte, int, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if strings.HasSuffix(name, "lsof") {
		return []byte(f.lsofOut), f.lsofExit, f.lsofErr
	}
	return []byte(f.psOut), f.psExit, f.psErr
}

func TestRunningDarwin(t *testing.T) {
	f := &fakeExec{lsofOut: recordedLsof, lsofExit: 1, psOut: recordedPS}
	got, err := Scanner{Exec: f.run, GOOS: "darwin"}.Running(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || f.calls[0][0] != "/usr/sbin/lsof" || f.calls[1][0] != "/bin/ps" {
		t.Fatalf("calls = %v", f.calls)
	}
	if want := "-p"; f.calls[1][len(f.calls[1])-2] != want || f.calls[1][len(f.calls[1])-1] != "449,17595,17600,17700,17800" {
		t.Errorf("ps argv = %v", f.calls[1])
	}
	app := got["/work/app"]
	if len(app) != 1 || app[0].Command != "sleep 30" || app[0].PID != 17595 {
		t.Errorf("wrapper and subshell must be listed once: %+v", app)
	}
	if want := time.Date(2026, 11, 28, 12, 29, 13, 0, time.Local); !app[0].StartedAt.Equal(want) {
		t.Errorf("started = %v", app[0].StartedAt)
	}
	pkg := got["/work/app/pkg"]
	if len(pkg) != 1 || pkg[0].Command != "echo 'hi' go test ./..." {
		t.Errorf("quote and newline unescaping: %+v", pkg)
	}
	if want := time.Date(2026, 11, 8, 8, 5, 9, 0, time.Local); !pkg[0].StartedAt.Equal(want) {
		t.Errorf("single-digit day: %v", pkg[0].StartedAt)
	}
	if o := got["/work/other"]; len(o) != 1 || o[0].Command != "tail -f log" {
		t.Errorf("no < /dev/null variant: %+v", o)
	}
	if _, ok := got["/Users/me"]; ok {
		t.Error("a login shell is not an agent command")
	}
	// 17900 is not in lsof's answer, so it is not reported either.
	if n := len(got); n != 3 {
		t.Errorf("cwds = %d: %v", n, got)
	}
}

func TestRunningDarwinFallbackCommand(t *testing.T) {
	ps := ` 5 Sat Nov 28 12:30:00 2026     ` + snap + `no wrapper here` + "\n"
	f := &fakeExec{lsofOut: "p5\nfcwd\n/x\nn/x\n", psOut: ps}
	got, err := Scanner{Exec: f.run, GOOS: "darwin"}.Running(context.Background())
	if err != nil || len(got["/x"]) != 1 || !strings.Contains(got["/x"][0].Command, "no wrapper here") {
		t.Errorf("got %v err %v", got, err)
	}
}

func TestRunningErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	cases := []struct {
		name string
		s    Scanner
		f    *fakeExec
		want string
	}{
		{"lsof fails", Scanner{GOOS: "darwin"}, &fakeExec{lsofErr: boom}, "lsof"},
		{"lsof exit 1 without output", Scanner{GOOS: "darwin"}, &fakeExec{lsofExit: 1}, "exited 1"},
		{"lsof exit 2", Scanner{GOOS: "darwin"}, &fakeExec{lsofExit: 2, lsofOut: recordedLsof}, "exited 2"},
		{"ps fails", Scanner{GOOS: "darwin"}, &fakeExec{lsofOut: recordedLsof, psErr: boom}, "ps"},
		{"ps exit 2", Scanner{GOOS: "darwin"}, &fakeExec{lsofOut: recordedLsof, psExit: 2}, "ps exited 2"},
		{"unsupported", Scanner{GOOS: "windows"}, &fakeExec{}, "not supported on windows"},
	}
	for _, c := range cases {
		c.s.Exec = c.f.run
		if _, err := c.s.Running(ctx); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// ps exit 1 (a pid vanished) with rows is fine; lsof empty means nothing to ask ps about.
	f := &fakeExec{lsofOut: recordedLsof, psOut: recordedPS, psExit: 1}
	if got, err := (Scanner{Exec: f.run, GOOS: "darwin"}).Running(ctx); err != nil || len(got) != 3 {
		t.Errorf("ps exit 1 with rows: %v %v", got, err)
	}
	f = &fakeExec{lsofOut: ""}
	got, err := Scanner{Exec: f.run, GOOS: "darwin"}.Running(ctx)
	if err != nil || len(got) != 0 || len(f.calls) != 1 {
		t.Errorf("no shells: %v %v calls=%v", got, err, f.calls)
	}
}

func TestRunningLinuxProc(t *testing.T) {
	proc := t.TempDir()
	mk := func(pid, comm, cwd string) {
		os.MkdirAll(filepath.Join(proc, pid), 0o755)
		os.WriteFile(filepath.Join(proc, pid, "comm"), []byte(comm+"\n"), 0o644)
		if cwd != "" {
			os.Symlink(cwd, filepath.Join(proc, pid, "cwd"))
		}
	}
	mk("100", "bash", "/work/app")
	mk("101", "vim", "/work/app")                  // not a shell
	mk("102", "zsh", "")                           // cwd unreadable
	os.MkdirAll(filepath.Join(proc, "103"), 0o755) // no comm
	os.MkdirAll(filepath.Join(proc, "self"), 0o755)
	ps := ` 100 Sat Nov 28 12:29:13 2026     ` + strings.ReplaceAll(snap, "/bin/zsh", "/bin/bash") + `eval 'make build' < /dev/null` + "\n"
	f := &fakeExec{psOut: ps}
	got, err := Scanner{Exec: f.run, GOOS: "linux", ProcDir: proc}.Running(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0][0] != "/bin/ps" || f.calls[0][len(f.calls[0])-1] != "100" {
		t.Errorf("calls = %v", f.calls)
	}
	if c := got["/work/app"]; len(c) != 1 || c[0].Command != "make build" {
		t.Errorf("got %v", got)
	}
	if _, err := (Scanner{GOOS: "linux", ProcDir: filepath.Join(proc, "none")}).Running(context.Background()); err == nil {
		t.Error("missing /proc must error")
	}
}

func TestCommandsIn(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	running := map[string][]Command{
		"/w":         {{PID: 2, Command: "b", StartedAt: t0.Add(time.Minute)}},
		"/w/sub":     {{PID: 3, Command: "c", StartedAt: t0}},
		"/w2":        {{PID: 4, Command: "other"}},
		"/elsewhere": {{PID: 5}},
	}
	got := CommandsIn("/w", running)
	if len(got) != 2 || got[0].Command != "c" || got[1].Command != "b" {
		t.Errorf("got %+v (equal or under, oldest first, /w2 excluded)", got)
	}
	if len(CommandsIn("/w/", running)) != 2 {
		t.Error("trailing slash")
	}
	if len(CommandsIn("/none", running)) != 0 {
		t.Error("no match")
	}
	same := CommandsIn("/s", map[string][]Command{"/s": {{PID: 9}, {PID: 8}}})
	if !reflect.DeepEqual([]int{same[0].PID, same[1].PID}, []int{8, 9}) {
		t.Errorf("ties by pid: %+v", same)
	}
}

// The real tools on this machine: must not error, whatever they find.
func TestRunningCommandsReal(t *testing.T) {
	if _, err := os.Stat("/usr/sbin/lsof"); err != nil {
		t.Skip("no lsof")
	}
	if _, err := RunningCommands(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOsExec(t *testing.T) {
	out, exit, err := osExec(context.Background(), "/bin/sh", "-c", "echo hi; exit 3")
	if err != nil || exit != 3 || strings.TrimSpace(string(out)) != "hi" {
		t.Errorf("%q %d %v", out, exit, err)
	}
	if _, _, err := osExec(context.Background(), "/nonexistent/bin"); err == nil {
		t.Error("missing binary must be an error")
	}
}

func TestParseLsofIgnoresJunk(t *testing.T) {
	got := parseLsof([]byte("nno-pid-yet\np12\nn/a\npX\nn/ignored-pid0\n"))
	if !reflect.DeepEqual(got, map[int]string{12: "/a"}) {
		t.Errorf("got %v", got)
	}
}
