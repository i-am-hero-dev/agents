package claudecli

import (
	"encoding/json"
	"errors"
	"fmt"
)

// AuthFailure reports whether this is a system/api_retry event for a 401:
// the CLI retries it like any API error (10 attempts with backoff, minutes in
// total), but a rejected key does not get better. The status is returned so
// the caller can stop the run at once with an AuthError. A 403 is left to the
// CLI's retries: a proxy or WAF can return one transiently.
func (e *StreamEvent) AuthFailure() (status int, ok bool) {
	if e.Type != "system" || e.Subtype != "api_retry" {
		return 0, false
	}
	var r struct {
		Status int `json:"error_status"`
	}
	if json.Unmarshal(e.Raw, &r) != nil || r.Status != 401 {
		return 0, false
	}
	return r.Status, true
}

// AuthStatus reads an api_error_status value (number or string, as the CLI
// emits it in result objects) and reports whether it is a 401 or 403.
func AuthStatus(v json.RawMessage) (status int, ok bool) {
	var n int
	if json.Unmarshal(v, &n) != nil {
		var s string
		if json.Unmarshal(v, &s) != nil || json.Unmarshal([]byte(s), &n) != nil {
			return 0, false
		}
	}
	return n, n == 401 || n == 403
}

// ResultAuthFailure reports whether this is a result event whose
// api_error_status is 401 or 403.
func (e *StreamEvent) ResultAuthFailure() (status int, ok bool) {
	if !e.IsResult() {
		return 0, false
	}
	var r struct {
		Status json.RawMessage `json:"api_error_status"`
	}
	if json.Unmarshal(e.Raw, &r) != nil {
		return 0, false
	}
	return AuthStatus(r.Status)
}

// AuthError is returned when the API rejected the credentials (401/403) and
// the run was stopped instead of waiting out the CLI's retries. Not retryable.
type AuthError struct {
	Status    int
	SessionID string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("claude cli: API rejected the credentials (HTTP %d); check the key or the gateway route", e.Status)
}

// IsAuthError reports whether err is (or wraps) an AuthError, and returns it.
func IsAuthError(err error) (*AuthError, bool) {
	var e *AuthError
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
