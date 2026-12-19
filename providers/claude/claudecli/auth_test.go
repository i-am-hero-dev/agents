package claudecli

import (
	"fmt"
	"testing"
)

func TestAuthFailure(t *testing.T) {
	for _, c := range []struct {
		line   string
		status int
		ok     bool
	}{
		{`{"type":"system","subtype":"api_retry","attempt":1,"error_status":401,"error":"authentication_failed"}`, 401, true},
		{`{"type":"system","subtype":"api_retry","error_status":403}`, 0, false},
		{`{"type":"system","subtype":"api_retry","error_status":529}`, 0, false},
		{`{"type":"system","subtype":"api_retry","error_status":"401"}`, 0, false},
		{`{"type":"system","subtype":"init","error_status":401}`, 0, false},
		{`{"type":"result","subtype":"api_retry","error_status":401}`, 0, false},
	} {
		st, ok := ParseStreamLine([]byte(c.line)).AuthFailure()
		if st != c.status || ok != c.ok {
			t.Errorf("%s: got %d %v", c.line, st, ok)
		}
	}
}

func TestAuthError(t *testing.T) {
	err := fmt.Errorf("wrap: %w", &AuthError{Status: 401, SessionID: "s"})
	e, ok := IsAuthError(err)
	if !ok || e.Status != 401 || e.Error() == "" {
		t.Fatalf("%v %v", e, ok)
	}
	if _, ok := IsAuthError(fmt.Errorf("other")); ok {
		t.Fatal("false positive")
	}
}

func TestAuthStatus(t *testing.T) {
	for in, want := range map[string]bool{`401`: true, `"403"`: true, `429`: false, `"x"`: false, `null`: false, ``: false} {
		if _, ok := AuthStatus([]byte(in)); ok != want {
			t.Errorf("%q: %v", in, ok)
		}
	}
	ev := ParseStreamLine([]byte(`{"type":"result","is_error":true,"api_error_status":401}`))
	if st, ok := ev.ResultAuthFailure(); !ok || st != 401 {
		t.Fatal(st, ok)
	}
	for _, l := range []string{`{"type":"assistant","api_error_status":401}`, `{"type":"result","api_error_status":500}`} {
		if _, ok := ParseStreamLine([]byte(l)).ResultAuthFailure(); ok {
			t.Error(l)
		}
	}
}

func FuzzAuthStatus(f *testing.F) {
	for _, s := range []string{`401`, `"403"`, `"401x"`, `4.01e2`, `null`, `""`, `"\"401\""`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		st, ok := AuthStatus([]byte(raw))
		if ok && st != 401 && st != 403 {
			t.Fatalf("%q: ok with status %d", raw, st)
		}
		ev := ParseStreamLine([]byte(`{"type":"result","api_error_status":` + raw + `}`))
		if ev != nil {
			if st, ok := ev.ResultAuthFailure(); ok && st != 401 && st != 403 {
				t.Fatalf("result %q: %d", raw, st)
			}
		}
	})
}
