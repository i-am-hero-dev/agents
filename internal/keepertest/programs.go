package keepertest

import (
	"os/exec"
	"sync"
	"testing"
)

// StartPrograms starts short programs all the time until the test ends. Each
// has a copy of this process's open files for a moment, between fork and exec.
func StartPrograms(t testing.TB) {
	t.Helper()
	path, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no program to start: ", err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					_ = exec.Command(path).Run()
				}
			}
		})
	}
	t.Cleanup(func() { close(done); wg.Wait() })
}
