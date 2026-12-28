package keeper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// raw speaks the protocol by hand, to send what Conn never would.
func raw(t *testing.T, dir string, first any) (*json.Encoder, *json.Decoder, net.Conn) {
	t.Helper()
	c, err := net.Dial("unix", filepath.Join(dir, fileSock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(bufio.NewReader(c))
	if err := enc.Encode(first); err != nil {
		t.Fatal(err)
	}
	return enc, dec, c
}

func TestProtocolRefusals(t *testing.T) {
	dir, _ := start(t, nil)
	for _, first := range []any{
		request{Op: "write", ID: "x"},
		request{Op: "attach", V: 99},
		"not an object",
	} {
		_, dec, _ := raw(t, dir, first)
		var m message
		if err := dec.Decode(&m); err != nil || m.T != "err" || m.Code != CodeBadRequest {
			t.Fatalf("%v: %+v %v", first, m, err)
		}
	}
	enc, dec, _ := raw(t, dir, request{Op: "attach", V: Version})
	var hello message
	if err := dec.Decode(&hello); err != nil || hello.T != "hello" {
		t.Fatal(hello, err)
	}
	for _, r := range []request{
		{Op: "nope", ID: "a", Epoch: hello.Epoch},
		{Op: "signal", ID: "b", Epoch: hello.Epoch, Sig: "hup"},
		{Op: "write", Epoch: hello.Epoch},
	} {
		enc.Encode(r)
		var m message
		if err := dec.Decode(&m); err != nil || m.T != "err" || m.Code != CodeBadRequest {
			t.Fatalf("%+v: %+v %v", r, m, err)
		}
	}
	// A wrong epoch on the current connection is fenced, not executed.
	enc.Encode(request{Op: "write", ID: "c", Epoch: hello.Epoch + 5, Line: "echo:x"})
	var m message
	if err := dec.Decode(&m); err != nil || m.Code != CodeFenced {
		t.Fatalf("wrong epoch: %+v %v", m, err)
	}
}

func TestStdinClosedAndDoubleEOF(t *testing.T) {
	dir, _ := start(t, func(c *Config) { c.Args = []string{"sleep", "30"}; c.Env = nil })
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.EOF(ctx, "e1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.EOF(ctx, "e2"); err != nil {
		t.Fatalf("second eof: %v", err)
	}
	if _, _, err := c.Write(ctx, "w", "x"); !errors.Is(err, ErrFailed) || !strings.Contains(err.Error(), "stdin is closed") {
		t.Fatalf("write after eof: %v", err)
	}
	seq, err := c.Lookup(ctx, "w")
	if seq == 0 || !errors.Is(err, ErrRecorded) || !errors.Is(err, ErrFailed) {
		t.Fatalf("failed lookup: %d %v", seq, err)
	}
	if _, err := c.Lookup(ctx, ""); err == nil {
		t.Fatal("empty lookup accepted")
	}
	// A resend of the failed id gets the same failure, never an ack.
	if _, dup, err := c.Write(ctx, "w", "x"); !errors.Is(err, ErrFailed) || !dup {
		t.Fatalf("resend of a failed write: dup %v err %v", dup, err)
	}
	if _, _, err := c.Signal(ctx, "s", SigTerminate); err != nil {
		t.Fatal(err)
	}
	if r := nextOut(t, c); r.Kind != KindExit || r.Exit.Signal != "terminated" {
		t.Fatalf("exit %+v", r.Exit)
	}
}

// A command whose answer never comes is uncertain, not failed.
func TestUncertainOnContextAndClose(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A command whose context ended before it was sent is not uncertain.
	if _, _, err := c.Write(ctx, "u", "echo:x"); !errors.Is(err, ErrCanceled) || errors.Is(err, ErrUncertain) {
		t.Fatalf("cancelled: %v", err)
	}
	c.Close()
	if _, _, err := c.Write(context.Background(), "v", "echo:x"); err == nil {
		t.Fatal("write on a closed conn")
	}
	if _, err := c.Next(context.Background()); err == nil {
		t.Fatal("next on a closed conn")
	}
	time.Sleep(200 * time.Millisecond) // the uncertain write may still reach the agent and echo
	last := attach(t, dir, 0).Snapshot.LastSeq
	c2 := attach(t, dir, last) // nothing to replay
	nctx, ncancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer ncancel()
	if _, err := c2.Next(nctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("idle next: %v", err)
	}
}

// The nop tracker tracks nothing; the empty name picks it.
func TestNopTracker(t *testing.T) {
	var n nopTracker
	n.Out(1, nil)
	n.In(nil)
	if n.Pending() != nil {
		t.Fatal("nop tracker tracks")
	}
	if _, ok := NewTracker(""); !ok {
		t.Fatal("empty tracker name")
	}
}

func TestPostMortemReaders(t *testing.T) {
	dir := shortTemp(t)
	os.WriteFile(filepath.Join(dir, fileJournal), []byte(`{"seq":1,"kind":"out","line":"a"}`+"\n"+`{"seq":2,"ki`), 0o600)
	recs, err := ReadJournal(dir)
	if err != nil || len(recs) != 1 || recs[0].Line != "a" {
		t.Fatalf("half line: %+v %v", recs, err)
	}
	os.WriteFile(filepath.Join(dir, fileJournal), []byte("garbage\n"), 0o600)
	if _, err := ReadJournal(dir); err == nil {
		t.Fatal("garbage journal read")
	}
	if _, err := ReadJournal(shortTemp(t)); err == nil {
		t.Fatal("missing journal read")
	}
	if _, err := ReadExit(dir); !os.IsNotExist(err) {
		t.Fatalf("no exit.json: %v", err)
	}
	os.WriteFile(filepath.Join(dir, fileExit), []byte("{"), 0o600)
	if _, err := ReadExit(dir); err == nil {
		t.Fatal("broken exit.json read")
	}
	os.WriteFile(filepath.Join(dir, fileInfo), []byte("{"), 0o600)
	if _, err := ReadInfo(dir); err == nil {
		t.Fatal("broken keeper.json read")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := WaitReady(ctx, dir); err == nil {
		t.Fatal("broken keeper.json is ready")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if _, err := WaitReady(ctx2, shortTemp(t)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("never ready: %v", err)
	}
	if err := writeFileAtomic(filepath.Join(dir, "missing"), "x", nil); err == nil {
		t.Fatal("write into a missing dir")
	}
}

// A keeper that speaks another version is refused by Attach.
func TestAttachVersionMismatch(t *testing.T) {
	dir := shortTemp(t)
	ln, err := net.Listen("unix", filepath.Join(dir, fileSock))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for _, m := range []message{
			{T: "hello", V: 2, Snapshot: &Snapshot{}},
			{T: "err", Msg: "no"},
			{T: "weird"},
		} {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var r request
			json.NewDecoder(c).Decode(&r)
			json.NewEncoder(c).Encode(m)
			c.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Attach(ctx, dir, 0); !errors.Is(err, ErrVersion) {
		t.Fatalf("v2: %v", err)
	}
	if _, err := Attach(ctx, dir, 0); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err: %v", err)
	}
	if _, err := Attach(ctx, dir, 0); err == nil || !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("weird: %v", err)
	}
}

func TestBadAgentCommand(t *testing.T) {
	err := Run(context.Background(), Config{Dir: filepath.Join(shortTemp(t), "k"), Args: []string{"/nonexistent/agent"}})
	if err == nil || !strings.Contains(err.Error(), "start agent") {
		t.Fatalf("missing binary: %v", err)
	}
}

// The agent (its process group) may not attach to its own keeper, even as
// the same user.
func TestAgentCannotControlItself(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	write(t, c, "d", "dial:"+dir)
	r := nextOut(t, c)
	if !strings.Contains(r.Line, "control itself") {
		t.Fatalf("agent dial: %s", r.Line)
	}
	if c.Err() != nil {
		t.Fatalf("the real controller was fenced: %v", c.Err())
	}
}

func TestSyncJournalAndNoNewline(t *testing.T) {
	dir, _ := start(t, func(c *Config) { c.Sync = true })
	c := attach(t, dir, 0)
	write(t, c, "e", "echo:synced")
	if r := nextOut(t, c); !strings.Contains(r.Line, "synced") {
		t.Fatal(r)
	}
	d := shortTemp(t)
	os.WriteFile(filepath.Join(d, fileJournal), []byte(`{"seq":1,"kind":"out"}`), 0o600)
	if recs, err := ReadJournal(d); err != nil || len(recs) != 0 {
		t.Fatalf("no newline at all: %+v %v", recs, err)
	}
}

// A command that does not fit the journal is refused, not written.
func TestCommandOverQuota(t *testing.T) {
	dir, _ := start(t, func(c *Config) { c.MaxJournal = 300 })
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.Write(ctx, "big", "echo:"+strings.Repeat("x", 400)); !errors.Is(err, ErrExited) {
		t.Fatalf("over quota: %v", err)
	}
}

// An agent that stops reading stdin blocks nothing but that write: the
// same controller can still interrupt, a new one can attach and kill, and
// the blocked write then fails.
func TestAgentNotReadingStdin(t *testing.T) {
	dir, done := start(t, func(c *Config) { c.Args = []string{"sh", "-c", "trap '' INT; exec sleep 30"}; c.Env = nil })
	c := attach(t, dir, 0)
	werr := make(chan error, 1)
	go func() {
		_, _, err := c.Write(context.Background(), "big", strings.Repeat("y", 512<<10))
		werr <- err
	}()
	time.Sleep(200 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := c.Signal(ctx, "s0", SigInterrupt); err != nil {
		t.Fatalf("signal behind a blocked write: %v", err)
	}
	c2 := attach(t, dir, 0)
	if _, _, err := c2.Signal(ctx, "k", SigKill); err != nil {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("kill from a new controller: %v\n%s", err, buf[:n])
	}
	if r := nextOut(t, c2); r.Kind != KindExit {
		t.Fatalf("no exit: %+v", r)
	}
	select {
	case err := <-werr:
		if err == nil {
			t.Fatal("the blocked write was acknowledged")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked write never ended")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	done <- nil
}

// An answer is not stuck behind a replay the controller has not read yet.
func TestWriteBeforeDrainingReplay(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	write(t, c, "b", "burst:5000")
	time.Sleep(300 * time.Millisecond)
	c.Close()
	c2 := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := c2.Write(ctx, "e", "echo:1"); err != nil {
		t.Fatalf("write before draining: %v", err)
	}
	// Close with unread records returns and ends the reader.
	c2.Close()
	if _, _, err := c2.Write(ctx, "f", "echo:2"); err == nil {
		t.Fatal("write after close")
	}
}

func TestNegativeAfterAndFileAsDir(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	write(t, c, "e", "echo:a")
	nextOut(t, c)
	c2 := attach(t, dir, -7)
	if r := next(t, c2); r.Seq != 1 {
		t.Fatalf("after -7 starts at %d", r.Seq)
	}
	f := filepath.Join(shortTemp(t), "file")
	os.WriteFile(f, nil, 0o600)
	if err := prepareDir(f); err == nil {
		t.Fatal("a file accepted as the keeper dir")
	}
	if err := prepareDir(filepath.Join(f, "sub")); err == nil {
		t.Fatal("a dir under a file accepted")
	}
}

// An agent that ignores SIGTERM is killed after KillAfter when the keeper
// is stopped.
func TestStubbornAgentIsKilled(t *testing.T) {
	dir := filepath.Join(shortTemp(t), "k")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{Dir: dir, Args: []string{"sh", "-c", "trap '' TERM; echo up; while :; do sleep 0.05; done"}, KillAfter: 100 * time.Millisecond, Linger: time.Millisecond})
	}()
	rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer rcancel()
	if _, err := WaitReady(rctx, dir); err != nil {
		t.Fatal(err)
	}
	c := attach(t, dir, 0)
	nextOut(t, c) // "up": the trap is set
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("keeper did not stop")
	}
	e, err := ReadExit(dir)
	if err != nil || e.Signal != "killed" {
		t.Fatalf("exit %+v %v", e, err)
	}
}

// fakeKeeper says hello, reads one command, then does end(c).
func fakeKeeper(t *testing.T, end func(net.Conn, *json.Encoder)) string {
	dir := shortTemp(t)
	ln, err := net.Listen("unix", filepath.Join(dir, fileSock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		dec, enc := json.NewDecoder(c), json.NewEncoder(c)
		var r request
		dec.Decode(&r)
		enc.Encode(message{T: "hello", V: Version, Epoch: 1, Snapshot: &Snapshot{}})
		dec.Decode(&r)
		end(c, enc)
	}()
	return dir
}

func TestCommandOutcomeOnLostConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dir := fakeKeeper(t, func(net.Conn, *json.Encoder) {}) // hangs up
	c, err := Attach(ctx, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Write(ctx, "a", "x"); !errors.Is(err, ErrUncertain) {
		t.Fatalf("hang-up: %v", err)
	}
	if _, err := c.Next(ctx); err == nil || errors.Is(err, ErrFenced) {
		t.Fatalf("next after hang-up: %v", err)
	}

	dir = fakeKeeper(t, func(_ net.Conn, enc *json.Encoder) { enc.Encode(message{T: "fenced"}) })
	c, err = Attach(ctx, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Write(ctx, "a", "x"); !errors.Is(err, ErrUncertain) || !errors.Is(err, ErrFenced) {
		t.Fatalf("fenced in flight: %v", err)
	}

	dir = fakeKeeper(t, func(_ net.Conn, enc *json.Encoder) {
		enc.Encode(message{T: "err", ID: "a", Code: CodeFenced})
		time.Sleep(200 * time.Millisecond)
	})
	c, err = Attach(ctx, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Write(ctx, "a", "x"); !errors.Is(err, ErrFenced) || errors.Is(err, ErrUncertain) {
		t.Fatalf("fenced answer: %v", err)
	}

	block := make(chan struct{})
	dir = fakeKeeper(t, func(net.Conn, *json.Encoder) { <-block })
	defer close(block)
	c, err = Attach(ctx, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	go c.Write(ctx, "same", "x")
	time.Sleep(50 * time.Millisecond)
	if _, _, err := c.Write(ctx, "same", "x"); err == nil || !strings.Contains(err.Error(), "in flight") {
		t.Fatalf("same id twice: %v", err)
	}
}

// A done record is never refused by the quota: a write that fit is always
// followed by its outcome.
func TestDoneFitsPastQuota(t *testing.T) {
	dir, _ := start(t, func(c *Config) {
		c.MaxJournal = 300
		c.Args = []string{"sh", "-c", "exec cat >/dev/null"}
		c.Env = nil
	})
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	seq, _, err := c.Write(ctx, "w", strings.Repeat("x", 150))
	if err != nil {
		t.Fatal(err)
	}
	recs, err := ReadJournal(dir)
	if err != nil || len(recs) != 2 || recs[1].Kind != KindDone || recs[1].Ref != seq {
		t.Fatalf("journal %+v %v", recs, err)
	}
}

// An outcome that cannot be journaled is not acknowledged as done: the
// answer is CodeUnrecorded (ErrUncertain for the controller).
func TestDoneUnrecorded(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "j")
	if err != nil {
		t.Fatal(err)
	}
	f.Close() // every write fails
	k := &keeper{j: &journal{f: f}}
	o := &outcome{id: "x", seq: 1, done: make(chan struct{})}
	k.settleLocked(o, "", "")
	<-o.done
	if o.code != CodeUnrecorded {
		t.Fatalf("code %q", o.code)
	}
	// The journal now has a write with no outcome: no later controller may
	// replay it as if the outcome were still coming.
	if _, _, err := k.attach(nil, 0); !errors.Is(err, ErrBroken) {
		t.Fatalf("attach after a lost outcome: %v", err)
	}
}

// A keeper that refuses an attach as broken is reported as ErrBroken.
func TestAttachBroken(t *testing.T) {
	d := shortTemp(t)
	ln, err := net.Listen("unix", filepath.Join(d, fileSock))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var r request
		_ = json.NewDecoder(c).Decode(&r)
		_ = json.NewEncoder(c).Encode(message{T: "err", Code: CodeBroken, Msg: "lost outcome"})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := Attach(ctx, d, 0); !errors.Is(err, ErrBroken) {
		t.Fatalf("attach: %v", err)
	}
}

// The agent exits with writes still queued: each gets its done record, and
// all of them come before the exit record.
func TestDoneBeforeExit(t *testing.T) {
	dir, _ := start(t, func(c *Config) {
		c.Args = []string{"sh", "-c", "sleep 0.3"}
		c.Env = nil
	})
	c := attach(t, dir, 0)
	big := strings.Repeat("z", 200<<10) // more than a pipe holds
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, _ = c.Write(context.Background(), fmt.Sprintf("w%d", i), big)
		}(i)
	}
	wg.Wait()
	var exitSeq int64
	for exitSeq == 0 {
		if r := next(t, c); r.Kind == KindExit {
			exitSeq = r.Seq
		}
	}
	recs, err := ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	ins, dones := 0, 0
	for _, r := range recs {
		switch r.Kind {
		case KindIn:
			ins++
		case KindDone:
			dones++
			if r.Seq > exitSeq {
				t.Fatalf("done %d after exit %d", r.Seq, exitSeq)
			}
		}
	}
	if ins != 3 || dones != 3 {
		t.Fatalf("ins %d dones %d", ins, dones)
	}
}

func TestLookupPending(t *testing.T) {
	dir, _ := start(t, func(cfg *Config) {
		cfg.Args = []string{"sh", "-c", "exec sleep 20"}
		cfg.Env = nil
	})
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if seq, err := c.Lookup(ctx, "x"); seq != 0 || err != nil {
		t.Fatalf("unseen: %d %v", seq, err)
	}
	go c.Write(ctx, "x", strings.Repeat("x", 512*1024))
	record, err := c.Next(ctx)
	if err != nil || record.Kind != KindIn {
		t.Fatalf("input: %v", err)
	}
	seq, err := c.Lookup(ctx, "x")
	if seq != record.Seq || !errors.Is(err, ErrPending) {
		t.Fatalf("pending: %d %v", seq, err)
	}
}

func TestLookupOldKeeper(t *testing.T) {
	dir := fakeKeeper(t, func(_ net.Conn, enc *json.Encoder) {
		_ = enc.Encode(message{T: "err", ID: "lookup-1", Code: CodeBadRequest})
	})
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.Lookup(ctx, "x"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("old keeper: %v", err)
	}
}

func TestLookupDeliveredAfterAttach(t *testing.T) {
	dir, _ := start(t, nil)
	first := attach(t, dir, 0)
	seq := write(t, first, "message", "one")
	next := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if got, err := next.Lookup(ctx, "message"); err != nil || got != seq {
		t.Fatalf("lookup: %d %v", got, err)
	}
	if _, _, err := next.Write(ctx, "", "empty"); err == nil {
		t.Fatal("empty write accepted")
	}
	ctx2, stop := context.WithCancel(ctx)
	stop()
	if _, err := next.Lookup(ctx2, "other"); !errors.Is(err, ErrCanceled) {
		t.Fatalf("cancel: %v", err)
	}
}

// A failed lookup must not be interpreted as permission to send again.
func TestLookupAmbiguousReplies(t *testing.T) {
	for _, code := range []string{CodeUnrecorded, "unknown-result"} {
		t.Run(code, func(t *testing.T) {
			dir := fakeKeeper(t, func(_ net.Conn, enc *json.Encoder) {
				_ = enc.Encode(message{T: "err", ID: "lookup-1", Code: code, Seq: 12})
			})
			c := attach(t, dir, 0)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			seq, err := c.Lookup(ctx, "user")
			if err == nil || errors.Is(err, ErrUnsupported) {
				t.Fatalf("unexpected lookup: %v", err)
			}
			if code == CodeUnrecorded && (seq != 12 || !errors.Is(err, ErrUncertain)) {
				t.Fatalf("unrecorded: %d %v", seq, err)
			}
		})
	}
}

// The keeper answers and hangs up, or the caller's context ends, before the
// caller looks: an answer that arrived is the outcome.
func TestAnswerBeatsTheEndOfTheWait(t *testing.T) {
	for range 100 { // select picks at random among what is ready
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		done := make(chan struct{})
		close(done)
		c := &Conn{waiting: map[string]chan message{}, done: done, err: ErrFenced}
		ch := make(chan message, 1)
		ch <- message{T: "ack", ID: "a", Seq: 7}
		m, err := c.answer(ctx, "a", ch)
		if err != nil || m.Seq != 7 {
			t.Fatalf("answer: %d %v", m.Seq, err)
		}
	}
}

// An id is free for the next command only once the reply to the previous one is
// in its channel. The channel has no buffer here, which stops dispatch between
// taking the waiter and delivering.
func TestDispatchDeliversBeforeTheIDIsFree(t *testing.T) {
	ch := make(chan message)
	c := &Conn{waiting: map[string]chan message{"a": ch}}
	go c.dispatch(message{T: "ack", ID: "a", Seq: 7})
	for deadline := time.Now().Add(100 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if !c.mu.TryLock() {
			continue
		}
		_, waits := c.waiting["a"]
		c.mu.Unlock()
		if !waits {
			t.Fatal("the id is free, the reply is not delivered")
		}
	}
	if m := <-ch; m.Seq != 7 {
		t.Fatalf("reply: %+v", m)
	}
}

// A command is cancelled while its reply is dispatched, and the next command
// takes the same id before the first caller looks. Both get their reply.
func TestCancelledCommandLeavesTheNextOneWithTheSameID(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, answered := range []bool{true, false} {
		for range 100 { // select picks at random among what is ready
			first, second := make(chan message, 1), make(chan message, 1)
			c := &Conn{waiting: map[string]chan message{"a": first}, done: make(chan struct{})}
			if answered {
				c.dispatch(message{T: "ack", ID: "a", Seq: 7})
			}
			c.mu.Lock()
			c.waiting["a"] = second
			c.mu.Unlock()

			m, err := c.answer(cancelled, "a", first)
			if answered && (err != nil || m.Seq != 7) {
				t.Fatalf("first command: %d %v", m.Seq, err)
			}
			if !answered && !errors.Is(err, ErrUncertain) {
				t.Fatalf("first command without a reply: %v", err)
			}
			c.dispatch(message{T: "ack", ID: "a", Seq: 7, Dup: true})
			ctx, stop := context.WithTimeout(context.Background(), time.Second)
			m, err = c.answer(ctx, "a", second)
			stop()
			if err != nil || !m.Dup {
				t.Fatalf("second command (first answered: %v): %+v %v", answered, m, err)
			}
		}
	}
}

func TestLookupCancelledBeforeWrite(t *testing.T) {
	// A controller waiting for the encoder can lose its connection or be
	// cancelled. Neither case may leave a waiter behind.
	c := &Conn{waiting: make(map[string]chan message), done: make(chan struct{}), wsem: make(chan struct{}, 1)}
	c.wsem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Lookup(ctx, "user"); !errors.Is(err, ErrCanceled) {
		t.Fatal(err)
	}
	c.err = ErrFenced
	close(c.done)
	if _, err := c.Lookup(context.Background(), "user"); !errors.Is(err, ErrFenced) {
		t.Fatal(err)
	}
	if len(c.waiting) != 0 {
		t.Fatal("leaked lookup waiter")
	}
}

func TestLookupNotedWrite(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	seq, _, err := c.WriteNote(ctx, "request", "hello", "first")
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Lookup(ctx, "request")
	if err != nil || got != seq {
		t.Fatalf("lookup: %d %v", got, err)
	}
	if _, _, err := c.Signal(ctx, "invalid", "invalid"); err == nil || errors.Is(err, ErrUnsupported) {
		t.Fatalf("invalid signal: %v", err)
	}
}

// An agent nobody is attached to ends Unattended after the last detach, not
// earlier: neither while a controller is attached, nor by the time before it.
func TestUnattended(t *testing.T) {
	const bound = time.Second
	// The detach comes at different moments of the keeper's own waiting.
	for _, attached := range []time.Duration{0, bound * 6 / 10, bound * 9 / 10, bound * 3 / 2} {
		t.Run(attached.String(), func(t *testing.T) {
			t.Parallel()
			dir, done := start(t, func(c *Config) { c.Unattended = bound })
			c := attach(t, dir, 0)
			time.Sleep(attached)
			if _, err := ReadExit(dir); err == nil {
				t.Fatal("the agent ended with a controller attached")
			}
			left := time.Now()
			c.Close()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				done <- nil // for the cleanup
			case <-time.After(10 * time.Second):
				t.Fatal("the keeper runs on")
			}
			e, err := ReadExit(dir)
			if err != nil || e.Reason != "unattended" {
				t.Fatalf("exit: %+v %v", e, err)
			}
			if d := e.Time.Sub(left); d < bound {
				t.Fatalf("ended %v after the detach, want at least %v", d, bound)
			}
		})
	}
}

func TestMainRejectsNegativeUnattended(t *testing.T) {
	var stderr strings.Builder
	if code := Main([]string{"-dir", t.TempDir(), "-unattended", "-1s", "--", "true"}, &stderr); code != 2 {
		t.Fatalf("exit code %d: %s", code, stderr.String())
	}
}

// An agent that ended by itself is not "unattended", though its output is
// held open (by a grandchild) past the bound.
func TestUnattendedKeepsTheRealExit(t *testing.T) {
	dir, done := start(t, func(c *Config) {
		c.Args = []string{"sh", "-c", "sleep 3 & exit 0"}
		c.Unattended, c.KillAfter = time.Second, 2*time.Second
	})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	done <- nil // for the cleanup
	if e, err := ReadExit(dir); err != nil || e.Code != 0 || e.Reason != "" {
		t.Fatalf("exit: %+v %v", e, err)
	}
}
