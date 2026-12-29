package keepertest

import (
	"fmt"
	"os/exec"
	"strings"
)

// children are the processes that pid started and that still run.
func children(pid int) (pids []int) {
	out, _ := exec.Command("ps", "-axo", "pid=,ppid=").Output()
	for _, line := range strings.Split(string(out), "\n") {
		var child, parent int
		if n, _ := fmt.Sscan(line, &child, &parent); n == 2 && parent == pid {
			pids = append(pids, child)
		}
	}
	return pids
}
