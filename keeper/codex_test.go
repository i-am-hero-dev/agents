package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Any id the keeper ever saw is a dup, however many commands came after it:
// a carried-out write and one still blocked in the agent's stdin alike.
func TestOldIDsNeverRunTwice(t *testing.T) {
	dir, _ := start(t, func(c *Config) {
		c.Args = []string{"sh", "-c", "trap '' INT; exec sleep 30"}
		c.Env = nil
	})
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first, _, err := c.Signal(ctx, "first", SigInterrupt)
	if err != nil {
		t.Fatal(err)
	}
	go c.Write(context.Background(), "blocked", strings.Repeat("y", 512<<10))
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 2100; i++ {
		if _, _, err := c.Signal(ctx, fmt.Sprint("s", i), SigInterrupt); err != nil {
			t.Fatal(err)
		}
	}
	if seq, dup, err := c.Signal(ctx, "first", SigInterrupt); err != nil || !dup || seq != first {
		t.Fatalf("old carried-out id: seq %d dup %v err %v", seq, dup, err)
	}
	c2 := attach(t, dir, 0) // the blocked write's controller is gone
	short, scancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer scancel()
	if _, _, err := c2.Write(short, "blocked", "other"); !errors.Is(err, ErrUncertain) {
		t.Fatalf("resend of a blocked id: %v", err)
	}
	if _, _, err := c2.Signal(ctx, SigKill, SigKill); err != nil {
		t.Fatal(err)
	}
	for r := nextOut(t, c2); r.Kind != KindExit; r = nextOut(t, c2) {
	}
	recs, _ := ReadJournal(dir)
	n := 0
	for _, r := range recs {
		if (r.ID == "blocked" || r.ID == "first") && r.Kind != KindDone {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d journal records for the two ids, want 2", n)
	}
}

func TestAttachCancelOnSilentPeer(t *testing.T) {
	dir := shortTemp(t)
	ln, err := net.Listen("unix", filepath.Join(dir, fileSock))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() // says nothing
		}
	}()
	ctx, cancel := context.WithCancel(context.Background()) // no deadline
	time.AfterFunc(100*time.Millisecond, cancel)
	begun := time.Now()
	if _, err := Attach(ctx, dir, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("attach: %v", err)
	}
	if d := time.Since(begun); d > 2*time.Second {
		t.Fatalf("attach took %v after cancel", d)
	}
}

// A write the keeper does not read ends with ctx, as uncertain.
func TestWriteCancelWhileBlocked(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	dir := fakeKeeperSilent(t, block)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Attach(ctx, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer wcancel()
	begun := time.Now()
	if _, _, err := c.Write(wctx, "big", strings.Repeat("z", 8<<20)); !errors.Is(err, ErrUncertain) {
		t.Fatalf("blocked write: %v", err)
	}
	if d := time.Since(begun); d > 2*time.Second {
		t.Fatalf("write took %v", d)
	}
}

// fakeKeeperSilent says hello and then reads nothing until block closes.
func fakeKeeperSilent(t *testing.T, block chan struct{}) string {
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
		var r request
		json.NewDecoder(c).Decode(&r)
		json.NewEncoder(c).Encode(message{T: "hello", V: Version, Epoch: 1, Snapshot: &Snapshot{}})
		<-block
	}()
	return dir
}

func TestBoundedQueueAndReattach(t *testing.T) {
	dir, _ := start(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := AttachWith(ctx, dir, 0, AttachOptions{MaxQueue: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// The burst may fill the queue before the reply to this very command.
	if _, _, err := c.Write(ctx, "b", "burst:100"); err != nil && !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // nothing taken meanwhile: the queue fills
	var last int64
	for {
		r, err := c.Next(ctx)
		if err != nil {
			if !errors.Is(err, ErrBehind) {
				t.Fatalf("end: %v", err)
			}
			break
		}
		last = r.Seq
	}
	if last == 0 || last > 10 {
		t.Fatalf("took %d records before ErrBehind", last)
	}
	c2 := attach(t, dir, last)
	for want := last + 1; want <= 101; want++ {
		if r := next(t, c2); r.Seq != want {
			t.Fatalf("got %d want %d", r.Seq, want)
		}
	}
}

func TestCursorAheadFencesNothing(t *testing.T) {
	dir, _ := start(t, nil)
	c := attach(t, dir, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var ce *CursorError
	if _, err := Attach(ctx, dir, 1000); !errors.As(err, &ce) || ce.After != 1000 || ce.Last != 0 {
		t.Fatalf("cursor ahead: %v", err)
	}
	write(t, c, "still", "echo:mine") // the controller was not fenced
}

// A terminal status that cannot be stored is reported by Run; the one that
// could be stored is still there.
func TestTerminalPersistenceFailure(t *testing.T) {
	dir, done := start(t, nil)
	if err := os.Mkdir(filepath.Join(dir, fileExit), 0o700); err != nil { // rename onto a dir fails
		t.Fatal(err)
	}
	c := attach(t, dir, 0)
	write(t, c, "x", "exit:4")
	if r := nextOut(t, c); r.Kind != KindExit || r.Exit.Code != 4 {
		t.Fatalf("exit record: %+v", r)
	}
	err := <-done
	done <- nil
	if err == nil || !strings.Contains(err.Error(), "exit.json") {
		t.Fatalf("Run: %v", err)
	}
}
