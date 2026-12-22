package client

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/internal/keptdir"
	"github.com/i-am-hero-dev/agents/keeper"
	"github.com/i-am-hero-dev/agents/transport"
)

// keptBase is a Keeper for a Session: Dir is a base directory, each process
// gets a numbered one under it. Cleanup kills every agent left.
func keptBase(t *testing.T) transport.Keeper {
	t.Helper()
	k := keptTransport(t)
	k.Dir = filepath.Dir(k.Dir) + "/s"
	k.Linger = 300 * time.Millisecond
	t.Cleanup(func() {
		dirs, _, _ := keptdir.List(k.Dir)
		for _, d := range dirs {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if c, err := keeper.Attach(ctx, d, 0); err == nil {
				_, _, _ = c.Signal(ctx, "cleanup", keeper.SigKill)
				c.Close()
			}
			cancel()
		}
	})
	return k
}

// A Session with a Keeper across hosts:
//   - Detach leaves the agent running; a later Session takes it over and
//     emits only what follows the commit point.
//   - A cancelled take-over deletes nothing.
//   - The agent ends while detached and its keeper lingers out: the next
//     Session reads the journal from the file and delivers the uncommitted
//     tail, again after a second crash before the commit; only a commit on
//     a newer keeper retires that journal.
func TestKeeper_SessionTakeOver(t *testing.T) {
	env := fakeClaude(t, memoryModel)
	kt := keptBase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	wd := t.TempDir()
	id := NewSessionID()
	var commitID string
	var commitSeq int64
	committed := func() (string, int64) { return commitID, commitSeq }
	open := func(log *keptLog) *Session {
		k := kt
		s, err := OpenSession(SessionConfig{
			Config: Config{Model: "haiku", WorkDir: wd, Env: env, OnEvent: log.add},
			ID:     id, Keeper: &k, Committed: committed,
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	dir1 := filepath.Join(kt.Dir, "1")

	var log1 keptLog
	s1 := open(&log1)
	if ok, err := s1.TakeOver(ctx); ok || err != nil { // nothing to take over yet
		t.Fatalf("take over of nothing: %v %v", ok, err)
	}
	if _, err := s1.Query(ctx, "Remember: the code word is ALPHA-42. Reply OK.", nil); err != nil {
		t.Fatal(err)
	}
	for _, e := range log1.all() {
		if e.Seq > 0 {
			commitID, commitSeq = e.Keeper, e.Seq
		}
	}
	if commitID == "" || commitID != KeeperID(dir1) {
		t.Fatalf("events carry keeper %q, dir 1 has %q", commitID, KeeperID(dir1))
	}
	if err := s1.Detach(ctx); err != nil {
		t.Fatal(err)
	}

	// A take-over whose ctx is cancelled fails and deletes nothing.
	var logX keptLog
	sx := open(&logX)
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if _, err := sx.TakeOver(cctx); err == nil {
		t.Fatal("a cancelled take-over succeeded")
	}
	if KeeperID(dir1) == "" {
		t.Fatal("a cancelled take-over deleted the keeper directory")
	}

	var log2 keptLog
	s2 := open(&log2)
	if ok, err := s2.TakeOver(ctx); !ok || err != nil {
		t.Fatalf("take over: %v %v", ok, err)
	}
	if ok, err := s2.TakeOver(ctx); !ok || err != nil { // already running
		t.Fatalf("second take over: %v %v", ok, err)
	}
	for _, e := range log2.all() {
		if e.Seq > 0 && e.Seq <= commitSeq {
			t.Fatalf("committed event emitted again: %+v", e.Kind)
		}
	}
	turn, err := s2.Query(ctx, "What is the code word?", nil)
	if err != nil || !strings.Contains(turn.Text, "ALPHA-42") {
		t.Fatalf("the conversation did not go on: %v %+v", err, turn)
	}
	if err := s2.Detach(ctx); err != nil {
		t.Fatal(err)
	}

	// The agent ends while no host is attached, and its keeper goes too.
	c, err := keeper.Attach(ctx, dir1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.EOF(ctx, "end"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	waitGone(t, dir1)

	// The second turn is not committed: two hosts in a row get it from the
	// journal file (the first one crashes before committing).
	for i := 0; i < 2; i++ {
		var log3 keptLog
		s3 := open(&log3)
		if ok, err := s3.TakeOver(ctx); ok || err != nil {
			t.Fatalf("take over of an ended agent: %v %v", ok, err)
		}
		var tail int
		for _, e := range log3.all() {
			if e.Seq > 0 && e.Seq <= commitSeq {
				t.Fatalf("committed event emitted again: %+v", e.Kind)
			}
			if e.Kind == EventStream && strings.Contains(string(e.Stream.Raw), "ALPHA-42") {
				tail++
			}
		}
		if tail == 0 {
			t.Fatalf("host %d: the uncommitted tail was not delivered (commit %d)", i, commitSeq)
		}
		if KeeperID(dir1) == "" {
			t.Fatalf("host %d: the journal was deleted before its commit", i)
		}
		s3.Close() // no Detach, no commit: a crash for this purpose
	}

	// A new process resumes the conversation under keeper 2; once the
	// consumer commits there, keeper 1's journal goes at the next start.
	var log4 keptLog
	s4 := open(&log4)
	defer s4.Close()
	turn, err = s4.Query(ctx, "Repeat the code word.", nil)
	if err != nil || !strings.Contains(turn.Text, "ALPHA-42") {
		t.Fatalf("a new process did not resume the conversation: %v %+v", err, turn)
	}
	dir2 := filepath.Join(kt.Dir, "2")
	if KeeperID(dir2) == "" {
		t.Fatal("the new process has no keeper directory of its own")
	}
	for _, e := range log4.all() {
		if e.Seq > 0 && e.Keeper == KeeperID(dir2) {
			commitID, commitSeq = e.Keeper, e.Seq
		}
	}
	if err := s4.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s4.Query(ctx, "Once more.", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("keeper 1's journal outlived the commit past it: %v", err)
	}
	if err := s4.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

// waitGone waits until no keeper serves dir (it lingered out).
func waitGone(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := transport.Reattach(ctx, dir, 1<<62)
		cancel()
		if err != nil && keptdir.Gone(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the keeper did not go")
}

// The host stays up but loses its connection to the keeper (another
// controller fenced it): the agent runs on, so the next call attaches to
// the same keeper again instead of starting a second one, and the events
// this Session already emitted are not emitted twice.
func TestKeeper_SessionControllerLost(t *testing.T) {
	env := fakeClaude(t, memoryModel)
	kt := keptBase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var log keptLog
	s, err := OpenSession(SessionConfig{
		Config: Config{Model: "haiku", WorkDir: t.TempDir(), Env: env, OnEvent: log.add},
		ID:     NewSessionID(), Keeper: &kt,
		Committed: func() (string, int64) { return "", 0 }, // the consumer committed nothing
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Query(ctx, "Remember: the code word is ALPHA-42. Reply OK.", nil); err != nil {
		t.Fatal(err)
	}
	dir1 := filepath.Join(kt.Dir, "1")
	id1 := KeeperID(dir1)
	c := s.cur.Load()
	// A second controller fences this one; it lets go at once.
	k, err := keeper.Attach(ctx, dir1, 0)
	if err != nil {
		t.Fatal(err)
	}
	k.Close()
	select {
	case <-c.Done():
	case <-ctx.Done():
		t.Fatal("the fenced client did not end")
	}
	// An explicit TakeOver, with no new prompt, reconnects.
	if ok, err := s.TakeOver(ctx); !ok || err != nil {
		t.Fatalf("take over after the lost connection: %v %v", ok, err)
	}
	if c2 := s.cur.Load(); c2 == nil || c2 == c || isDone(c2) {
		t.Fatal("no live client after the take-over")
	}
	turn, err := s.Query(ctx, "What is the code word?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(turn.Text, "ALPHA-42") {
		t.Fatalf("reply %q", turn.Text)
	}
	if _, err := os.Stat(filepath.Join(kt.Dir, "2")); !os.IsNotExist(err) {
		t.Fatalf("a second keeper was started: %v", err)
	}
	if KeeperID(dir1) != id1 {
		t.Fatal("keeper 1 was replaced")
	}
	seen := map[int64]bool{}
	for _, e := range log.all() {
		if e.Seq == 0 {
			continue
		}
		if e.Keeper != id1 {
			t.Fatalf("event from keeper %q", e.Keeper)
		}
		if seen[e.Seq] && e.Kind != EventPermission {
			t.Fatalf("seq %d emitted twice (%s)", e.Seq, e.Kind)
		}
		seen[e.Seq] = true
	}
}
