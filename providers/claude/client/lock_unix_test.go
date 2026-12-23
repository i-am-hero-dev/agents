//go:build !windows

package client

import (
	"testing"

	"github.com/i-am-hero-dev/agents/internal/keepertest"
)

// A program this process is starting has a copy of the lock's file until it
// execs. The lock is free after Unlock all the same.
func TestUnlock_FreeWhileProgramsStart(t *testing.T) {
	keepertest.StartPrograms(t)
	dir := t.TempDir()
	for i := range 3000 {
		l, err := LockSession(dir, "session", "host")
		if err != nil {
			t.Fatalf("lock %d: %v", i, err)
		}
		if err := l.Unlock(); err != nil {
			t.Fatal(err)
		}
	}
}
