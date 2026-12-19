package gateway

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMatcher(t *testing.T) {
	m, err := newMatcher([]string{"api.anthropic.com", "mcp.local:8080", "*.iamhero.dev", "10.0.0.1:22", "[::1]:9"})
	if err != nil {
		t.Fatal(err)
	}
	allow := []string{"api.anthropic.com:443", "API.Anthropic.com.:443", "api.anthropic.com", "mcp.local:8080",
		"x.iamhero.dev:443", "a.b.iamhero.dev", "10.0.0.1:22", "[::1]:9"}
	deny := []string{"api.anthropic.com:80", "mcp.local", "iamhero.dev:443", "eviliamhero.dev",
		"iamhero.dev.evil.net", "x.iamhero.dev:8443", "10.0.0.1", "evil.com", "", "a..iamhero.dev",
		"x.iamhero.dev\x00.evil.com", "user@api.anthropic.com", "api.anthropic.com:0443", "api.anthropic.com/x:443",
		"-x.iamhero.dev", "x_y.iamhero.dev"}
	for _, a := range allow {
		if _, ok := m.match(a); !ok {
			t.Errorf("want allowed: %q", a)
		}
	}
	for _, d := range deny {
		if _, ok := m.match(d); ok {
			t.Errorf("want denied: %q", d)
		}
	}
}

func TestNewRejects(t *testing.T) {
	cases := []Config{
		{Allow: []string{"a.com:x"}},
		{Allow: []string{"bad host"}},
		{Allow: []string{"a:b:c"}},
		{Routes: []Route{{Name: "Bad", Upstream: "https://a", Header: "h", Value: "v"}}},
		{Routes: []Route{{Name: "a", Upstream: "ftp://a", Header: "h", Value: "v"}}},
		{Routes: []Route{{Name: "a", Upstream: "https://a", Header: "", Value: "v"}}},
		{Routes: []Route{{Name: "a", Upstream: "https://a", Header: "h", Value: "v"}, {Name: "a", Upstream: "https://b", Header: "h", Value: "v"}}},
	}
	for i, c := range cases {
		if _, err := New(c); !errors.Is(err, ErrConfig) {
			t.Errorf("case %d: want ErrConfig, got %v", i, err)
		}
	}
}

// connectVia opens a CONNECT tunnel to target through the gateway at gw and
// returns the status code and, on 200, the tunnel.
func connectVia(t *testing.T, gw, target string) (int, net.Conn) {
	t.Helper()
	c, err := net.Dial("tcp", gw)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = c.Close()
		return resp.StatusCode, nil
	}
	return resp.StatusCode, c
}

func TestConnectAllowedAndDenied(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "upstream-ok") }))
	defer up.Close()
	upAddr := strings.TrimPrefix(up.URL, "http://")

	g, err := New(Config{Allow: []string{upAddr}})
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(g)
	defer gw.Close()
	gwAddr := strings.TrimPrefix(gw.URL, "http://")

	code, conn := connectVia(t, gwAddr, upAddr)
	if code != 200 {
		t.Fatalf("allowed CONNECT = %d", code)
	}
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	body, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(body), "upstream-ok") {
		t.Fatalf("tunnel body = %q", body)
	}

	if code, _ := connectVia(t, gwAddr, "127.0.0.1:1"); code != http.StatusForbidden {
		t.Fatalf("denied CONNECT = %d, want 403", code)
	}

	// A plain forward-proxy GET (absolute URL) is not egress: refused.
	proxied := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return url.Parse(gw.URL) }}}
	resp, err := proxied.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("plain proxy GET = %d, want 403", resp.StatusCode)
	}
}

func TestConnectUpstreamDown(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	_ = l.Close()
	g, _ := New(Config{Allow: []string{addr}})
	gw := httptest.NewServer(g)
	defer gw.Close()
	if code, _ := connectVia(t, strings.TrimPrefix(gw.URL, "http://"), addr); code != http.StatusBadGateway {
		t.Fatalf("down upstream = %d, want 502", code)
	}
}

func TestRouteInjectsSecret(t *testing.T) {
	var got http.Header
	var path string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, path = r.Header.Clone(), r.URL.RequestURI()
		_, _ = io.WriteString(w, "ok")
	}))
	defer up.Close()

	g, err := New(Config{Routes: []Route{{Name: "anthropic", Upstream: up.URL + "/base", Header: "x-api-key", Value: "sk-real"}}})
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(g)
	defer gw.Close()

	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/r/anthropic/v1/messages?beta=true", strings.NewReader("{}"))
	req.Header.Set("x-api-key", "placeholder-from-sandbox")
	req.Header.Set("Authorization", "Bearer stolen")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("route status %d", resp.StatusCode)
	}
	if got.Get("X-Api-Key") != "sk-real" || got.Get("Authorization") != "" {
		t.Errorf("upstream headers: key=%q auth=%q", got.Get("X-Api-Key"), got.Get("Authorization"))
	}
	if path != "/base/v1/messages?beta=true" {
		t.Errorf("upstream path %q", path)
	}

	for _, p := range []string{"/r/unknown/x", "/", "/r/"} {
		resp, err := http.Get(gw.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", p, resp.StatusCode)
		}
	}
}

func TestSingleJoin(t *testing.T) {
	for _, c := range [][3]string{{"", "", "/"}, {"", "/a", "/a"}, {"/b", "", "/b"}, {"/b/", "/a", "/b/a"}} {
		if got := singleJoin(c[0], c[1]); got != c[2] {
			t.Errorf("singleJoin(%q,%q)=%q want %q", c[0], c[1], got, c[2])
		}
	}
}

func FuzzMatcher(f *testing.F) {
	m, _ := newMatcher([]string{"*.example.com", "api.anthropic.com"})
	for _, s := range []string{"a.example.com", "example.com", "evilexample.com:443", "api.anthropic.com:443", "x.example.com.evil:443"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		hp, ok := m.match(s)
		if !ok {
			return
		}
		host, port, err := net.SplitHostPort(hp)
		if err != nil || port != "443" {
			t.Fatalf("allowed %q -> %q", s, hp)
		}
		if host != "api.anthropic.com" && !strings.HasSuffix(host, ".example.com") {
			t.Fatalf("allowed %q -> host %q outside the list", s, host)
		}
		if strings.ContainsAny(host, "\x00 /@") {
			t.Fatalf("allowed odd host %q", host)
		}
	})
}
