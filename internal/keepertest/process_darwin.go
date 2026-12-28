package keepertest

import (
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// listener is the pid of the process that listens on the socket, 0 when none
// does. The kernel answers, so also for a process that hangs.
func listener(sock string) int {
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return 0
	}
	defer func() { _ = c.Close() }()
	raw, err := c.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0
	}
	const solLocal, localPeerPID = 0, 2 // <sys/un.h>
	var pid int32
	_ = raw.Control(func(fd uintptr) {
		n := uint32(unsafe.Sizeof(pid))
		if _, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeerPID, uintptr(unsafe.Pointer(&pid)), uintptr(unsafe.Pointer(&n)), 0); e != 0 {
			pid = 0
		}
	})
	return int(pid)
}

func ps(pid int, field string) string {
	cmd := exec.Command("ps", "-o", field+"=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC") // lstart depends on both
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

// gone: the process ended. A zombie did: whoever has to reap it may hang.
func gone(pid int) bool {
	return syscall.Kill(pid, 0) == syscall.ESRCH || strings.HasPrefix(ps(pid, "state"), "Z")
}

// olderThan: the process runs and started before at, so its pid is not a
// reused one.
func olderThan(pid int, at time.Time) bool {
	s := ps(pid, "lstart")
	started, err := time.Parse("Mon Jan _2 15:04:05 2006", s)
	return err == nil && started.Before(at.Add(time.Second))
}
