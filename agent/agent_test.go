package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestErrorsMatchTheirSentinels(t *testing.T) {
	in := fmt.Errorf("wrapped: %w", &InputError{Part: 2, Reason: "too big"})
	if !errors.Is(in, ErrInvalidInput) || in.Error() != "wrapped: agent: message part 2 refused: too big" {
		t.Fatalf("input error = %q", in)
	}
	if s := (&InputError{Part: -1, Reason: "r"}).Error(); s != "agent: message refused: r" {
		t.Fatal(s)
	}
	un := fmt.Errorf("x: %w", &UnsupportedError{Transport: "docker", What: "resume"})
	if !errors.Is(un, ErrUnsupported) || errors.Is(un, ErrHeld) || un.Error() != "x: agent: transport docker cannot resume" {
		t.Fatalf("unsupported error = %q", un)
	}
}

func TestEventLogSeenAndTail(t *testing.T) {
	l := NewEventLog(0, 0)
	if l.Seen(EventAccepted) || l.Tail() != 0 {
		t.Fatal("empty log")
	}
	l.Append(Event{Kind: EventSent})
	l.Append(Event{Kind: EventAccepted})
	if !l.Seen(EventAccepted) || l.Seen(EventTurnEnd) || l.Tail() != 2 {
		t.Fatalf("seen/tail wrong, tail = %d", l.Tail())
	}
}

// Capabilities travel as JSON (a host may show them to a UI).
func TestCapabilitiesJSON(t *testing.T) {
	c := Capabilities{Resume: true, Images: true, SetModel: true}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var back Capabilities
	if err := json.Unmarshal(b, &back); err != nil || back != c {
		t.Fatalf("round trip %s -> %+v (%v)", b, back, err)
	}
}
