package transport

import (
	"errors"
	"strings"
	"testing"
)

func FuzzProjectSlug(f *testing.F) {
	for _, s := range []string{"/Volumes/A/x", "/a/b_c.d", "/ü/日本", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		s := ProjectSlug(p)
		for _, c := range s {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				t.Fatalf("%q -> %q has %q", p, s, c)
			}
		}
		if strings.Count(s, "")-1 != strings.Count(p, "")-1 {
			t.Fatalf("%q -> %q: rune count changed", p, s)
		}
	})
}

func FuzzRedact(f *testing.F) {
	f.Add("sbx failed: token abc123 rejected", "abc123")
	f.Add("x", "")
	f.Fuzz(func(t *testing.T, msg, secret string) {
		err := redact(errors.New(msg), secret)
		// A secret made of the marker's own characters ("a", "ed]") trivially
		// "appears" in "[redacted]": not a leak.
		if secret == "" || strings.ContainsAny(secret, "[]") || strings.Contains("[redacted]", secret) {
			return
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("secret %q survives in %q", secret, err.Error())
		}
	})
}

func FuzzPolicyAllows(f *testing.F) {
	for _, s := range []string{`{"allowed":true}`, `{"decision":"allow"}`, `[]`, `{`, `{"allowed":"yes"}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, out string) {
		ok, err := policyAllows(out)
		if err != nil && ok {
			t.Fatalf("%q: allowed with an error", out)
		}
	})
}
