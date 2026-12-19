//go:build windows

package client

import (
	"errors"
	"os"
)

func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, errLocked
	}
	return f, err
}

func unlockFile(f *os.File, path string) error {
	_ = f.Close()
	return os.Remove(path)
}
