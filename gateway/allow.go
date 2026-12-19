package gateway

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// matcher is the egress allow-list. Matching is on the parsed, lowercased
// host name and an exact port; a wildcard is an anchored suffix with a dot
// boundary, so "*.example.com" never matches "evilexample.com" or
// "example.com.evil.net".
type matcher struct {
	exact    map[string]bool // "host:port"
	suffixes []string        // ".domain:port"
}

func newMatcher(entries []string) (matcher, error) {
	m := matcher{exact: map[string]bool{}}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		wild := strings.HasPrefix(e, "*.")
		host, port, err := splitTarget(strings.TrimPrefix(e, "*."))
		if err != nil {
			return matcher{}, fmt.Errorf("%w: allow entry %q: %v", ErrConfig, e, err)
		}
		if wild {
			m.suffixes = append(m.suffixes, "."+host+":"+port)
		} else {
			m.exact[net.JoinHostPort(host, port)] = true
		}
	}
	return m, nil
}

// match reports whether a CONNECT authority is allowed and returns the
// canonical host:port to dial.
func (m matcher) match(authority string) (string, bool) {
	host, port, err := splitTarget(authority)
	if err != nil {
		return "", false
	}
	hp := net.JoinHostPort(host, port)
	if m.exact[hp] {
		return hp, true
	}
	for _, s := range m.suffixes {
		if strings.HasSuffix(hp, s) && len(hp) > len(s) {
			return hp, true
		}
	}
	return "", false
}

// splitTarget parses "host[:port]" into a lowercase host without a trailing
// dot and a numeric port (default 443). It refuses anything that is not a
// plain DNS name or IP: no userinfo, paths, spaces, NULs or empty labels.
func splitTarget(s string) (host, port string, err error) {
	if s == "" {
		return "", "", fmt.Errorf("empty")
	}
	host, port = s, "443"
	if h, p, e := net.SplitHostPort(s); e == nil {
		host, port = h, p
	} else if strings.Contains(s, ":") && !strings.HasPrefix(s, "[") {
		return "", "", fmt.Errorf("bad host:port")
	}
	n, e := strconv.Atoi(port)
	if e != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", "", fmt.Errorf("bad port %q", port)
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return ip.String(), port, nil
	}
	if host == "" || len(host) > 253 {
		return "", "", fmt.Errorf("bad host")
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", "", fmt.Errorf("bad host %q", host)
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", "", fmt.Errorf("bad host %q", host)
			}
		}
	}
	return host, port, nil
}
