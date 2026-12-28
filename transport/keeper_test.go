package transport

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/internal/keepertest"
	"github.com/i-am-hero-dev/agents/keeper"
)

// The test binary is also the keeper (TRANSPORT_TEST_KEEPER=1).
func TestMain(m *testing.M) {
	if os.Getenv("TRANSPORT_TEST_KEEPER") == "1" {
		os.Exit(keeper.Main(os.Args[1:], os.Stderr))
	}
	os.Exit(m.Run())
}

// shAgent runs a shell script as the agent.
type shAgent struct{ script string }

func (s shAgent) Command(ctx context.Context, args []string, opt CommandOpts) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "sh", "-c", s.script)
	cmd.Dir = opt.WorkDir
	return cmd
}

// echoScript answers each line with "got:<line>"; "exit N" exits with N.
const echoScript = `while IFS= read -r l; do case "$l" in exit*) exit ${l#exit } ;; esac; echo "got:$l"; done`

func kept(t *testing.T, script string) Keeper {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp("/tmp", "kt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	dir := filepath.Join(base, "k")
	t.Cleanup(func() { keepertest.Kill(t, dir) })
	return Keeper{
		Inner: shAgent{script}, KeeperArgv: []string{exe}, Env: []string{"TRANSPORT_TEST_KEEPER=1"},
		Dir: dir, Linger: 100 * time.Millisecond, Unattended: keepertest.Unattended,
	}
}

func startKept(t *testing.T, k Keeper) *KeeperProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := k.Start(ctx, nil, CommandOpts{WorkDir: t.TempDir()}, Stdio{})
	if err != nil {
		t.Fatal(err)
	}
	return p.(*KeeperProcess)
}

func TestKeeperStdoutPipe(t *testing.T) {
	p := startKept(t, kept(t, echoScript))
	if p.Dir() == "" || p.Epoch() != 1 || !p.Snapshot().Running || p.State() != nil {
		t.Fatalf("process: dir %q epoch %d snap %+v", p.Dir(), p.Epoch(), p.Snapshot())
	}
	if _, err := p.Stdin().Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	out := bufio.NewReader(p.Stdout())
	if line, err := out.ReadString('\n'); err != nil || line != "got:hello\n" {
		t.Fatalf("stdout %q %v", line, err)
	}
	if _, err := p.NextLine(context.Background()); err == nil {
		t.Fatal("NextLine while Stdout is in use")
	}
	if err := p.Stdin().Close(); err != nil {
		t.Fatal(err)
	}
	if rest, err := io.ReadAll(out); err != nil || len(rest) != 0 {
		t.Fatalf("after eof: %q %v", rest, err)
	}
	if err := p.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if err := p.Stdin().Close(); err != nil {
		t.Fatalf("eof after exit: %v", err)
	}
}

func TestKeeperLinesDetachReattach(t *testing.T) {
	k := kept(t, echoScript)
	p := startKept(t, k)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.Stdin().Write([]byte("one\n")); err != nil {
		t.Fatal(err)
	}
	in, err := p.NextLine(ctx)
	if err != nil || !in.In || string(in.Text) != "one" || in.Seq != 1 {
		t.Fatalf("in line %+v %v", in, err)
	}
	// The write's outcome and the agent's answer, in either order.
	var out, done Line
	for out.Seq == 0 || done.Seq == 0 {
		l, err := p.NextLine(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if l.Done {
			done = l
		} else {
			out = l
		}
	}
	if out.In || string(out.Text) != "got:one" || done.Ref != 1 || done.Failed {
		t.Fatalf("out %+v done %+v", out, done)
	}
	if p.Stdout() != nil {
		t.Fatal("Stdout while NextLine is in use")
	}
	if err := p.Detach(); err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); !errors.Is(err, ErrDetached) {
		t.Fatalf("wait after detach: %v", err)
	}
	if _, err := p.NextLine(ctx); !errors.Is(err, ErrDetached) {
		t.Fatalf("next after detach: %v", err)
	}

	p2, err := Reattach(ctx, k.Dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	if p2.Epoch() != 2 || p2.Snapshot().LastSeq != 3 {
		t.Fatalf("reattach: epoch %d snap %+v", p2.Epoch(), p2.Snapshot())
	}
	if err := p2.Interrupt(ctx); err != nil {
		t.Fatal(err)
	}
	// sh exits on SIGINT while reading.
	for {
		_, err := p2.NextLine(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var ee *KeeperExitError
	if err := p2.Wait(); !errors.As(err, &ee) || ee.ExitCode() == 0 || ee.Error() == "" {
		t.Fatalf("wait after interrupt: %v", err)
	}
}

func TestKeeperExitCodeAndPartial(t *testing.T) {
	p := startKept(t, kept(t, `printf 'no newline'; exit 3`))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l, err := p.NextLine(ctx)
	if err != nil || !l.Partial || string(l.Text) != "no newline" {
		t.Fatalf("partial %+v %v", l, err)
	}
	if _, err := p.NextLine(ctx); err != io.EOF {
		t.Fatalf("after exit: %v", err)
	}
	var ee *KeeperExitError
	if err := p.Wait(); !errors.As(err, &ee) || ee.ExitCode() != 3 || !strings.Contains(ee.Error(), "3") {
		t.Fatalf("wait: %v", err)
	}
}

func TestKeeperStopKillsStubbornAgent(t *testing.T) {
	p := startKept(t, kept(t, `trap '' TERM; echo up; while :; do sleep 0.05; done`))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.NextLine(ctx); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			if _, err := p.NextLine(ctx); err != nil {
				return
			}
		}
	}()
	p.Stop(200*time.Millisecond, make(chan struct{}))
	var ee *KeeperExitError
	if err := p.Wait(); !errors.As(err, &ee) || ee.Exit.Signal != "killed" || !strings.Contains(ee.Error(), "killed") {
		t.Fatalf("wait: %v", err)
	}
}

func TestKeeperStartRefusals(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := (Keeper{}).Start(ctx, nil, CommandOpts{}, Stdio{}); err == nil {
		t.Fatal("no argv accepted")
	}
	k := kept(t, echoScript)
	if _, err := k.Start(ctx, nil, CommandOpts{}, Stdio{Stdin: strings.NewReader("")}); err == nil {
		t.Fatal("own stdin accepted")
	}
	k.Inner = AppleSandbox{}
	if _, err := k.Start(ctx, nil, CommandOpts{}, Stdio{}); err == nil {
		t.Fatal("a Starter accepted")
	}
	k = kept(t, echoScript)
	k.KeeperArgv = []string{"false"} // exits before it listens
	if _, err := k.Start(ctx, nil, CommandOpts{}, Stdio{}); err == nil || !strings.Contains(err.Error(), "before it was ready") {
		t.Fatalf("dead keeper: %v", err)
	}
	k = kept(t, echoScript)
	k.KeeperArgv, k.StartTimeout = []string{"sleep", "5"}, 100*time.Millisecond
	if _, err := k.Start(ctx, nil, CommandOpts{}, Stdio{}); err == nil {
		t.Fatal("a keeper that never listens")
	}
	if _, err := Reattach(ctx, t.TempDir(), 0); err == nil {
		t.Fatal("reattach to nothing")
	}
	if c := (Keeper{}).Capabilities("/x"); c != CapabilitiesOf(nil, "/x") {
		t.Fatalf("capabilities %+v", c)
	}
	if cmd := (Keeper{}).Command(ctx, nil, CommandOpts{}); cmd == nil {
		t.Fatal("no command")
	}
}

// A second Start on a directory in use fails and leaves the running keeper,
// its agent and its controller alone.
func TestKeeperStartRefusesDirInUse(t *testing.T) {
	k := kept(t, echoScript)
	p := startKept(t, k)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := k.Start(ctx, nil, CommandOpts{}, Stdio{}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second start: %v", err)
	}
	if _, err := p.Stdin().Write([]byte("still mine\n")); err != nil {
		t.Fatalf("the first controller was fenced: %v", err)
	}
	l, err := p.NextLine(ctx)
	for err == nil && (l.In || l.Done) {
		l, err = p.NextLine(ctx)
	}
	if err != nil || string(l.Text) != "got:still mine" {
		t.Fatalf("%+v %v", l, err)
	}
}

func TestKeeperLauncherChecksProcessIdentity(t *testing.T) {
	k := kept(t, echoScript)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stopped := false
	k.Launcher = func(ctx context.Context, spec KeeperLaunch) (StartedKeeper, error) {
		if spec.Path != k.KeeperArgv[0] || spec.LogPath != k.Dir+".log" {
			t.Fatalf("unexpected launch: %q %q", spec.Path, spec.LogPath)
		}
		started, err := startDetachedKeeper(ctx, spec)
		if err != nil {
			return StartedKeeper{}, err
		}
		stop := started.Stop
		started.PID++
		started.Stop = func(cleanup context.Context) error {
			stopped = true
			return stop(cleanup)
		}
		return started, nil
	}
	if _, err := k.Start(ctx, nil, CommandOpts{WorkDir: t.TempDir()}, Stdio{}); err == nil || !strings.Contains(err.Error(), "not the one started") {
		t.Fatalf("expected wrong keeper identity, got %v", err)
	}
	if !stopped {
		t.Fatal("failed startup did not stop its keeper")
	}
}

func TestKeeperPassesUnattended(t *testing.T) {
	for want, d := range map[string]time.Duration{"-unattended 24h0m0s ": 24 * time.Hour, "": 0} {
		k := kept(t, echoScript)
		k.Unattended = d
		var got string
		k.Launcher = func(_ context.Context, spec KeeperLaunch) (StartedKeeper, error) {
			got = strings.Join(spec.Args, " ")
			return StartedKeeper{}, errors.New("not started")
		}
		if _, err := k.Start(context.Background(), nil, CommandOpts{WorkDir: t.TempDir()}, Stdio{}); err == nil {
			t.Fatal("started")
		}
		if !strings.Contains(got, want) || (want == "" && strings.Contains(got, "-unattended")) {
			t.Fatalf("Unattended %v: %s", d, got)
		}
	}
}

func TestKeeperStdinTimeouts(t *testing.T) {
	k := kept(t, echoScript)
	k.WriteTimeout, k.EOFTimeout = 400*time.Millisecond, 200*time.Millisecond
	p := startKept(t, k)
	check := func(p *KeeperProcess, write, eof time.Duration) {
		t.Helper()
		if p.writeTimeout != write || p.eofTimeout != eof {
			t.Fatalf("write/EOF = %v/%v, want %v/%v", p.writeTimeout, p.eofTimeout, write, eof)
		}
		if err := p.Detach(); err != nil {
			t.Fatal(err)
		}
	}
	check(p, k.WriteTimeout, k.EOFTimeout)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p, err := k.Reattach(ctx, k.Dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	check(p, k.WriteTimeout, k.EOFTimeout)
	p, err = Reattach(ctx, k.Dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	check(p, 0, 10*time.Second)
}

// An unresponsive agent fills the stdin pipe. The caller must hear that
// delivery is uncertain, even when the keeper's write timeout fires first.
func TestKeeperBlockedCommandTimeout(t *testing.T) {
	k := kept(t, "exec sleep 60")
	k.WriteTimeout = 200 * time.Millisecond
	p := startKept(t, k)
	defer p.Detach()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := p.Stdin().(keeperStdin)
	_, err := w.WriteCommand(ctx, "blocked", []byte(strings.Repeat("x", 2<<20)))
	if !errors.Is(err, keeper.ErrUncertain) || ctx.Err() != nil {
		t.Fatalf("blocked command: %v, caller: %v", err, ctx.Err())
	}
}
