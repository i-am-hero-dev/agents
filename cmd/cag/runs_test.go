package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/flow/graph"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storeWith writes a done run, a paused run and a failed run into a FileStore.
func storeWith(t *testing.T) (dir string, ids map[string]string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "store")
	store, err := graph.FileStore(dir)
	require.NoError(t, err)
	mk := func(pause, fail bool) *graph.Runnable[wst] {
		r, err := graph.New[wst]("w").
			AddNode("a", graph.Func(func(s *wst) error { s.N++; return nil })).
			AddNode("b", func(ctx context.Context, s *wst) error {
				if _, ok := graph.Answer(ctx); !ok && pause {
					return graph.Interrupt("sure?")
				}
				if fail {
					return errors.New("boom")
				}
				return nil
			}).
			AddEdge(graph.Start, "a").AddEdge("a", "b").AddEdge("b", graph.End).
			Compile(graph.WithCheckpointStore(store))
		require.NoError(t, err)
		return r
	}
	before := map[string]bool{}
	ids = map[string]string{}
	one := func(label string) {
		l, err := store.List(context.Background())
		require.NoError(t, err)
		for _, s := range l {
			if !before[s.RunID] {
				before[s.RunID] = true
				ids[label] = s.RunID
			}
		}
	}
	_, _, err = mk(false, false).Run(context.Background(), wst{})
	require.NoError(t, err)
	one("done")
	_, _, err = mk(true, false).Run(context.Background(), wst{})
	require.ErrorIs(t, err, graph.ErrInterrupt)
	one("paused")
	_, _, err = mk(false, true).Run(context.Background(), wst{})
	require.Error(t, err)
	one("failed")
	require.Len(t, ids, 3)
	return dir, ids
}

func TestRunsListAndTimeline(t *testing.T) {
	dir, ids := storeWith(t)
	var out bytes.Buffer
	require.NoError(t, runsRun([]string{dir}, &out, io.Discard))
	got := out.String()
	for label, id := range ids {
		line := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(id) + `.*$`).FindString(got)
		require.NotEmpty(t, line, got)
		assert.Contains(t, line, label)
	}
	assert.Contains(t, got, "RUN")
	assert.Contains(t, got, "s ago")

	out.Reset()
	require.NoError(t, runsRun([]string{dir, ids["paused"]}, &out, io.Discard))
	assert.Contains(t, out.String(), "run_start")
	assert.Contains(t, out.String(), "node_commit")
	assert.Contains(t, out.String(), `question="sure?"`)
	assert.Contains(t, out.String(), "next=b")

	out.Reset()
	require.NoError(t, runsRun([]string{dir, ids["failed"]}, &out, io.Discard))
	assert.Contains(t, out.String(), "err=")
}

func TestRunsErrors(t *testing.T) {
	var b bytes.Buffer
	assert.ErrorAs(t, runsRun(nil, &b, &b), new(usageError))
	assert.ErrorAs(t, runsRun([]string{"a", "b", "c"}, &b, &b), new(usageError))
	assert.Error(t, runsRun([]string{"--nope"}, &b, &b))
	assert.Error(t, runsRun([]string{filepath.Join(t.TempDir(), "missing")}, &b, &b))
	f := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(f, nil, 0o600))
	assert.ErrorContains(t, runsRun([]string{f}, &b, &b), "not a directory")
	dir := t.TempDir()
	b.Reset()
	require.NoError(t, runsRun([]string{dir}, &b, &b))
	assert.Contains(t, b.String(), "no runs")
	assert.ErrorContains(t, runsRun([]string{dir, "nope"}, &b, &b), "not found")
	assert.Equal(t, traceUsage, usageError{}.Error())
}

func TestHelpers(t *testing.T) {
	assert.Equal(t, "-", dash(""))
	assert.Equal(t, "x", dash("x"))
	assert.Equal(t, "", stepStr(0))
	assert.Equal(t, "3", stepStr(3))
	assert.Equal(t, "-", ago(time.Time{}))
	assert.Equal(t, "5m ago", ago(time.Now().Add(-5*time.Minute)))
	assert.Equal(t, "3h ago", ago(time.Now().Add(-3*time.Hour)))
	assert.Equal(t, "3d ago", ago(time.Now().Add(-72*time.Hour)))
	d := detail(graph.Record{Kind: graph.KindFork, From: "r1", FromSeq: 4, Next: "x", CostUSD: 1, DurationMS: 5, SessionID: "s", Answer: "a"})
	for _, w := range []string{"next=x", "cost=$1.0000", "took=5ms", "session=s", `answer="a"`, "from=r1@4"} {
		assert.Contains(t, d, w)
	}
	assert.Contains(t, detail(graph.Record{Kind: graph.KindEdge, From: "p"}), "from=p")
}

func TestPauseCommand(t *testing.T) {
	dir, ids := storeWith(t)
	var out bytes.Buffer
	require.NoError(t, pauseRun([]string{dir, ids["failed"]}, &out, io.Discard))
	assert.Contains(t, out.String(), "pause requested: "+ids["failed"])
	ok, err := graph.FilePause{Dir: dir}.PauseRequested(context.Background(), ids["failed"])
	require.NoError(t, err)
	assert.True(t, ok)

	// The marker file is not listed as a run.
	out.Reset()
	require.NoError(t, runsRun([]string{dir}, &out, io.Discard))
	assert.Equal(t, 4, strings.Count(out.String(), "\n"), out.String()) // header + 3 runs

	assert.ErrorContains(t, pauseRun([]string{dir, ids["done"]}, &out, io.Discard), "already finished")
	assert.ErrorContains(t, pauseRun([]string{dir, "nope"}, &out, io.Discard), "not found")
	assert.ErrorContains(t, pauseRun([]string{dir, "../x"}, &out, io.Discard), "invalid run id")
	assert.ErrorAs(t, pauseRun([]string{dir}, &out, io.Discard), new(usageError))
	assert.Error(t, pauseRun([]string{"--nope"}, &out, io.Discard))
}

// A run compiled with the FilePause signal stops on `cag pause` and continues
// on Recover.
func TestPauseCommandStopsRun(t *testing.T) {
	dir := t.TempDir()
	store, err := graph.FileStore(dir)
	require.NoError(t, err)
	mk := func(onA func(ctx context.Context)) *graph.Runnable[wst] {
		r, err := graph.New[wst]("w").
			AddNode("a", func(ctx context.Context, s *wst) error { onA(ctx); s.N++; return nil }).
			AddNode("b", graph.Func(func(s *wst) error { s.N += 10; return nil })).
			AddEdge(graph.Start, "a").AddEdge("a", "b").AddEdge("b", graph.End).
			Compile(graph.WithCheckpointStore(store), graph.WithPauseSignal(graph.FilePause{Dir: dir}))
		require.NoError(t, err)
		return r
	}
	_, _, err = mk(func(ctx context.Context) {
		require.NoError(t, pauseRun([]string{dir, graph.RunID(ctx)}, io.Discard, io.Discard))
	}).Run(context.Background(), wst{})
	var pe *graph.PausedError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, "b", pe.Node)

	var out bytes.Buffer
	require.NoError(t, runsRun([]string{dir}, &out, io.Discard))
	assert.Contains(t, out.String(), "paused")

	s, _, err := mk(func(context.Context) {}).Recover(context.Background(), pe.RunID)
	require.NoError(t, err)
	assert.Equal(t, 11, s.N)
}
