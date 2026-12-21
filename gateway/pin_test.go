package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestPinUpstreamIsRouteLocal(t *testing.T) {
	var calls, hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Host != "model.test:"+r.URL.Query().Get("port") || r.Header.Get("X-Key") != "fixture" {
			t.Errorf("unexpected upstream request to %s", r.Host)
		}
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	target := "localhost:" + u.Port()
	cfg := Config{PublicOnly: true, Allow: []string{target}, Routes: []Route{
		{Name: "anthropic", Upstream: "http://model.test:" + u.Port(), Header: "X-Key", Value: "fixture", PinUpstream: true},
		{Name: "mcp", Upstream: up.URL, Header: "X-Key", Value: "fixture"},
	}}
	g, err := newGateway(cfg, func(ctx context.Context, network, name string) ([]netip.Addr, error) {
		if name != "model.test" {
			return nil, errors.New("unexpected host")
		}
		if calls.Add(1) > 1 {
			return []netip.Addr{netip.MustParseAddr("127.0.0.2")}, nil
		}
		return []netip.Addr{netip.MustParseAddr(u.Hostname())}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("expected resolution at startup")
	}
	gw := httptest.NewServer(g)
	defer gw.Close()
	for _, route := range []string{"anthropic", "mcp", "anthropic"} {
		resp, err := http.Get(gw.URL + "/r/" + route + "/x?port=" + u.Port())
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		want := http.StatusNoContent
		if route == "mcp" {
			want = http.StatusBadGateway
		}
		if resp.StatusCode != want {
			t.Errorf("%s status %d, want %d", route, resp.StatusCode, want)
		}
	}
	code, c := connectVia(t, gw.Listener.Addr().String(), target)
	if c != nil {
		_ = c.Close()
	}
	if code != http.StatusBadGateway || hits.Load() != 2 || calls.Load() != 1 {
		t.Fatalf("CONNECT %d, upstream hits %d, DNS lookups %d", code, hits.Load(), calls.Load())
	}
}

func TestPinPrivateTarget(t *testing.T) {
	for raw, want := range map[string]string{"https://10.0.0.1": "10.0.0.1:443", "http://[fd00::1]": "[fd00::1]:80"} {
		up, _ := url.Parse(raw)
		got, err := pinTarget(up, time.Second, net.DefaultResolver.LookupNetIP)
		if err != nil || got != want {
			t.Errorf("target %q, %v, want %q", got, err, want)
		}
	}
}

func TestPinFailsClosed(t *testing.T) {
	for _, ip := range []string{"", "169.254.169.254", "0.0.0.0"} {
		cfg := Config{PublicOnly: true, Routes: []Route{{Name: "model", Upstream: "https://model.test", Header: "X-Key", Value: "fixture", PinUpstream: true}}}
		_, err := newGateway(cfg, func(context.Context, string, string) ([]netip.Addr, error) {
			if ip == "" {
				return nil, errors.New("lookup failed")
			}
			return []netip.Addr{netip.MustParseAddr(ip)}, nil
		})
		if !errors.Is(err, ErrConfig) {
			t.Errorf("address %q: %v", ip, err)
		}
	}
}
