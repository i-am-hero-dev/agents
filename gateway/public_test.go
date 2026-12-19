package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
)

func TestPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "93.184.216.34": true, "2606:4700:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "169.254.169.254": false,
		"100.64.0.1": false, "0.0.0.0": false, "198.18.0.1": false, "240.0.0.1": false, "255.255.255.255": false,
		"::1": false, "fe80::1": false, "fc00::1": false, "::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false,
		"64:ff9b::7f00:1": false, "2002:7f00:1::": false, "224.0.0.1": false,
	} {
		if got := publicIP(netip.MustParseAddr(ip)); got != want {
			t.Errorf("publicIP(%s) = %v, want %v", ip, got, want)
		}
	}
	// The third private IPv4 block, built from bytes so the table stays readable.
	if publicIP(netip.AddrFrom4([4]byte{192, 168, 0, 1})) {
		t.Error("a 192.168/16 address must not count as public")
	}
}

// A name the gateway was configured with can later resolve to an internal
// address (DNS rebinding). The check is on the address dialled, so a route
// whose host name resolves to loopback gets nowhere with PublicOnly on, and
// reaches the server with it off.
func TestRoutePublicOnlyRefusesAnInternalAddressAtDialTime(t *testing.T) {
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++ }))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	// "localhost" stands for a name that resolved to a public address when it
	// was checked and resolves to loopback when the gateway connects.
	upstream := "http://localhost:" + u.Port()

	for _, publicOnly := range []bool{true, false} {
		hits = 0
		g, err := New(Config{PublicOnly: publicOnly, Routes: []Route{{Name: "mcp", Upstream: upstream, Header: "x-k", Value: "v"}}})
		if err != nil {
			t.Fatal(err)
		}
		gw := httptest.NewServer(g)
		resp, err := http.Get(gw.URL + "/r/mcp/x")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		gw.Close()
		if publicOnly && (hits != 0 || resp.StatusCode != http.StatusBadGateway) {
			t.Errorf("PublicOnly: status %d, upstream hits %d; want 502 and no hit", resp.StatusCode, hits)
		}
		if !publicOnly && (hits != 1 || resp.StatusCode != http.StatusOK) {
			t.Errorf("default: status %d, upstream hits %d; want 200 and one hit", resp.StatusCode, hits)
		}
	}
}

// CONNECT tunnels are checked the same way.
func TestConnectPublicOnlyRefusesAnInternalAddress(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	defer up.Close()
	u, _ := url.Parse(up.URL)
	target := "localhost:" + u.Port()
	for _, publicOnly := range []bool{true, false} {
		g, err := New(Config{PublicOnly: publicOnly, Allow: []string{target}})
		if err != nil {
			t.Fatal(err)
		}
		gw := httptest.NewServer(g)
		code, c := connectVia(t, gw.Listener.Addr().String(), target)
		if c != nil {
			_ = c.Close()
		}
		gw.Close()
		if want := map[bool]int{true: http.StatusBadGateway, false: http.StatusOK}[publicOnly]; code != want {
			t.Errorf("PublicOnly=%v: CONNECT status %d, want %d", publicOnly, code, want)
		}
	}
}

// With an outbound proxy configured, a dial-time check would only see the
// proxy's address and let a private target through. PublicOnly therefore
// connects to the upstream directly: the private target is refused and the
// proxy is never asked; with PublicOnly off the same route does use the proxy.
func TestRoutePublicOnlyDoesNotGoThroughAnOutboundProxy(t *testing.T) {
	proxyHits := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { proxyHits++ }))
	defer proxy.Close()
	pu, _ := url.Parse(proxy.URL)
	old := routeProxyFunc
	routeProxyFunc = http.ProxyURL(pu)
	defer func() { routeProxyFunc = old }()

	// A private address that is not loopback, so the proxy would be used for it.
	const upstream = "http://10.255.255.1:80"
	for _, publicOnly := range []bool{true, false} {
		proxyHits = 0
		g, err := New(Config{PublicOnly: publicOnly, Routes: []Route{{Name: "mcp", Upstream: upstream, Header: "x-k", Value: "v"}}})
		if err != nil {
			t.Fatal(err)
		}
		gw := httptest.NewServer(g)
		resp, err := http.Get(gw.URL + "/r/mcp/x")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		gw.Close()
		if publicOnly && (proxyHits != 0 || resp.StatusCode != http.StatusBadGateway) {
			t.Errorf("PublicOnly: status %d, proxy hits %d; want 502 and the proxy untouched", resp.StatusCode, proxyHits)
		}
		if !publicOnly && proxyHits != 1 {
			t.Errorf("default: proxy hits %d; want 1 (the test must be able to tell the two apart)", proxyHits)
		}
	}
}
