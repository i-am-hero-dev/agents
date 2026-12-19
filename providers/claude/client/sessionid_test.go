package client

import (
	"context"
	"strings"
	"testing"
)

func TestNewSessionID(t *testing.T) {
	a, b := NewSessionID(), NewSessionID()
	if !uuidRe.MatchString(a) || a == b {
		t.Fatalf("ids %q %q", a, b)
	}
	if a[14] != '4' {
		t.Errorf("not version 4: %q", a)
	}
}

func TestSessionArgs(t *testing.T) {
	id := NewSessionID()
	cases := []struct {
		cfg  Config
		want []string
		not  []string
	}{
		{Config{SessionID: id}, []string{"--session-id " + id}, []string{"--resume", "--fork-session"}},
		{Config{Resume: id}, []string{"--resume " + id}, []string{"--session-id", "--fork-session"}},
		{Config{Resume: "old", ForkSession: true, SessionID: id}, []string{"--resume old --fork-session", "--session-id " + id}, nil},
		{Config{}, nil, []string{"--resume", "--session-id", "--fork-session"}},
	}
	for i, tc := range cases {
		line := " " + strings.Join(buildClientArgs(tc.cfg), " ") + " "
		for _, w := range tc.want {
			if !strings.Contains(line, " "+w+" ") {
				t.Errorf("case %d: %q missing in %q", i, w, line)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(line, n) {
				t.Errorf("case %d: %q present in %q", i, n, line)
			}
		}
	}
}

func TestSessionConfigRejected(t *testing.T) {
	id := NewSessionID()
	for _, cfg := range []Config{
		{SessionID: "not-a-uuid"},
		{ForkSession: true},
		{SessionID: id, Resume: id},
	} {
		if _, err := New(context.Background(), cfg); err == nil {
			t.Errorf("New(%+v) = nil error", cfg)
		}
	}
}
