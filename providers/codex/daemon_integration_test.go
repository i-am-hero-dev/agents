//go:build integration

package codex

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startAppServer(t *testing.T, ctx context.Context, config string) Config {
	t.Helper()
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex is unavailable")
	}
	root, err := os.MkdirTemp("", "codex-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home, workspace, socket := filepath.Join(root, "home"), filepath.Join(root, "work"), filepath.Join(root, "s")
	for _, path := range []string{home, workspace} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if config != "" {
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd, err := Daemon(ctx, binary, home, socket)
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(root, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		_ = log.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = log.Close()
		if t.Failed() {
			if b, err := os.ReadFile(log.Name()); err == nil {
				t.Logf("app-server: %s", b)
			}
		}
	})
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if stat, err := os.Stat(socket); err == nil && stat.Mode()&os.ModeSocket != 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("app-server never created its socket")
		case <-tick.C:
		}
	}
	return Config{ID: "test", Socket: socket, Cwd: workspace, ApprovalPolicy: "never", Sandbox: "read-only"}
}

func TestEmptyThreadReattach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	config := startAppServer(t, ctx, "")
	first, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if err := first.Attach(ctx); err != nil {
		t.Fatal(err)
	}
	config.ThreadID = first.ThreadID()
	first.Detach()
	second, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := second.Attach(ctx); !errors.Is(err, ErrNoRollout) {
		t.Fatalf("attach empty thread: %v, want ErrNoRollout", err)
	}
	if got := second.ThreadID(); got != config.ThreadID {
		t.Fatalf("thread changed to %q", got)
	}
	if got := second.Log().Last(); got != 0 {
		t.Fatalf("failed attach logged %d events", got)
	}
}

func TestDialRejectsHTTPWithoutUpgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "codex-upgrade-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "socket")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "wrong endpoint", http.StatusForbidden)
	})}
	done := make(chan struct{})
	go func() { _ = server.Serve(listener); close(done) }()
	defer func() { _ = server.Close(); <-done }()
	if conn, err := dialSocket(ctx, path); err == nil || !strings.Contains(err.Error(), "403") {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatalf("dial = %v, want HTTP 403 upgrade rejection", err)
	}
}
