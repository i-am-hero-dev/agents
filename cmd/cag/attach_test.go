package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/i-am-hero-dev/agents/providers/claude/client"
)

func TestAttachHoldsLockWhileClaudeRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake binary uses /bin/sh")
	}
	t.Setenv("HOME", t.TempDir())
	work := t.TempDir()
	id := client.NewSessionID()
	lockDir, err := client.ProjectDir(work)
	if err != nil {
		t.Fatal(err)
	}
	// The fake claude reports its args and the lock holder, then exits 3.
	bin := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\necho \"args: $*\"\necho \"holder: $(cat " + client.LockPath(lockDir, id) + ")\"\nexit 3\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := attachRun([]string{"-dir", work, "-claude", bin, id, "--model", "haiku"}, strings.NewReader(""), &out, &out)
	if err != nil || code != 3 {
		t.Fatalf("code %d, err %v, out %s", code, err, out.String())
	}
	if !strings.Contains(out.String(), "args: --resume "+id+" --model haiku") || !strings.Contains(out.String(), "holder: cag attach pid") {
		t.Fatalf("out = %s", out.String())
	}
	// The lock is free again.
	l, err := client.LockSession(lockDir, id, "host")
	if err != nil {
		t.Fatal(err)
	}
	// And attach refuses while someone else holds it.
	_, err = attachRun([]string{"-dir", work, "-claude", bin, id}, strings.NewReader(""), &out, &out)
	if !errors.Is(err, client.ErrHeldElsewhere) {
		t.Fatalf("attach while held = %v", err)
	}
	_ = l.Unlock()
}

func TestAttachUsage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var out bytes.Buffer
	if _, err := attachRun(nil, nil, &out, &out); !errors.As(err, new(usageError)) {
		t.Fatalf("err = %v", err)
	}
	if _, err := attachRun([]string{"-nope"}, nil, &out, &out); err == nil {
		t.Fatal("bad flag accepted")
	}
	code, err := attachRun([]string{"-dir", t.TempDir(), "-claude", "/nonexistent/claude", client.NewSessionID()}, nil, &out, &out)
	if err == nil || code != 0 {
		t.Fatalf("missing binary: %d %v", code, err)
	}
}
