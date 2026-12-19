//go:build !linux && !darwin

package keeper

import (
	"errors"
	"net"
	"os"
)

func peerCred(*net.UnixConn) (int, int, error) {
	return -1, 0, errors.New("keeper: peer credentials are not supported on this OS")
}

func ownerUID(os.FileInfo) (int, bool) { return 0, false }
