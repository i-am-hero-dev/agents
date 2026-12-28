//go:build !realclaude

package claudehost

import (
	"os"
	"path/filepath"
	"testing"
)

// keptClaude is the claude that the keeper tests run: this test binary under
// the name "claude" (TestMain runs fakeClaude for it). Build with
// -tags realclaude for the real CLI.
func keptClaude(t *testing.T, dir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "claude")
	if err := os.Symlink(exe, path); err != nil {
		t.Fatal(err)
	}
	return path
}
