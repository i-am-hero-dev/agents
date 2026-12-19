package runner

import (
	"slices"
	"testing"
)

func TestMinimalArgs(t *testing.T) {
	r := New(WithMinimal())
	args := r.buildArgs(Input{}, modeJSON)
	for _, want := range []string{"--bare", "--strict-mcp-config", "--exclude-dynamic-system-prompt-sections"} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %q in %q", want, args)
		}
	}
	if !r.Effective(Input{}).Minimal {
		t.Error("Effective.Minimal = false")
	}
}

func TestMinimalWithLockdownOneStrictFlag(t *testing.T) {
	args := New(WithMinimal(), WithToolLockdown("srv")).buildArgs(Input{}, modeStream)
	n := 0
	for _, a := range args {
		if a == "--strict-mcp-config" {
			n++
		}
	}
	if n != 1 || !slices.Contains(args, "--bare") {
		t.Fatalf("args = %q", args)
	}
}

func TestNotMinimalByDefault(t *testing.T) {
	r := New()
	if args := r.buildArgs(Input{}, modeJSON); slices.Contains(args, "--bare") || slices.Contains(args, "--exclude-dynamic-system-prompt-sections") {
		t.Fatalf("default args carry minimal flags: %q", args)
	}
	if r.Effective(Input{}).Minimal {
		t.Error("Effective.Minimal = true by default")
	}
}
