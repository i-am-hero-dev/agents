//go:build !windows

package client

import (
	"errors"
	"os"
	"syscall"
)

func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	return f, nil
}

// unlockFile empties the file and drops the flock. Closing alone would not do:
// a program this process is starting has a copy of the open file until it
// execs, and the lock lives as long as any copy. The file stays: removing it
// would race with a process that opened it to lock.
func unlockFile(f *os.File, _ string) error {
	_ = f.Truncate(0)
	return errors.Join(syscall.Flock(int(f.Fd()), syscall.LOCK_UN), f.Close())
}
