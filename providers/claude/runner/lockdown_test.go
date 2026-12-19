package runner

import (
	"slices"
	"testing"
)

func TestToolLockdownArgs(t *testing.T) {
	r := New(WithToolLockdown("iamhero", "files"))
	args := r.buildArgs(Input{}, modeStream)
	i := slices.Index(args, "--tools")
	if i < 0 || i+1 >= len(args) || args[i+1] != "" {
		t.Fatalf("want --tools \"\" in %q", args)
	}
	for _, want := range []string{"--strict-mcp-config", "mcp__iamhero__*", "mcp__files__*"} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %q in %q", want, args)
		}
	}
	if got := r.Effective(Input{}).Lockdown; !slices.Equal(got, []string{"iamhero", "files"}) {
		t.Errorf("describe lockdown = %q", got)
	}
}

func TestToolLockdownNoServers(t *testing.T) {
	args := New(WithToolLockdown()).buildArgs(Input{}, modeStream)
	if !slices.Contains(args, "--strict-mcp-config") || slices.Contains(args, flagAllowedTools) {
		t.Fatalf("no-server lockdown args = %q", args)
	}
}

func TestNoLockdownByDefault(t *testing.T) {
	args := New().buildArgs(Input{}, modeStream)
	if slices.Contains(args, "--tools") || slices.Contains(args, "--strict-mcp-config") {
		t.Fatalf("default args carry lockdown: %q", args)
	}
}
