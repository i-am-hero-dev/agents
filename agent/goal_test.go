package agent

import (
	"errors"
	"strings"
	"testing"
)

func TestGoalStateSet(t *testing.T) {
	var s GoalState
	for _, c := range []struct {
		name string
		g    Goal
		err  error
	}{
		{"no version", Goal{Text: "a"}, ErrInvalidGoal},
		{"too long", Goal{Version: 1, Text: strings.Repeat("a", MaxGoalBytes+1)}, ErrInvalidGoal},
		{"NUL", Goal{Version: 1, Text: "a\x00b"}, ErrInvalidGoal},
		{"first", Goal{Version: 2, Text: "a"}, nil},
		{"retry", Goal{Version: 2, Text: "a"}, nil},
		{"same version, other text", Goal{Version: 2, Text: "b"}, ErrInvalidGoal},
		{"older", Goal{Version: 1, Text: "a"}, ErrStaleGoal},
		{"withdrawn", Goal{Version: 5}, nil},
	} {
		before := s
		if err := s.Set(c.g); !errors.Is(err, c.err) {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.err != nil && s != before {
			t.Fatalf("%s: a refused goal changed the state", c.name)
		}
	}
	if !s.Pending() {
		t.Fatal("version 5 is not applied, yet not pending")
	}
	s.Applied.Version = 5
	if s.Pending() {
		t.Fatal("pending although applied")
	}
}
