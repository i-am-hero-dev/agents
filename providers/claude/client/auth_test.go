package client

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/i-am-hero-dev/agents/providers/claude/claudecli"
)

func TestQueryStopsOnAuthRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake binary uses /bin/sh")
	}
	bin := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
read -r line
printf '%s\n' '{"type":"system","subtype":"api_retry","attempt":1,"error_status":401,"session_id":"s1"}'
sleep 20
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := New(ctx, Config{Binary: bin})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	_, err = c.Query(ctx, "hi", nil)
	if time.Since(start) > 10*time.Second {
		t.Fatal("waited out the retries")
	}
	ae, ok := claudecli.IsAuthError(err)
	if !ok || ae.Status != 401 || ae.SessionID != "s1" {
		t.Fatalf("err = %v", err)
	}
}
