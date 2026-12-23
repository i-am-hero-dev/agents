// Package keepertest ends the keepers that a test started.
package keepertest

import (
	"context"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/keeper"
)

// Kill kills the agent of the keeper in dir, which outlives its controllers
// by design, and waits for exit.json, the last file the keeper creates. After
// it the test can remove dir: a keeper still writing there would leave the
// folder behind. A dir without a running keeper is fine.
func Kill(t testing.TB, dir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := keeper.Attach(ctx, dir, 1<<62) // no replay of a long journal
	if err != nil {
		if c, err = keeper.Attach(ctx, dir, 0); err != nil {
			return
		}
	}
	defer c.Close()
	_, _, _ = c.Signal(ctx, "cleanup", keeper.SigKill)
	for {
		if _, err := keeper.ReadExit(dir); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Errorf("the keeper in %s did not record the end of its agent", dir)
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}
