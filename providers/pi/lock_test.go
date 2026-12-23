package pi

import (
	"testing"

	"github.com/i-am-hero-dev/agents/internal/keepertest"
	"github.com/i-am-hero-dev/agents/transport"
)

// A program this process is starting has a copy of the lock's file until it
// execs. The lock is free after unlockDir all the same.
func TestUnlockDir_FreeWhileProgramsStart(t *testing.T) {
	keepertest.StartPrograms(t)
	s := &Session{cfg: Config{ID: "session", Keeper: transport.Keeper{Dir: t.TempDir()}}}
	for i := range 3000 {
		if err := s.lockDir(); err != nil {
			t.Fatalf("lock %d: %v", i, err)
		}
		s.unlockDir()
	}
}
