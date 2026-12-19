//go:build darwin

package keeper

import (
	"net"
	"os"
	"syscall"
	"unsafe"
)

// getsockopt levels and options of <sys/un.h>: SOL_LOCAL, LOCAL_PEERCRED,
// LOCAL_PEERPID.
const (
	solLocal      = 0
	localPeerCred = 1
	localPeerPID  = 2
)

// xucred is struct xucred of <sys/ucred.h>.
type xucred struct {
	Version uint32
	UID     uint32
	NGroups int16
	Groups  [16]uint32
}

// peerCred returns the uid and pid of the process on the other end.
func peerCred(c *net.UnixConn) (uid, pid int, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return -1, 0, err
	}
	var cred xucred
	var p int32
	var serr error
	if err := raw.Control(func(fd uintptr) {
		n := uint32(unsafe.Sizeof(cred))
		if _, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeerCred, uintptr(unsafe.Pointer(&cred)), uintptr(unsafe.Pointer(&n)), 0); e != 0 {
			serr = e
			return
		}
		n = uint32(unsafe.Sizeof(p))
		if _, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeerPID, uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&n)), 0); e != 0 {
			serr = e
		}
	}); err != nil {
		return -1, 0, err
	}
	if serr != nil {
		return -1, 0, serr
	}
	return int(cred.UID), int(p), nil
}

func ownerUID(st os.FileInfo) (int, bool) {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(s.Uid), true
}
