package keepertest

import (
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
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
	pid := 0
	_ = raw.Control(func(fd uintptr) {
		if cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED); err == nil {
			pid = int(cred.Pid)
		}
	})
	return pid
}

// stat is /proc/PID/stat from the third field on, the state; nil without the
// process. Read from there because small images have no ps.
func stat(pid int) []string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil
	}
	s := string(b)
	return strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
}

// gone: the process ended. A zombie did: whoever has to reap it may hang.
func gone(pid int) bool {
	f := stat(pid)
	return len(f) == 0 || f[0] == "Z" || f[0] == "X"
}

// olderThan: the process runs and started before at, so its pid is not a
// reused one.
func olderThan(pid int, at time.Time) bool {
	f := stat(pid)
	b, err := os.ReadFile("/proc/uptime")
	if err != nil || len(f) < 20 {
		return false
	}
	up, _, _ := strings.Cut(string(b), " ")
	uptime, err1 := strconv.ParseFloat(up, 64)
	started, err2 := strconv.ParseFloat(f[19], 64) // starttime, in 1/100 s since boot
	if err1 != nil || err2 != nil {
		return false
	}
	age := time.Duration((uptime - started/100) * float64(time.Second))
	return time.Now().Add(-age).Before(at.Add(time.Second))
}
