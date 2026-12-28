//go:build realclaude

package claudehost

import (
	"os/exec"
	"testing"
)

// keptClaude is the real CLI from PATH.
func keptClaude(t *testing.T, _ string) string {
	t.Helper()
	path, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude binary not on PATH")
	}
	return path
}
