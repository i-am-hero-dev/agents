package client

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/keeper"
)

// A Session with a Keeper: Detach leaves the agent running, a later
// Session with the same Keeper.Dir takes it over (TakeOver, or its first
// Send) and the conversation goes on; Committed limits what is emitted
// again. A take-over of an agent that exited while detached delivers its
// last events, then a new process resumes the conversation.
func TestKeeper_SessionTakeOver(t *testing.T) {
	env := fakeClaude(t, memoryModel)
	kt := keptTransport(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	wd := t.TempDir()
	id := NewSessionID()
	open := func(log *keptLog, committed func(string) int64) *Session {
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

	var log1 keptLog
	s1 := open(&log1, nil)
	if ok, err := s1.TakeOver(ctx); ok || err != nil { // nothing to take over yet
		t.Fatalf("take over of nothing: %v %v", ok, err)
	}
	if _, err := s1.Query(ctx, "Remember: the code word is ALPHA-42. Reply OK.", nil); err != nil {
		t.Fatal(err)
	}
	var keeperID string
	var committed int64
	for _, e := range log1.all() {
		if e.Seq > 0 {
			keeperID, committed = e.Keeper, e.Seq
		}
	}
	if keeperID == "" || keeperID != KeeperID(kt.Dir) {
		t.Fatalf("events carry keeper %q, dir has %q", keeperID, KeeperID(kt.Dir))
	}
	if err := s1.Detach(ctx); err != nil {
		t.Fatal(err)
	}

	var log2 keptLog
	asked := ""
	s2 := open(&log2, func(k string) int64 { asked = k; return committed })
	if ok, err := s2.TakeOver(ctx); !ok || err != nil {
		t.Fatalf("take over: %v %v", ok, err)
	}
	if ok, err := s2.TakeOver(ctx); !ok || err != nil { // already running
		t.Fatalf("second take over: %v %v", ok, err)
	}
	if asked != keeperID {
		t.Fatalf("Committed asked for %q", asked)
	}
	for _, e := range log2.all() {
		if e.Seq > 0 && e.Seq <= committed {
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

	// The agent exits while no host is attached.
	c, err := keeper.Attach(ctx, kt.Dir, 1<<62)
	if err != nil {
		c, err = keeper.Attach(ctx, kt.Dir, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.EOF(ctx, "end"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	waitExit(t, kt.Dir)

	var log3 keptLog
	s3 := open(&log3, nil)
	defer s3.Close()
	if ok, err := s3.TakeOver(ctx); ok || err != nil {
		t.Fatalf("take over of an exited agent: %v %v", ok, err)
	}
	if _, err := os.Stat(kt.Dir); !os.IsNotExist(err) {
		t.Fatalf("the exited keeper's dir is still there: %v", err)
	}
	turn, err = s3.Query(ctx, "Repeat the code word.", nil)
	if err != nil || !strings.Contains(turn.Text, "ALPHA-42") {
		t.Fatalf("a new process did not resume the conversation: %v %+v", err, turn)
	}
	// Its own process: Detach without a kept process running is Stop.
	if err := s3.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s3.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func waitExit(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if e, err := keeper.ReadExit(dir); err == nil && e != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the agent did not exit")
}
