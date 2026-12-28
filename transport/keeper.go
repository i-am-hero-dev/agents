package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/i-am-hero-dev/agents/keeper"
)

// Keeper runs the agent under a keeper process (package keeper) that
// outlives this one: the agent keeps running when the host dies, and a later
// host takes it over with Reattach(dir). The keeper is started detached (its
// own session), from KeeperArgv, which must run keeper.Main (e.g. a host app's
// `myapp keep` subcommand, or `cag keep`).
//
// The keeper starts in a session of its own (setsid), so a signal to the
// host's process group does not reach it; a service manager that kills the
// host's whole cgroup (systemd's default KillMode) does. Run hosts that rely
// on it outside that unit using Launcher.
//
// Its own diagnostics go to <Dir>.log, next to the directory.
//
// DockerSandbox requires the docker CLI and a dedicated sandbox name.
// Use KeeperTransport to scope it by session ID and remove it after Stop.
// Other transports must build an *exec.Cmd.
type Keeper struct {
	// Inner builds the agent's command (default Local{}).
	Inner Transport
	// KeeperArgv is the argv that runs keeper.Main; the keeper flags and the
	// agent's argv are appended to it.
	KeeperArgv []string
	// Launcher optionally starts the keeper in a scope or job owned by the service manager.
	Launcher KeeperLauncher
	// Env is added to the keeper's own environment (the agent gets the
	// keeper's environment too).
	Env []string
	// Dir is the keeper directory for this process: missing, or empty and
	// 0700. It stays after the agent exits; the caller removes it.
	Dir string
	// Tracker names the control protocol the keeper follows ("claude" or "pi").
	Tracker string
	// Linger is how long the keeper serves after the agent exited (0: the
	// keeper's default).
	Linger time.Duration
	// Unattended ends the agent once no host was attached for this long (0:
	// never, so the agent of a host that is gone for good runs on). It must be
	// longer than any restart of the host. See keeper.Config.Unattended. A
	// DockerSandbox still has to be removed (RemoveKeptSandbox).
	Unattended time.Duration
	// StartTimeout bounds waiting for the keeper to listen (0: 10s).
	StartTimeout time.Duration
	// WriteTimeout caps stdin writes, including WriteCommand. By default
	// Write and WriteNote wait one minute and WriteCommand uses only the
	// caller's context. A timeout does not imply non-delivery.
	WriteTimeout time.Duration
	// EOFTimeout bounds the acknowledgement of stdin close (default 10s).
	EOFTimeout time.Duration
}

// Capabilities: a kept process survives this host; Resume is the inner
// transport's.
func (k Keeper) Capabilities(workDir string) Capabilities {
	return CapabilitiesOf(k.Inner, workDir)
}

// Command is not supported: a keeper starts through Start.
func (k Keeper) Command(ctx context.Context, args []string, opt CommandOpts) *exec.Cmd {
	return exec.CommandContext(ctx, "false")
}

// Start launches the keeper with the agent and attaches to it.
func (k Keeper) Start(ctx context.Context, args []string, opt CommandOpts, stdio Stdio) (Process, error) {
	if len(k.KeeperArgv) == 0 || k.Dir == "" {
		return nil, errors.New("transport: Keeper needs KeeperArgv and Dir")
	}
	if stdio.Stdin != nil || stdio.Stdout != nil {
		return nil, errors.New("transport: Keeper serves stdin and stdout itself")
	}
	inner := k.Inner
	if inner == nil {
		inner = Local{}
	}
	if !CanKeep(inner) {
		return nil, fmt.Errorf("transport: Keeper cannot wrap %T", inner)
	}
	// A directory in use belongs to another keeper: never attach to it (that
	// would take its agent from its controller).
	if ents, err := os.ReadDir(k.Dir); err == nil && len(ents) > 0 {
		return nil, fmt.Errorf("transport: keeper directory %s is in use", k.Dir)
	}
	if d, ok := dockerSandbox(inner); ok {
		cmd, err := d.keptCommand(ctx, k.Dir, args, opt)
		if err != nil {
			return nil, err
		}
		p, err := k.launch(ctx, cmd)
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), engineTimeout)
			defer cancel()
			return nil, errors.Join(err, d.Down(cleanup))
		}
		return p, nil
	}
	return k.launch(ctx, inner.Command(context.Background(), args, opt))
}

func (k Keeper) launch(ctx context.Context, agent *exec.Cmd) (Process, error) {
	argv := append([]string(nil), k.KeeperArgv[1:]...)
	argv = append(argv, "-dir", k.Dir)
	if k.Tracker != "" {
		argv = append(argv, "-tracker", k.Tracker)
	}
	if agent.Dir != "" {
		argv = append(argv, "-workdir", agent.Dir)
	}
	if k.Linger > 0 {
		argv = append(argv, "-linger", k.Linger.String())
	}
	if k.Unattended > 0 {
		argv = append(argv, "-unattended", k.Unattended.String())
	}
	argv = append(argv, "--")
	argv = append(argv, agent.Path)
	argv = append(argv, agent.Args[1:]...)

	env := agent.Env
	if env == nil {
		env = os.Environ()
	}
	launch := k.Launcher
	if launch == nil {
		launch = startDetachedKeeper
	}

	to := k.StartTimeout
	if to == 0 {
		to = 10 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	started, err := launch(rctx, KeeperLaunch{
		Path: k.KeeperArgv[0], Args: argv, Env: append(env, k.Env...), LogPath: k.Dir + ".log",
	})
	if err != nil {
		return nil, fmt.Errorf("transport: start keeper: %w", err)
	}
	if started.PID <= 0 || started.Stop == nil {
		return nil, abortKeeper(ctx, started, errors.New("transport: launcher must return keeper PID and stop"))
	}
	ready := make(chan error, 1)
	go func() {
		in, err := keeper.WaitReady(rctx, k.Dir)
		if err == nil && in.KeeperPID != started.PID {
			err = fmt.Errorf("transport: %s is served by keeper pid %d, not the one started (%d)", k.Dir, in.KeeperPID, started.PID)
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			return nil, abortKeeper(ctx, started, err)
		}
	case err := <-started.Exited:
		return nil, fmt.Errorf("transport: keeper ended before it was ready: %v", err)
	}
	p, err := k.Reattach(rctx, k.Dir, 0)
	if err != nil {
		return nil, abortKeeper(ctx, started, err)
	}
	return p, nil
}

// KeeperProcess is a Process served by a keeper: Stdin turns each written
// line into a keeper command, Stdout is the agent's output from the
// journal. Lines gives the same output with each line's seq.
type KeeperProcess struct {
	writeTimeout, eofTimeout time.Duration
	conn                     *keeper.Conn
	dir                      string
	after                    int64

	idMu   sync.Mutex
	nextID int64

	outOnce sync.Once
	outR    *io.PipeReader
	outW    *io.PipeWriter

	linesMu  sync.Mutex
	useLines bool
	usePipe  bool

	doneOnce sync.Once
	done     chan struct{}
	exit     *keeper.Exit
	endErr   error
}

// Reattach attaches to the keeper in dir and replays its journal after seq
// after; Snapshot says which control requests are pending and the last seq
// at attach. A client that rebuilds its state from the journal
// (client.Config.Process) needs after = 0.
func Reattach(ctx context.Context, dir string, after int64) (*KeeperProcess, error) {
	return Keeper{}.Reattach(ctx, dir, after)
}

// Reattach is like Reattach with the stdin timeouts of k. The directory is
// explicit because one session can have a journal per process.
func (k Keeper) Reattach(ctx context.Context, dir string, after int64) (*KeeperProcess, error) {
	c, err := keeper.Attach(ctx, dir, after)
	if err != nil {
		return nil, err
	}
	if k.EOFTimeout <= 0 {
		k.EOFTimeout = 10 * time.Second
	}
	return &KeeperProcess{conn: c, dir: dir, after: after, done: make(chan struct{}),
		writeTimeout: k.WriteTimeout, eofTimeout: k.EOFTimeout}, nil
}

// After is the seq this Process was attached after.
func (p *KeeperProcess) After() int64 { return p.after }

// Dir is the keeper directory.
func (p *KeeperProcess) Dir() string { return p.dir }

// Snapshot is the keeper's state at attach.
func (p *KeeperProcess) Snapshot() keeper.Snapshot { return p.conn.Snapshot }

// Epoch is this attach's epoch.
func (p *KeeperProcess) Epoch() int64 { return p.conn.Epoch }

// NextLine implements LineSource. Do not mix it with Stdout.
func (p *KeeperProcess) NextLine(ctx context.Context) (Line, error) {
	p.linesMu.Lock()
	if p.usePipe {
		p.linesMu.Unlock()
		return Line{}, errors.New("transport: Stdout is in use")
	}
	p.useLines = true
	p.linesMu.Unlock()
	return p.next(ctx)
}

func (p *KeeperProcess) next(ctx context.Context) (Line, error) {
	for {
		select {
		case <-p.done:
			return Line{}, p.endOr(io.EOF)
		default:
		}
		r, err := p.conn.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return Line{}, err
			}
			p.end(nil, err)
			return Line{}, p.endOr(io.EOF)
		}
		if r.Kind == keeper.KindExit {
			p.end(r.Exit, nil)
			return Line{}, io.EOF
		}
		if l, ok := lineOf(r); ok {
			return l, nil
		}
	}
}

// lineOf is the Line of a journal record other than the exit.
func lineOf(r keeper.Record) (Line, bool) {
	switch r.Kind {
	case keeper.KindOut:
		return Line{Seq: r.Seq, Text: []byte(r.Line)}, true
	case keeper.KindPartial:
		return Line{Seq: r.Seq, Text: []byte(r.Line), Partial: true}, true
	case keeper.KindIn:
		return Line{Seq: r.Seq, Text: []byte(r.Line), In: true, Note: r.Note}, true
	case keeper.KindDone:
		return Line{Seq: r.Seq, Done: true, Ref: r.Ref, Failed: r.Code != ""}, true
	case keeper.KindEOF, keeper.KindSignal:
		return Line{Seq: r.Seq, Meta: true}, true
	}
	return Line{}, false
}

func (p *KeeperProcess) endOr(def error) error {
	if p.endErr != nil {
		return p.endErr
	}
	return def
}

// end records the end once: the agent's exit, or the lost connection.
func (p *KeeperProcess) end(e *keeper.Exit, err error) {
	p.doneOnce.Do(func() {
		p.exit, p.endErr = e, err
		close(p.done)
	})
}

// Stdin writes each line as one keeper command. A write whose answer was
// lost fails with keeper.ErrUncertain: it may have reached the agent.
func (p *KeeperProcess) Stdin() io.WriteCloser { return keeperStdin{p} }

type keeperStdin struct{ p *KeeperProcess }

func (w keeperStdin) Write(b []byte) (int, error) { return w.WriteNote(b, "") }

// WriteNote writes like Write and journals note with the line (never sent
// to the agent).
func (w keeperStdin) WriteNote(b []byte, note string) (int, error) {
	wait := w.p.writeTimeout
	if wait <= 0 {
		wait = time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return w.write(ctx, w.p.newID(), b, note)
}

// Caller IDs cannot collide with the numeric epoch-counter IDs.
func (w keeperStdin) LookupCommand(ctx context.Context, id string) (int64, error) {
	return w.p.conn.Lookup(ctx, "caller:"+id)
}

func (w keeperStdin) WriteCommand(ctx context.Context, id string, b []byte) (int, error) {
	if w.p.writeTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, w.p.writeTimeout)
		defer cancel()
	}
	return w.write(ctx, "caller:"+id, b, "")
}

func (w keeperStdin) write(ctx context.Context, id string, b []byte, note string) (int, error) {
	line := b
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
	}
	if _, _, err := w.p.conn.WriteNote(ctx, id, string(line), note); err != nil {
		return 0, err
	}
	return len(b), nil
}

// Close closes the agent's stdin (EOF), which ends a stream-json CLI.
func (w keeperStdin) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), w.p.eofTimeout)
	defer cancel()
	_, _, err := w.p.conn.EOF(ctx, w.p.newID())
	if errors.Is(err, keeper.ErrExited) {
		return nil
	}
	return err
}

// newID: ids are unique across attaches (epoch) and the process's life.
func (p *KeeperProcess) newID() string {
	p.idMu.Lock()
	defer p.idMu.Unlock()
	p.nextID++
	return strconv.FormatInt(p.conn.Epoch, 10) + "-" + strconv.FormatInt(p.nextID, 10)
}

// Stdout is the agent's output lines from the journal (including the ones
// before attach). Do not mix it with NextLine.
func (p *KeeperProcess) Stdout() io.Reader {
	p.outOnce.Do(func() {
		p.linesMu.Lock()
		if p.useLines {
			p.linesMu.Unlock()
			return
		}
		p.usePipe = true
		p.linesMu.Unlock()
		p.outR, p.outW = io.Pipe()
		go func() {
			for {
				l, err := p.next(context.Background())
				if err != nil {
					if err == io.EOF {
						err = nil
					}
					_ = p.outW.CloseWithError(err)
					return
				}
				if l.In || l.Meta || l.Done {
					continue
				}
				if !l.Partial {
					l.Text = append(l.Text, '\n')
				}
				if _, err := p.outW.Write(l.Text); err != nil {
					return
				}
			}
		}()
	})
	if p.outR == nil {
		return nil
	}
	return p.outR
}

// Wait blocks until the agent exits (nil, or an *exec.ExitError-like error
// with ExitCode) or the connection to the keeper is lost (the agent may run
// on; the error says so).
func (p *KeeperProcess) Wait() error {
	<-p.done
	if p.endErr != nil {
		return fmt.Errorf("transport: keeper connection lost: %w", p.endErr)
	}
	if p.exit != nil && (p.exit.Code != 0 || p.exit.Signal != "") {
		return &KeeperExitError{Exit: *p.exit}
	}
	return nil
}

// AgentRuns reports, once the Process ended, whether only this connection
// ended (detached, fenced, lost) with no exit of the agent recorded: the
// agent may run on behind its keeper.
func (p *KeeperProcess) AgentRuns() bool {
	select {
	case <-p.done:
		return p.exit == nil
	default:
		return true
	}
}

// KeeperExitError is a non-zero exit of a kept agent.
type KeeperExitError struct{ Exit keeper.Exit }

func (e *KeeperExitError) Error() string {
	if e.Exit.Signal != "" {
		return "agent killed by " + e.Exit.Signal
	}
	return "agent exited with code " + strconv.Itoa(e.Exit.Code)
}

// ExitCode is the agent's exit code (-1 when killed by a signal).
func (e *KeeperExitError) ExitCode() int { return e.Exit.Code }

// Stop terminates the agent, and kills it if done has not closed within
// grace.
func (p *KeeperProcess) Stop(grace time.Duration, done <-chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _ = p.conn.Signal(ctx, p.newID(), keeper.SigTerminate)
	select {
	case <-done:
	case <-p.done:
	case <-time.After(grace):
		// A long grace period can outlast the deadline of the first signal.
		killCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _, _ = p.conn.Signal(killCtx, p.newID(), keeper.SigKill)
	}
}

// Interrupt sends SIGINT to the agent's process group.
func (p *KeeperProcess) Interrupt(ctx context.Context) error {
	_, _, err := p.conn.Signal(ctx, p.newID(), keeper.SigInterrupt)
	return err
}

// Detach leaves the agent running and ends this Process: Wait returns
// ErrDetached.
func (p *KeeperProcess) Detach() error {
	p.end(nil, ErrDetached)
	return p.conn.Close()
}

// ErrDetached: the Process was detached from a kept agent that runs on.
var ErrDetached = errors.New("transport: detached from the keeper")

// State is nil: the agent is the keeper's child.
func (p *KeeperProcess) State() *os.ProcessState { return nil }

// JournalProcess is a kept agent whose keeper is gone (it lingered out,
// crashed or was killed): its journal, read from the file, as a finished
// Process. A client replays it like a live one and gets the events after
// its Committed; nothing can be written.
type JournalProcess struct {
	dir  string
	recs []keeper.Record
	i    int
	exit *keeper.Exit
}

// OpenJournal reads the journal in dir. The agent is taken as ended: with
// no exit record (the keeper died with it) the end is a lost connection.
func OpenJournal(dir string) (*JournalProcess, error) {
	recs, err := keeper.ReadJournal(dir)
	if err != nil {
		return nil, err
	}
	j := &JournalProcess{dir: dir, recs: recs}
	for _, r := range recs {
		if r.Kind == keeper.KindExit {
			j.exit = r.Exit
		}
	}
	if j.exit == nil {
		j.exit, _ = keeper.ReadExit(dir)
	}
	return j, nil
}

func (j *JournalProcess) Dir() string  { return j.dir }
func (j *JournalProcess) After() int64 { return 0 }
func (j *JournalProcess) Epoch() int64 { return 0 }

// Snapshot: ended, nothing pending (no agent is left to answer).
func (j *JournalProcess) Snapshot() keeper.Snapshot {
	var last int64
	if n := len(j.recs); n > 0 {
		last = j.recs[n-1].Seq
	}
	return keeper.Snapshot{LastSeq: last, Exit: j.exit}
}

// NextLine implements LineSource; io.EOF after the last record.
func (j *JournalProcess) NextLine(context.Context) (Line, error) {
	for j.i < len(j.recs) {
		r := j.recs[j.i]
		j.i++
		if l, ok := lineOf(r); ok {
			return l, nil
		}
	}
	return Line{}, io.EOF
}

func (j *JournalProcess) Stdin() io.WriteCloser { return journalStdin{} }
func (j *JournalProcess) Stdout() io.Reader     { return nil }

// Wait reports how the agent ended, as KeeperProcess.Wait does.
func (j *JournalProcess) Wait() error {
	if j.exit == nil {
		return errors.New("transport: the keeper ended without recording the agent's exit")
	}
	if j.exit.Code != 0 || j.exit.Signal != "" {
		return &KeeperExitError{Exit: *j.exit}
	}
	return nil
}
func (j *JournalProcess) Stop(time.Duration, <-chan struct{}) {}
func (j *JournalProcess) State() *os.ProcessState             { return nil }
func (j *JournalProcess) Detach() error                       { return nil }

type journalStdin struct{}

func (journalStdin) Write([]byte) (int, error) { return 0, keeper.ErrExited }
func (journalStdin) Close() error              { return nil }
