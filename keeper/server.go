package keeper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Config sets up a keeper.
type Config struct {
	// Dir is the keeper directory. It is created 0700 if missing; an
	// existing one must be empty, 0700 and owned by this user.
	Dir string
	// Args is the agent's argv; Env its environment (nil: the keeper's);
	// WorkDir its working directory.
	Args    []string
	Env     []string
	WorkDir string
	// Tracker follows the agent's control requests (NewTracker). Nil tracks
	// nothing.
	Tracker Tracker
	// MaxJournal caps journal.jsonl (0: 1 GiB). An agent that writes past it
	// is ended (Exit.Reason "journal quota"): a journal with holes would
	// break the no-loss promise.
	MaxJournal int64
	// MaxStderr caps stderr.log (0: 4 MiB); the rest of stderr is dropped.
	MaxStderr int64
	// Linger is how long the keeper keeps serving after the agent exited
	// (0: 10 minutes), so a controller can read the end.
	Linger time.Duration
	// Unattended ends the agent (Exit.Reason "unattended") once no controller
	// was attached for this long (0: never). The keeper cannot tell a host that
	// restarts from one that is gone for good, so it is the longest absence a
	// host may have. The parent process says nothing: under a service manager
	// it is pid 1 from the start. The time a machine sleeps does not count.
	Unattended time.Duration
	// Queue is how many messages wait for a slow controller (0: 8192). A
	// controller that falls further behind is disconnected; it re-attaches
	// from the last seq it saw.
	Queue int
	// KillAfter is how long a terminated agent has before it is killed
	// (0: 5s).
	KillAfter time.Duration
	// Sync fsyncs every journal record (slow; for machine crashes).
	Sync bool
}

func (c *Config) defaults() {
	if c.MaxJournal == 0 {
		c.MaxJournal = 1 << 30
	}
	if c.MaxStderr == 0 {
		c.MaxStderr = 4 << 20
	}
	if c.Linger == 0 {
		c.Linger = 10 * time.Minute
	}
	if c.KillAfter == 0 {
		c.KillAfter = 5 * time.Second
	}
	if c.Queue == 0 {
		c.Queue = 8192
	}
	if c.Tracker == nil {
		c.Tracker = nopTracker{}
	}
}

// snapshotCommands is how many of the newest carried-out ids a snapshot
// lists. Dedup itself keeps every id for the keeper's life: each one is a
// journal record too, so the journal quota bounds them.
const snapshotCommands = 1024

// maxAttachLine caps the first message of a connection, read before the
// peer is known to be a controller.
const maxAttachLine = 64 << 10

// outcome is what became of one command id. done is closed once it is
// settled; code is "" when it was carried out.
type outcome struct {
	id        string
	seq       int64
	done      chan struct{}
	code, msg string
}

type keeper struct {
	cfg Config
	ln  *net.UnixListener

	mu       sync.Mutex
	broken   error // a command's outcome could not be journaled: no attach may rely on the journal
	j        *journal
	epoch    int64
	ctl      *ctlConn
	cmds     map[string]*outcome
	cmdOrder []string
	running  bool // the agent has not been reaped
	exit     *Exit
	reason   string // why the keeper ended the agent, if it did
	ending   bool   // endAgent was started
	agent    *exec.Cmd

	// Stdin is written by one goroutine, in journal order, outside mu: an
	// agent that stops reading blocks only that goroutine.
	stdin     io.WriteCloser
	queue     []stdinItem
	queueCond *sync.Cond // on mu
	stdinStop bool

	exited chan struct{}
}

type stdinItem struct {
	rec Record
	o   *outcome
}

// Run starts the agent and serves controllers until the agent has exited
// and Linger passed, or ctx ends (then the agent is terminated first). It
// returns once the keeper is done; the directory stays.
func Run(ctx context.Context, cfg Config) error {
	cfg.defaults()
	if len(cfg.Args) == 0 {
		return errors.New("keeper: no agent command")
	}
	if err := prepareDir(cfg.Dir); err != nil {
		return err
	}
	j, err := createJournal(cfg.Dir, cfg.MaxJournal, cfg.Sync)
	if err != nil {
		return fmt.Errorf("keeper: journal: %w", err)
	}
	defer j.close()
	errf, err := os.OpenFile(filepath.Join(cfg.Dir, fileStderr), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("keeper: stderr log: %w", err)
	}
	defer errf.Close()

	k := &keeper{cfg: cfg, j: j, cmds: map[string]*outcome{}, exited: make(chan struct{})}
	k.queueCond = sync.NewCond(&k.mu)

	sock := filepath.Join(cfg.Dir, fileSock)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return fmt.Errorf("keeper: listen: %w", err)
	}
	k.ln = ln
	defer ln.Close()
	if err := os.Chmod(sock, 0o600); err != nil {
		return err
	}

	cmd := exec.Command(cfg.Args[0], cfg.Args[1:]...)
	cmd.Env, cmd.Dir = cfg.Env, cfg.WorkDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Our own pipes, never cmd.Wait: Wait would wait for every holder of
	// stdout (a grandchild) before the exit could be recorded.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	err = cmd.Start()
	stdinR.Close()
	stdoutW.Close()
	stderrW.Close()
	if err != nil {
		stdinW.Close()
		stdoutR.Close()
		stderrR.Close()
		return fmt.Errorf("keeper: start agent: %w", err)
	}
	k.agent, k.stdin, k.running = cmd, stdinW, true

	info, _ := json.Marshal(Info{Version: Version, KeeperPID: os.Getpid(), AgentPID: cmd.Process.Pid, Args: cfg.Args, Started: time.Now().UTC()})
	if err := writeFileAtomic(cfg.Dir, fileInfo, info); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
		stdinW.Close()
		stdoutR.Close()
		stderrR.Close()
		return err
	}

	go k.serve()
	stdinDone := make(chan struct{})
	go func() { k.writeStdin(); close(stdinDone) }()
	readDone := make(chan struct{})
	go func() { k.readStdout(stdoutR); close(readDone) }()
	errDone := make(chan struct{})
	go func() { _, _ = io.Copy(&capWriter{w: errf, left: cfg.MaxStderr}, stderrR); close(errDone) }()
	go func() {
		select {
		case <-ctx.Done():
			k.endAgent("keeper stopped")
		case <-k.exited:
		}
	}()

	if cfg.Unattended > 0 {
		go k.watchAttended()
	}

	state, werr := cmd.Process.Wait()
	k.mu.Lock()
	k.running = false // no signal may reach a reused pgid from now on
	k.mu.Unlock()
	// What the agent wrote before it exited is in the pipes; a grandchild
	// that still holds them gets KillAfter, then they are closed.
	grace := time.After(cfg.KillAfter)
	for _, d := range []chan struct{}{readDone, errDone} {
		select {
		case <-d:
		case <-grace:
			stdoutR.Close()
			stderrR.Close()
			<-d
		}
	}
	stdoutR.Close()
	stderrR.Close()
	k.stopStdin()
	// Every queued command's done record goes before the exit record: a
	// controller stops reading at the exit.
	<-stdinDone
	ferr := k.finish(state, werr)

	select {
	case <-time.After(cfg.Linger):
	case <-ctx.Done():
	}
	k.mu.Lock()
	if k.ctl != nil {
		k.ctl.close()
		k.ctl = nil
	}
	k.mu.Unlock()
	return ferr
}

func prepareDir(dir string) error {
	if dir == "" {
		return errors.New("keeper: no directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if st.Mode().Perm() != 0o700 {
		return fmt.Errorf("keeper: %s is %v, want 0700", dir, st.Mode().Perm())
	}
	if uid, ok := ownerUID(st); ok && uid != os.Getuid() {
		return fmt.Errorf("keeper: %s belongs to uid %d, not %d", dir, uid, os.Getuid())
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(ents) > 0 {
		return fmt.Errorf("keeper: %s is not empty", dir)
	}
	return nil
}

// readStdout journals the agent's stdout line by line.
func (k *keeper) readStdout(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			k.record(Record{Kind: KindOut, Line: string(line[:len(line)-1])}, line[:len(line)-1])
		} else if len(line) > 0 {
			k.record(Record{Kind: KindPartial, Line: string(line)}, nil)
		}
		if err != nil {
			return
		}
	}
}

// record journals an agent record and forwards it to the controller.
func (k *keeper) record(r Record, out []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	r.Time = time.Now().UTC()
	rec, err := k.j.append(r)
	if err != nil {
		reason := "journal quota"
		if !errors.Is(err, errQuota) {
			reason = "journal: " + err.Error()
		}
		k.endAgentLocked(reason)
		return
	}
	if out != nil {
		k.cfg.Tracker.Out(rec.Seq, out)
	}
	k.forwardLocked(&rec)
}

func (k *keeper) forwardLocked(rec *Record) {
	if k.ctl != nil && !k.ctl.send(message{T: "rec", Rec: rec}) {
		k.ctl.close() // too slow: it re-attaches from its last seq
		k.ctl = nil
	}
}

// writeStdin delivers queued writes and the EOF in journal order and
// settles their outcomes.
func (k *keeper) writeStdin() {
	closed := false
	for {
		k.mu.Lock()
		for len(k.queue) == 0 && !k.stdinStop {
			k.queueCond.Wait()
		}
		if len(k.queue) == 0 {
			k.mu.Unlock()
			return
		}
		it := k.queue[0]
		k.queue = k.queue[1:]
		stop := k.stdinStop
		k.mu.Unlock()

		var err error
		switch {
		case stop:
			err = ErrExited
		case it.rec.Kind == KindEOF:
			if !closed && !k.stdinStopped() {
				closed = true
				err = k.stdin.Close()
			}
		case closed:
			err = errors.New("stdin is closed")
		default:
			_, err = io.WriteString(k.stdin, it.rec.Line+"\n")
		}

		k.mu.Lock()
		if err == nil && it.rec.Kind == KindIn {
			// Only a response that reached the agent settles a request.
			k.cfg.Tracker.In([]byte(it.rec.Line))
		}
		switch {
		case err == nil:
		case stop || errors.Is(err, ErrExited):
			k.settleLocked(it.o, CodeExited, "agent exited")
		default:
			k.settleLocked(it.o, CodeFailed, err.Error())
		}
		if err == nil {
			k.settleLocked(it.o, "", "")
		}
		k.mu.Unlock()
	}
}

func (k *keeper) stdinStopped() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.stdinStop
}

// stopStdin fails what is still queued and unblocks a write in progress.
func (k *keeper) stopStdin() {
	k.mu.Lock()
	k.stdinStop = true
	k.queueCond.Broadcast()
	k.mu.Unlock()
	_ = k.stdin.Close()
}

func (k *keeper) settleLocked(o *outcome, code, msg string) {
	select {
	case <-o.done:
		return
	default:
	}
	// The outcome is journaled before it is answered: a controller
	// replaying the journal learns from it whether a write reached the agent.
	// Done records are never refused by the quota (at most one per command,
	// and commands are). If it cannot be written (a disk error), the answer
	// is CodeUnrecorded and the controller is disconnected: it re-attaches
	// and must treat the command as uncertain.
	if o.id != "" && k.j != nil {
		rec, err := k.j.append(Record{Kind: KindDone, Time: time.Now().UTC(), ID: o.id, Ref: o.seq, Code: code, Msg: msg})
		if err != nil {
			code, msg = CodeUnrecorded, err.Error()
			// The journal now has a write with no outcome, forever: a
			// controller replaying it could not tell it from one in flight.
			// The keeper refuses every later attach.
			k.broken = fmt.Errorf("%w: the outcome of command %q (seq %d) was not journaled: %v", ErrBroken, o.id, o.seq, err)
			// No controller can take the agent over now: end it rather than
			// leave it running unattended.
			if k.running {
				k.endAgentLocked("journal broken")
			}
			if k.ctl != nil {
				k.ctl.close()
				k.ctl = nil
			}
		} else {
			k.forwardLocked(&rec)
		}
	}
	o.code, o.msg = code, msg
	close(o.done)
}

// finish writes exit.json, then the exit record. It reports a failure of
// either: a supervisor must not take a missing terminal status for a run that
// is still going. When the record cannot be journaled, the controller is
// disconnected, so it re-attaches and finds the exit in the snapshot.
func (k *keeper) finish(state *os.ProcessState, werr error) error {
	e := &Exit{Code: 0, Time: time.Now().UTC()}
	switch {
	case werr != nil:
		e.Code, e.Reason = -1, werr.Error()
	default:
		e.Code = state.ExitCode()
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			e.Code, e.Signal = -1, ws.Signal().String()
		}
	}
	k.mu.Lock()
	if k.reason != "" {
		e.Reason = k.reason
	}
	b, _ := json.Marshal(e)
	ferr := writeFileAtomic(k.cfg.Dir, fileExit, b) // before the record: whoever sees it can read the file
	if ferr != nil {
		ferr = fmt.Errorf("keeper: exit.json: %w", ferr)
	}
	k.exit = e
	if rec, err := k.j.append(Record{Kind: KindExit, Time: e.Time, Exit: e}); err == nil {
		k.forwardLocked(&rec)
	} else {
		ferr = errors.Join(ferr, fmt.Errorf("keeper: exit record: %w", err))
		if k.ctl != nil {
			k.ctl.close()
			k.ctl = nil
		}
	}
	k.mu.Unlock()
	close(k.exited)
	return ferr
}

// watchAttended ends the agent when nobody was attached for cfg.Unattended.
// The epoch tells of a controller that came and went between two looks.
func (k *keeper) watchAttended() {
	t := time.NewTicker(min(max(k.cfg.Unattended/10, time.Millisecond), time.Minute))
	defer t.Stop()
	alone, epoch := time.Now(), int64(0)
	for {
		select {
		case <-k.exited:
			return
		case <-t.C:
		}
		k.mu.Lock()
		if !k.running { // it ended by itself; its output is still being read
			k.mu.Unlock()
			return
		}
		if k.ctl != nil || k.epoch != epoch {
			alone, epoch = time.Now(), k.epoch
		} else if time.Since(alone) >= k.cfg.Unattended {
			k.endAgentLocked("unattended")
			k.mu.Unlock()
			return
		}
		k.mu.Unlock()
	}
}

// endAgent terminates the agent's process group, then kills it.
func (k *keeper) endAgent(reason string) {
	k.mu.Lock()
	k.endAgentLocked(reason)
	k.mu.Unlock()
}

func (k *keeper) endAgentLocked(reason string) {
	if k.reason == "" {
		k.reason = reason
	}
	if k.ending || !k.running {
		return
	}
	k.ending = true
	pid := k.agent.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	go func() {
		select {
		case <-k.exited:
		case <-time.After(k.cfg.KillAfter):
			k.mu.Lock()
			if k.running {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
			k.mu.Unlock()
		}
	}()
}

func (k *keeper) serve() {
	for {
		c, err := k.ln.AcceptUnix()
		if err != nil {
			return
		}
		go k.handle(c)
	}
}

// limitReader fails once more than n bytes were read; n < 0 = no limit.
type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n < 0 {
		return l.r.Read(p)
	}
	if l.n == 0 {
		return 0, errors.New("first message too long")
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

// handle runs one controller connection.
func (k *keeper) handle(c *net.UnixConn) {
	lim := &limitReader{r: c, n: maxAttachLine}
	dec := json.NewDecoder(lim)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	var req request
	derr := dec.Decode(&req)
	// The peer is checked after its first line is read, so a refused peer
	// gets the reason instead of a broken pipe.
	if err := k.checkPeer(c); err != nil {
		_ = json.NewEncoder(c).Encode(message{T: "err", Code: CodeBadRequest, Msg: err.Error()})
		c.Close()
		return
	}
	if derr != nil || req.Op != "attach" {
		_ = json.NewEncoder(c).Encode(message{T: "err", Code: CodeBadRequest, Msg: "first message must be attach"})
		c.Close()
		return
	}
	if req.V != Version {
		_ = json.NewEncoder(c).Encode(message{T: "err", Code: CodeBadRequest, Msg: "protocol v" + strconv.Itoa(Version) + " only"})
		c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	lim.n = -1
	ctl, replay, err := k.attach(c, req.After)
	if err != nil {
		var ce *CursorError
		switch {
		case errors.As(err, &ce):
			_ = json.NewEncoder(c).Encode(message{T: "err", Code: CodeCursor, Seq: ce.Last, Msg: err.Error()})
		case errors.Is(err, ErrBroken):
			_ = json.NewEncoder(c).Encode(message{T: "err", Code: CodeBroken, Msg: err.Error()})
		}
		c.Close()
		return
	}
	go ctl.run(replay)
	answer := func(m message) {
		if !ctl.send(m) {
			k.detach(ctl) // a lost answer must not leave the controller waiting
		}
	}
	for {
		var r request
		if err := dec.Decode(&r); err != nil {
			k.detach(ctl)
			return
		}
		m, o, dup := k.command(ctl, r)
		if o == nil {
			answer(m)
			continue
		}
		// A write waits for the stdin writer; the next command is read meanwhile.
		go func(id string) {
			<-o.done
			answer(o.answer(id, dup))
		}(r.ID)
	}
}

func (o *outcome) answer(id string, dup bool) message {
	if o.code == "" {
		return message{T: "ack", ID: id, Seq: o.seq, Dup: dup}
	}
	return message{T: "err", ID: id, Seq: o.seq, Dup: dup, Code: o.code, Msg: o.msg}
}

// attach fences the previous controller and registers this one. The hello
// and the replay (after, last] are written before the live queue, and the
// live queue starts at last+1, all decided under one lock: nothing is lost or
// sent twice.
func (k *keeper) attach(c *net.UnixConn, after int64) (*ctlConn, io.Reader, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.broken != nil {
		return nil, nil, k.broken
	}
	if after > k.j.last() {
		// Checked before the current controller is fenced: a bad cursor
		// takes nothing away from it.
		return nil, nil, &CursorError{After: after, Last: k.j.last()}
	}
	k.epoch++
	if err := writeFileAtomic(k.cfg.Dir, fileEpoch, []byte(strconv.FormatInt(k.epoch, 10))); err != nil {
		k.epoch--
		return nil, nil, err
	}
	if old := k.ctl; old != nil {
		old.fence()
	}
	snap := &Snapshot{
		Running: k.running, Exit: k.exit, LastSeq: k.j.last(),
		Pending: k.cfg.Tracker.Pending(), AgentPID: k.agent.Process.Pid,
		Commands: make(map[string]int64, len(k.cmds)),
	}
	for i := len(k.cmdOrder) - 1; i >= 0 && len(snap.Commands) < snapshotCommands; i-- {
		id := k.cmdOrder[i]
		o := k.cmds[id]
		select {
		case <-o.done:
			if o.code == "" {
				snap.Commands[id] = o.seq
			}
		default:
		}
	}
	ctl := newCtl(c, k.epoch, k.cfg.Queue)
	k.ctl = ctl
	hello, _ := json.Marshal(message{T: "hello", V: Version, Epoch: k.epoch, Snapshot: snap})
	return ctl, replayReader(hello, k.j, after, snap.LastSeq), nil
}

func (k *keeper) detach(ctl *ctlConn) {
	k.mu.Lock()
	if k.ctl == ctl {
		k.ctl = nil
	}
	k.mu.Unlock()
	ctl.close()
}

// command journals one write/eof/signal. It returns either an answer now
// (o == nil) or the outcome to wait for; dup marks an id seen before.
func (k *keeper) command(ctl *ctlConn, r request) (m message, o *outcome, dup bool) {
	bad := func(msg string) message { return message{T: "err", ID: r.ID, Code: CodeBadRequest, Msg: msg} }
	if r.ID == "" {
		return bad("command without id"), nil, false
	}
	var rec Record
	switch r.Op {
	case "lookup":
		// The ownership check below also applies to reads.
	case "write":
		rec = Record{Kind: KindIn, Line: r.Line, Note: r.Note}
	case "eof":
		rec = Record{Kind: KindEOF}
	case "signal":
		if _, ok := signals[r.Sig]; !ok {
			return bad("unknown signal " + strconv.Quote(r.Sig)), nil, false
		}
		rec = Record{Kind: KindSignal, Sig: r.Sig}
	default:
		return bad("unknown op " + strconv.Quote(r.Op)), nil, false
	}
	rec.ID, rec.Epoch = r.ID, r.Epoch

	k.mu.Lock()
	defer k.mu.Unlock()
	if r.Epoch != k.epoch || k.ctl != ctl {
		return message{T: "err", ID: r.ID, Code: CodeFenced}, nil, false
	}
	if r.Op == "lookup" {
		prev := k.cmds[r.Line]
		if prev == nil {
			return message{T: "ack", ID: r.ID}, nil, false
		}
		select {
		case <-prev.done:
			return prev.answer(r.ID, true), nil, false
		default:
			return message{T: "err", ID: r.ID, Seq: prev.seq, Code: "pending"}, nil, false
		}
	}
	if prev, ok := k.cmds[r.ID]; ok {
		return message{}, prev, true // the same outcome again, once it is known
	}
	if !k.running {
		return message{T: "err", ID: r.ID, Code: CodeExited}, nil, false
	}
	rec.Time = time.Now().UTC()
	rec, err := k.j.append(rec)
	if err != nil {
		return message{T: "err", ID: r.ID, Code: CodeExited, Msg: err.Error()}, nil, false
	}
	o = &outcome{id: r.ID, seq: rec.Seq, done: make(chan struct{})}
	k.remember(r.ID, o)
	k.forwardLocked(&rec)
	if rec.Kind == KindSignal {
		if err := syscall.Kill(-k.agent.Process.Pid, signals[rec.Sig]); err != nil {
			k.settleLocked(o, CodeFailed, err.Error())
		} else {
			k.settleLocked(o, "", "")
		}
		return message{}, o, false
	}
	k.queue = append(k.queue, stdinItem{rec: rec, o: o})
	k.queueCond.Signal()
	return message{}, o, false
}

var signals = map[string]syscall.Signal{
	SigInterrupt: syscall.SIGINT,
	SigTerminate: syscall.SIGTERM,
	SigKill:      syscall.SIGKILL,
}

// remember keeps id for the keeper's life: a resend of any id it ever saw
// gets that outcome, never a second execution.
func (k *keeper) remember(id string, o *outcome) {
	k.cmds[id] = o
	k.cmdOrder = append(k.cmdOrder, id)
}

func (k *keeper) checkPeer(c *net.UnixConn) error {
	uid, pid, err := peerCred(c)
	if err != nil {
		return err
	}
	if uid >= 0 && uid != os.Getuid() {
		return fmt.Errorf("peer uid %d is not the keeper's", uid)
	}
	k.mu.Lock()
	agentPID := k.agent.Process.Pid
	k.mu.Unlock()
	// Best effort: a child of the agent that left its process group
	// (setsid) is not recognised. The guard is against the agent driving
	// itself by accident, not a hostile agent of the same user.
	if pid > 0 {
		if pg, err := syscall.Getpgid(pid); err == nil && pg == agentPID {
			return errors.New("the agent may not control itself")
		}
	}
	return nil
}

// replayReader yields the hello line, then the journal bytes of (after, upto].
// Those bytes never change once written, so they are read without the lock.
func replayReader(hello []byte, j *journal, after, upto int64) io.Reader {
	hello = append(hello, '\n')
	if after < 0 {
		after = 0
	}
	if after >= upto {
		return bytesReader(hello)
	}
	start, end := j.offs[after], j.size
	if upto < j.last() {
		end = j.offs[upto]
	}
	return io.MultiReader(bytesReader(hello), &recWrap{r: bufio.NewReader(io.NewSectionReader(j.f, start, end-start))})
}

// recWrap turns raw journal lines into {"t":"rec","rec":<line>} lines.
type recWrap struct {
	r   *bufio.Reader
	buf []byte
}

func (w *recWrap) Read(p []byte) (int, error) {
	if len(w.buf) == 0 {
		line, err := w.r.ReadBytes('\n')
		if len(line) == 0 {
			return 0, err
		}
		if line[len(line)-1] == '\n' {
			line = line[:len(line)-1]
		}
		w.buf = append(append(append(w.buf[:0], `{"t":"rec","rec":`...), line...), "}\n"...)
	}
	n := copy(p, w.buf)
	w.buf = w.buf[n:]
	return n, nil
}

// capWriter writes up to left bytes and drops the rest.
type capWriter struct {
	w    io.Writer
	left int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.left > 0 {
		n := int64(len(p))
		if n > c.left {
			n = c.left
		}
		if _, err := c.w.Write(p[:n]); err != nil {
			return 0, err
		}
		c.left -= n
	}
	return len(p), nil
}

// ctlConn is the connection of the current (or a fenced) controller.
type ctlConn struct {
	c      *net.UnixConn
	epoch  int64
	out    chan message
	once   sync.Once
	gone   chan struct{}
	fenced atomic.Bool
}

func newCtl(c *net.UnixConn, epoch int64, queue int) *ctlConn {
	return &ctlConn{c: c, epoch: epoch, out: make(chan message, queue), gone: make(chan struct{})}
}

// send queues m; false when the queue is full or the connection is gone.
func (c *ctlConn) send(m message) bool {
	select {
	case <-c.gone:
		return false
	default:
	}
	select {
	case c.out <- m:
		return true
	default:
		return false
	}
}

// fence closes the connection with a final "fenced" after what is queued;
// it is never dropped for a full queue.
func (c *ctlConn) fence() {
	c.fenced.Store(true)
	c.close()
}

func (c *ctlConn) close() {
	c.once.Do(func() {
		close(c.gone)
		// run flushes the queue and closes; this is for a writer stuck on
		// a reader that does not read.
		go func() {
			time.Sleep(2 * time.Second)
			c.c.Close()
		}()
	})
}

// run writes the replay, then the queued live messages, until the
// connection goes.
func (c *ctlConn) run(replay io.Reader) {
	defer c.c.Close()
	bw := bufio.NewWriter(c.c)
	if _, err := io.Copy(bw, replay); err != nil || bw.Flush() != nil {
		c.close()
		return
	}
	enc := json.NewEncoder(bw)
	for {
		select {
		case m := <-c.out:
			if enc.Encode(m) != nil {
				c.close()
				return
			}
			if len(c.out) == 0 && bw.Flush() != nil {
				c.close()
				return
			}
		case <-c.gone:
			for {
				select {
				case m := <-c.out:
					_ = enc.Encode(m)
				default:
					if c.fenced.Load() {
						_ = enc.Encode(message{T: "fenced"})
					}
					_ = bw.Flush()
					return
				}
			}
		}
	}
}
