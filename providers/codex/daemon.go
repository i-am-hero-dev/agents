package codex

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Daemon constructs the foreground command for a service supervisor. Its
// context belongs to the supervisor, independent of any attached Session.
func Daemon(ctx context.Context, binary, home, socket string) (*exec.Cmd, error) {
	if !filepath.IsAbs(home) || !filepath.IsAbs(socket) {
		return nil, fmt.Errorf("codex: absolute daemon home and socket paths are required")
	}
	if binary == "" {
		binary = "codex"
	}
	version := exec.CommandContext(ctx, binary, "--version")
	version.Env = append(version.Environ(), "CODEX_HOME="+home)
	got, err := version.Output()
	if err != nil {
		return nil, fmt.Errorf("codex: check CLI version: %w", err)
	}
	if strings.TrimSpace(string(got)) != "codex-cli "+Version {
		return nil, fmt.Errorf("codex: expected codex-cli %s, got %q", Version, strings.TrimSpace(string(got)))
	}
	cmd := exec.CommandContext(ctx, binary, "app-server", "--listen", "unix://"+socket)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	return cmd, nil
}
