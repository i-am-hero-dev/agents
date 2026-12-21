package claudecli

import (
	"fmt"
	"testing"
)

func TestPromptRefusal(t *testing.T) {
	for _, c := range []struct {
		line string
		want PromptRefusal
		ok   bool
	}{
		{`{"type":"system","subtype":"informational","prompt_submit_outcome":{"kind":"blocked_by_hook","prompt_kept":false,"reason":"no"}}`, PromptRefusal{Kind: BlockedByHook, Reason: "no"}, true},
		{`{"type":"system","subtype":"informational","prompt_submit_outcome":{"kind":"stopped_by_hook","prompt_kept":true,"reason":"halt"}}`, PromptRefusal{Kind: StoppedByHook, Reason: "halt", Kept: true}, true},
		{`{"type":"system","subtype":"informational","prompt_submit_outcome":{"kind":"something_new"}}`, PromptRefusal{}, false},
		{`{"type":"system","subtype":"informational","content":"hello"}`, PromptRefusal{}, false},
		{`{"type":"system","subtype":"init"}`, PromptRefusal{}, false},
	} {
		if got, ok := ParseStreamLine([]byte(c.line)).PromptRefusal(); got != c.want || ok != c.ok {
			t.Errorf("%s: %+v %v", c.line, got, ok)
		}
	}
	err := fmt.Errorf("wrapped: %w", &RefusedError{PromptRefusal: PromptRefusal{Kind: BlockedByHook, Reason: "no"}})
	if e, ok := IsRefusedError(err); !ok || e.Reason != "no" {
		t.Errorf("IsRefusedError(%v) = %v %v", err, e, ok)
	}
	if _, ok := IsRefusedError(fmt.Errorf("other")); ok {
		t.Error("another error is taken for a refusal")
	}
}
