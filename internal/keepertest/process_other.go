//go:build !linux && !darwin

package keepertest

import (
	"syscall"
	"time"
)

// Keepers refuse every connection here (see keeper/peercred_other.go), so no
// test has one to end.
func listener(string) int { return 0 }

func gone(pid int) bool { return syscall.Kill(pid, 0) == syscall.ESRCH }

func olderThan(int, time.Time) bool { return false }
