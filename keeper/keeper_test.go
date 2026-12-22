package keeper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake agent (KEEPER_FAKE_AGENT=1). It reads
// stdin lines:
//
//	echo:<text>   prints {"type":"echo","text":<text>}
//	ask:<id>      prints a control_request with request_id <id>
//	burst:<n>     prints n lines {"type":"n","i":k}
//	partial:<t>   prints <t> with no newline and exits 0
//	exit:<code>   exits with code
//	stderr:<n>    writes n bytes to stderr
//
// and a control_response for an asked id prints {"type":"answered","id":...}.
func TestMain(m *testing.M) {
	if os.Getenv("KEEPER_FAKE_AGENT") == "1" {
		fakeAgent()
		return
	}
	os.Exit(m.Run())
}

func fakeAgent() {
	out := bufio.NewWriter(os.Stdout)
	emit := func(v any) {
		b, _ := json.Marshal(v)
		out.Write(append(b, '\n'))
		out.Flush()
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "{") {
			var p claudeLine
			_ = json.Unmarshal([]byte(line), &p)
			if p.Type == "control_response" {
				emit(map[string]string{"type": "answered", "id": p.Response.RequestID})
			}
			continue
		}
		cmd, arg, _ := strings.Cut(line, ":")
		switch cmd {
		case "echo":
			emit(map[string]string{"type": "echo", "text": arg})
		case "ask":
			emit(map[string]any{"type": "control_request", "request_id": arg, "request": map[string]string{"subtype": "can_use_tool"}})
		case "burst":
			n, _ := strconv.Atoi(arg)
			for i := 1; i <= n; i++ {
				emit(map[string]int{"i": i})
			}
		case "partial":
			out.WriteString(arg)
			out.Flush()
			os.Exit(0)
		case "exit":
			n, _ := strconv.Atoi(arg)
			os.Exit(n)
		case "dial":
			// The agent tries to drive its own keeper.
			c, err := Attach(context.Background(), arg, 0)
			if err == nil {
				c.Close()
				emit(map[string]string{"type": "dial", "result": "attached"})
			} else {
				emit(map[string]string{"type": "dial", "result": err.Error()})
			}
		case "stderr":
			n, _ := strconv.Atoi(arg)
			os.Stderr.Write([]byte(strings.Repeat("e", n)))
			emit(map[string]string{"type": "stderr-done"})
		}
	}
}

// start runs a keeper over the fake agent and waits until it is ready.
func start(t *testing.T, mod func(*Config)) (dir string, done chan error) {
	t.Helper()
	dir = filepath.Join(shortTemp(t), "k")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Dir: dir, Args: []string{exe}, Env: append(os.Environ(), "KEEPER_FAKE_AGENT=1"),
		Tracker: &claudeTracker{}, Linger: 200 * time.Millisecond,
	}
	if mod != nil {
		mod(&cfg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("keeper did not stop")
		}
	})
	rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer rcancel()
	if _, err := WaitReady(rctx, dir); err != nil {
		select {
		case e := <-done:
			t.Fatalf("keeper ended: %v", e)
		default:
		}
		t.Fatal(err)
	}
	return dir, done
}

// shortTemp: unix socket paths are limited to ~104 bytes on macOS, and
// t.TempDir paths are long.
func shortTemp(t *testing.T) string {
	d, err := os.MkdirTemp("/tmp", "kp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func attach(t *testing.T, dir string, after int64) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Attach(ctx, dir, after)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func write(t *testing.T, c *Conn, id, line string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	seq, dup, err := c.Write(ctx, id, line)
	if err != nil || dup {
		t.Fatalf("write %s: seq %d dup %v err %v", id, seq, dup, err)
	}
	return seq
}

// next reads records until one of kind out arrives (skipping the echo of
// commands) and returns it.
func nextOut(t *testing.T, c *Conn) Record {
	t.Helper()
	for {
		r := next(t, c)
		if r.Kind == KindOut || r.Kind == KindExit || r.Kind == KindPartial {
			return r
		}
	}
}

func next(t *testing.T, c *Conn) Record {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := c.Next(ctx)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	return r
}

func TestWriteEchoAndJournal(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	if c.Epoch != 1 || !c.Snapshot.Running || c.Snapshot.LastSeq != 0 || c.Snapshot.AgentPID == 0 {
		t.Fatalf("hello: epoch %d snap %+v", c.Epoch, c.Snapshot)
	}
	seq := write(t, c, "c1", "echo:hi")
	in := next(t, c)
	if in.Kind != KindIn || in.Seq != seq || in.ID != "c1" || in.Line != "echo:hi" || in.Epoch != 1 {
		t.Fatalf("in record = %+v", in)
	}
	// The write's outcome and the agent's answer, in either order.
	var out, done Record
	for out.Kind == "" || done.Kind == "" {
		switch r := next(t, c); r.Kind {
		case KindOut:
			out = r
		case KindDone:
			done = r
		}
	}
	if out.Line != `{"text":"hi","type":"echo"}` || out.Seq <= seq {
		t.Fatalf("out record = %+v", out)
	}
	if done.ID != "c1" || done.Ref != seq || done.Code != "" {
		t.Fatalf("done record = %+v", done)
	}
	recs, err := ReadJournal(dir)
	if err != nil || len(recs) != 3 {
		t.Fatalf("journal = %+v, %v", recs, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, fileEpoch))
	if string(b) != "1" {
		t.Fatalf("epoch file %q", b)
	}
	for name, want := range map[string]os.FileMode{"": 0o700, fileSock: 0o600, fileJournal: 0o600} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s mode %v (%v), want %v", name, st.Mode().Perm(), err, want)
		}
	}
}

// S7: a newer attach fences the older controller; its writes are refused
// and nothing reaches the agent.
func TestFencedControllerCannotWrite(t *testing.T) {
	dir, _ := start(t, nil)
	old := attach(t, dir, 0)
	write(t, old, "a", "echo:1")
	nw := attach(t, dir, 0)
	if nw.Epoch != 2 {
		t.Fatalf("epoch %d", nw.Epoch)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := old.Next(ctx); err == nil {
		for err == nil {
			_, err = old.Next(ctx)
		}
	}
	if !errors.Is(old.Err(), ErrFenced) {
		t.Fatalf("old controller ended with %v", old.Err())
	}
	if _, _, err := old.Write(ctx, "b", "echo:2"); !errors.Is(err, ErrFenced) {
		t.Fatalf("fenced write: %v", err)
	}
	// A stale-epoch command on a live connection is refused by the keeper.
	enc, dec, _ := raw(t, dir, request{Op: "attach", V: Version})
	var hello message
	dec.Decode(&hello)
	enc.Encode(request{Op: "write", ID: "b", Epoch: hello.Epoch - 1, Line: "echo:2"})
	var m message
	for m.T == "" || m.T == "rec" {
		m = message{}
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
	}
	if m.Code != CodeFenced {
		t.Fatalf("stale epoch: %+v", m)
	}
	recs, _ := ReadJournal(dir)
	for _, r := range recs {
		if r.ID == "b" {
			t.Fatal("a fenced command reached the journal")
		}
	}
}

// A command id is executed once: a resend after a lost answer is
// acknowledged as a duplicate and not written again.
func TestCommandIDDedup(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	seq := write(t, c, "x", "echo:once")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s2, dup, err := c.Write(ctx, "x", "echo:once")
	if err != nil || !dup || s2 != seq {
		t.Fatalf("resend: seq %d dup %v err %v", s2, dup, err)
	}
	// After a re-attach the outcome is in the snapshot, and a resend is still a dup.
	c.Close()
	c2 := attach(t, dir, 0)
	if c2.Snapshot.Commands["x"] != seq {
		t.Fatalf("snapshot commands %v", c2.Snapshot.Commands)
	}
	if s3, dup, err := c2.Write(ctx, "x", "echo:once"); err != nil || !dup || s3 != seq {
		t.Fatalf("resend after attach: %d %v %v", s3, dup, err)
	}
	time.Sleep(100 * time.Millisecond)
	recs, _ := ReadJournal(dir)
	echoes := 0
	for _, r := range recs {
		if strings.Contains(r.Line, `"once"`) {
			echoes++
		}
	}
	if echoes != 1 {
		t.Fatalf("agent echoed %d times", echoes)
	}
}

// S6 at the keeper level: whatever seq the consumer committed before it
// crashed, attaching after it gives exactly the records that follow, in
// order, then live ones.
func TestReattachAfterCommittedSeq(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	write(t, c, "b", "burst:20")
	var all []Record
	outs, dones := 0, 0
	for outs < 20 || dones < 1 { // the in record, its done record, 20 lines
		r := next(t, c)
		all = append(all, r)
		switch r.Kind {
		case KindOut:
			outs++
		case KindDone:
			dones++
		}
	}
	last := int64(len(all))
	for _, committed := range []int64{0, 1, 7, last} {
		c.Close()
		c = attach(t, dir, committed)
		if c.Snapshot.LastSeq != last {
			t.Fatalf("last seq %d, want %d", c.Snapshot.LastSeq, last)
		}
		for want := committed + 1; want <= last; want++ {
			if r := next(t, c); r.Seq != want || r.Line != all[want-1].Line {
				t.Fatalf("after %d: got seq %d, want %d", committed, r.Seq, want)
			}
		}
	}
	seq := write(t, c, "e", "echo:live")
	if seq != last+1 {
		t.Fatalf("live seq %d", seq)
	}
	if r := next(t, c); r.Seq != last+1 {
		t.Fatalf("live in record seq %d", r.Seq)
	}
	if r := nextOut(t, c); r.Seq <= last+1 || !strings.Contains(r.Line, "live") {
		t.Fatalf("live out %+v", r)
	}
}

// Output written while no controller is attached is all there on attach.
func TestOutputWhileDetached(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	write(t, c, "b", "burst:50")
	c.Close()
	time.Sleep(200 * time.Millisecond)
	c2 := attach(t, dir, 1)
	var prev int64 = 1
	for i := 1; i <= 50; i++ {
		r := nextOut(t, c2)
		if r.Seq <= prev || r.Line != fmt.Sprintf(`{"i":%d}`, i) {
			t.Fatalf("record %d = %+v", i, r)
		}
		prev = r.Seq
	}
}

// S5 at the keeper level: the agent asks while nobody is attached; the next
// attach sees the request pending, answering it by request id reaches the
// agent once and clears it.
func TestPendingControlSurvivesDetach(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	write(t, c, "q", "ask:req-1")
	c.Close()
	time.Sleep(150 * time.Millisecond)
	c2 := attach(t, dir, 0)
	p := c2.Snapshot.Pending
	if len(p) != 1 || p[0].RequestID != "req-1" || p[0].Seq < 2 || !strings.Contains(p[0].Line, "control_request") {
		t.Fatalf("pending = %+v", p)
	}
	resp := `{"type":"control_response","response":{"subtype":"success","request_id":"req-1","response":{"behavior":"allow"}}}`
	write(t, c2, "r", resp)
	for {
		r := nextOut(t, c2)
		if strings.Contains(r.Line, "answered") {
			break
		}
	}
	c3 := attach(t, dir, 0)
	if len(c3.Snapshot.Pending) != 0 {
		t.Fatalf("still pending: %+v", c3.Snapshot.Pending)
	}
	// A cancel from the agent also clears a request.
	tr := &claudeTracker{}
	tr.Out(1, []byte(`{"type":"control_request","request_id":"z"}`))
	tr.Out(2, []byte(`{"type":"control_cancel_request","request_id":"z"}`))
	tr.Out(3, []byte(`{"type":"assistant"}`))
	if len(tr.Pending()) != 0 {
		t.Fatal("cancel did not clear")
	}
}

func TestExitPartialAndPostMortem(t *testing.T) {
	dir, done := start(t, nil)
	c := attach(t, dir, 0)
	write(t, c, "p", "partial:half a line")
	r := nextOut(t, c)
	if r.Kind != KindPartial || r.Line != "half a line" {
		t.Fatalf("partial = %+v", r)
	}
	ex := nextOut(t, c)
	if ex.Kind != KindExit || ex.Exit == nil || ex.Exit.Code != 0 {
		t.Fatalf("exit = %+v", ex)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	if _, _, err := c.Write(ctx, "late", "echo:x"); !errors.Is(err, ErrExited) {
		t.Fatalf("write after exit: %v", err)
	}
	err = <-done
	done <- err // for the cleanup
	if err != nil {
		t.Fatal(err)
	}
	e, err := ReadExit(dir)
	if err != nil || e.Code != 0 {
		t.Fatalf("exit.json %+v %v", e, err)
	}
	recs, _ := ReadJournal(dir)
	if recs[len(recs)-1].Kind != KindExit {
		t.Fatalf("journal does not end with exit: %+v", recs)
	}
	if _, err := os.Stat(filepath.Join(dir, fileJournal)); err != nil {
		t.Fatal("directory was not kept")
	}
}

func TestExitCodeAndSignal(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	write(t, c, "e", "exit:3")
	if r := nextOut(t, c); r.Kind != KindExit || r.Exit.Code != 3 {
		t.Fatalf("exit = %+v", r)
	}

	dir2, _ := start(t, nil)
	c2 := attach(t, dir2, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c2.Signal(ctx, "k", SigKill); err != nil {
		t.Fatal(err)
	}
	r := nextOut(t, c2)
	if r.Kind != KindExit || r.Exit.Code != -1 || r.Exit.Signal != "killed" {
		t.Fatalf("killed = %+v", r.Exit)
	}
	if _, _, err := c2.Signal(ctx, "k2", "hup"); err == nil {
		t.Fatal("unknown signal accepted")
	}
}

func TestEOFEndsAgent(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.EOF(ctx, "eof"); err != nil {
		t.Fatal(err)
	}
	if r := nextOut(t, c); r.Kind != KindExit || r.Exit.Code != 0 {
		t.Fatalf("after eof: %+v", r)
	}
}

func TestJournalQuotaEndsAgent(t *testing.T) {
	dir, _ := start(t, func(c *Config) { c.MaxJournal = 2000 })
	c := attach(t, dir, 0)
	write(t, c, "b", "burst:1000")
	for {
		r := nextOut(t, c)
		if r.Kind == KindExit {
			if r.Exit.Reason != "journal quota" {
				t.Fatalf("exit = %+v", r.Exit)
			}
			return
		}
	}
}

func TestStderrIsCapped(t *testing.T) {
	dir, _ := start(t, func(c *Config) { c.MaxStderr = 100 })
	c := attach(t, dir, 0)
	write(t, c, "s", "stderr:5000")
	write(t, c, "x", "exit:0")
	// The exit is recorded after all of stderr was copied; a stdout line says
	// nothing about it.
	for nextOut(t, c).Kind != KindExit {
	}
	b, err := os.ReadFile(filepath.Join(dir, fileStderr))
	if err != nil || len(b) != 100 {
		t.Fatalf("stderr.log has %d bytes: %v", len(b), err)
	}
}

// A controller that does not read is disconnected rather than holding the
// agent back; it re-attaches from its last seq and loses nothing.
func TestSlowControllerIsDropped(t *testing.T) {
	dir, _ := start(t, func(c *Config) { c.Queue = 4 })
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The burst may drop c before the reply to this very command is sent.
	if _, _, err := c.Write(ctx, "b", "burst:5000"); err != nil && !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // c reads nothing meanwhile
	var last int64
	for {
		r, err := c.Next(ctx)
		if err != nil {
			break
		}
		if r.Seq != last+1 {
			t.Fatalf("gap: %d after %d", r.Seq, last)
		}
		last = r.Seq
	}
	if last >= 5001 {
		t.Skip("the controller kept up; nothing to drop")
	}
	c2 := attach(t, dir, last)
	for want := last + 1; want <= 5001; want++ {
		if r := next(t, c2); r.Seq != want {
			t.Fatalf("after re-attach: %d, want %d", r.Seq, want)
		}
	}
}

func TestPrepareDirRefusals(t *testing.T) {
	base := shortTemp(t)
	full := filepath.Join(base, "full")
	os.MkdirAll(full, 0o700)
	os.WriteFile(filepath.Join(full, "x"), nil, 0o600)
	if err := prepareDir(full); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("non-empty: %v", err)
	}
	open := filepath.Join(base, "open")
	os.MkdirAll(open, 0o755)
	if err := prepareDir(open); err == nil || !strings.Contains(err.Error(), "0700") {
		t.Fatalf("0755: %v", err)
	}
	if err := prepareDir(""); err == nil {
		t.Fatal("empty dir accepted")
	}
	if err := Run(context.Background(), Config{Dir: filepath.Join(base, "n")}); err == nil {
		t.Fatal("no agent accepted")
	}
}

func TestAttachRefusals(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := Attach(ctx, shortTemp(t), 0); err == nil {
		t.Fatal("attach to nothing")
	}
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	if _, _, err := c.Write(ctx, "", "x"); err == nil {
		t.Fatal("command without id")
	}
}

func TestMainFlags(t *testing.T) {
	var buf strings.Builder
	if code := Main([]string{"-tracker", "nope", "-dir", "x", "--", "true"}, &buf); code != 2 || !strings.Contains(buf.String(), "unknown tracker") {
		t.Fatalf("code %d: %s", code, buf.String())
	}
	if code := Main([]string{"-bogus"}, &buf); code != 2 {
		t.Fatalf("bad flag code %d", code)
	}
	if code := Main([]string{"-dir", filepath.Join(shortTemp(t), "m")}, &buf); code != 1 {
		t.Fatalf("no agent code %d", code)
	}
	exe, _ := os.Executable()
	dir := filepath.Join(shortTemp(t), "m")
	t.Setenv("KEEPER_FAKE_AGENT", "1")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := WaitReady(ctx, dir); err != nil {
			return
		}
		c, err := Attach(ctx, dir, 0)
		if err != nil {
			return
		}
		_, _, _ = c.Write(ctx, "x", "exit:0")
	}()
	if code := Main([]string{"-tracker", "claude", "-linger", "10ms", "-dir", dir, "--", exe}, &buf); code != 0 {
		t.Fatalf("Main = %d: %s", code, buf.String())
	}
	if e, err := ReadExit(dir); err != nil || e.Code != 0 {
		t.Fatalf("exit %+v %v", e, err)
	}
}
