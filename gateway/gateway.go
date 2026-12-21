// Package gateway is the one way out of a sandbox's network. A sandbox sits
// on a network with no route to the outside; the gateway sits on that network
// and on a normal one, and it lets through only two kinds of traffic:
//
//   - Egress: HTTP CONNECT tunnels to host:port pairs on an allow-list.
//     Everything else gets 403. Filtering by name works where IP allow-lists
//     do not (many hosts share CDN addresses).
//   - Routes: plain-HTTP reverse proxies, e.g. http://gw:8080/r/anthropic/…
//     → https://api.anthropic.com/…, that add a secret header on the way out.
//     The agent is pointed at the route (ANTHROPIC_BASE_URL, an MCP url) and
//     the real key never enters the sandbox: not in env, not on disk.
//
// It is a port of iamhero's cmd/egress-proxy plus secret injection, the
// same idea as an sbx proxy that substitutes GitHub tokens.
package gateway

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

// RoutePrefix is the path prefix of every route: /r/<name>/<rest>.
const RoutePrefix = "/r/"

// Route forwards /r/<Name>/<rest> to Upstream/<rest>, setting Header to
// Value (any copy the client sent is dropped first).
type Route struct {
	// PinUpstream resolves this trusted route once at startup and dials
	// that IP directly, even for a private endpoint under PublicOnly.
	// Never enable this for an upstream supplied by the sandbox.
	PinUpstream bool   `json:"pinUpstream,omitempty"`
	Name        string // [a-z0-9-]+, e.g. "anthropic"
	Upstream    string // https URL, e.g. "https://api.anthropic.com"
	Header      string // e.g. "x-api-key" or "Authorization"
	Value       string // the secret, e.g. "sk-ant-…" or "Bearer …"
}

// Config is what a gateway lets through.
type Config struct {
	// Allow is the egress allow-list: "host", "host:port" or "*.domain[:port]".
	// A missing port means 443. "*.domain" matches subdomains only, never
	// "domain" itself; list both if you need both.
	Allow  []string
	Routes []Route
	Logger *slog.Logger // default slog.Default()

	// DialTimeout bounds each upstream connect (default 10s).
	DialTimeout time.Duration

	// PublicOnly checks the resolved address at connect time for all
	// CONNECT tunnels and routes without PinUpstream. Private, loopback,
	// link-local and reserved addresses are refused. Pinned routes use
	// their startup address. All routes bypass environment proxies in
	// this mode. TCP forwards are unaffected. Off by default.
	PublicOnly bool
}

// Gateway is an http.Handler serving both roles on one listener.
type Gateway struct {
	allow  matcher
	routes map[string]*httputil.ReverseProxy
	log    *slog.Logger
	dial   time.Duration
	// dialer connects to upstreams (CONNECT and routes), with the public-only
	// check as its Control when Config.PublicOnly is set.
	dialer *net.Dialer
}

// ErrConfig wraps every configuration error from New.
var ErrConfig = errors.New("gateway config")

// New validates cfg and builds a Gateway.
func New(cfg Config) (*Gateway, error) {
	return newGateway(cfg, net.DefaultResolver.LookupNetIP)
}

func newGateway(cfg Config, lookup lookupIP) (*Gateway, error) {
	m, err := newMatcher(cfg.Allow)
	if err != nil {
		return nil, err
	}
	g := &Gateway{allow: m, routes: map[string]*httputil.ReverseProxy{}, log: cfg.Logger, dial: cfg.DialTimeout}
	if g.log == nil {
		g.log = slog.Default()
	}
	if g.dial <= 0 {
		g.dial = 10 * time.Second
	}
	g.dialer = &net.Dialer{Timeout: g.dial}
	if cfg.PublicOnly {
		g.dialer.Control = publicControl
	}
	for _, r := range cfg.Routes {
		if !routeName(r.Name) {
			return nil, fmt.Errorf("%w: route name %q", ErrConfig, r.Name)
		}
		if _, dup := g.routes[r.Name]; dup {
			return nil, fmt.Errorf("%w: route %q twice", ErrConfig, r.Name)
		}
		up, err := url.Parse(r.Upstream)
		if err != nil || up.Host == "" || (up.Scheme != "https" && up.Scheme != "http") {
			return nil, fmt.Errorf("%w: route %q upstream %q", ErrConfig, r.Name, r.Upstream)
		}
		if r.Header == "" || r.Value == "" {
			return nil, fmt.Errorf("%w: route %q needs a header and a value", ErrConfig, r.Name)
		}
		dial := g.dialer.DialContext
		if r.PinUpstream {
			dial, err = pinnedDial(up, g.dial, lookup)
			if err != nil {
				return nil, fmt.Errorf("%w: pin route %q: %w", ErrConfig, r.Name, err)
			}
		}
		g.routes[r.Name] = newRouteProxy(r, up, dial, cfg.PublicOnly || r.PinUpstream)
	}
	return g, nil
}

func routeName(s string) bool {
	if s == "" || len(s) > 40 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// routeProxyFunc picks the outbound HTTP proxy of a route upstream. A variable
// so a test can force one without depending on the process environment, which
// net/http reads only once.
var routeProxyFunc = http.ProxyFromEnvironment

func newRouteProxy(r Route, up *url.URL, dial dialFunc, publicOnly bool) *httputil.ReverseProxy {
	proxy := routeProxyFunc
	if publicOnly {
		// Through a proxy the dialer connects to the proxy, so its address check
		// would see the proxy and never the target: a private target would pass.
		// With PublicOnly the route connects straight to the upstream instead,
		// where the check runs on the target's address. CONNECT tunnels never
		// use a proxy.
		proxy = nil
	}
	header := http.CanonicalHeaderKey(r.Header)
	prefix := RoutePrefix + r.Name
	return &httputil.ReverseProxy{
		// Flush every write: model streams and MCP (streamable HTTP / SSE)
		// replies must reach the agent as they come, not when a buffer fills.
		FlushInterval: -1,
		// Each route owns its transport and connection pool.
		Transport: &http.Transport{
			Proxy:                 proxy,
			DialContext:           dial,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 0, // model streams can be silent for long
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			rest := strings.TrimPrefix(pr.In.URL.Path, prefix)
			pr.SetURL(up) // scheme/host of upstream, path joined below
			pr.Out.URL.Path = singleJoin(up.Path, rest)
			pr.Out.URL.RawPath = ""
			pr.Out.Host = up.Host
			// Never let a client-supplied credential through, under any of
			// the usual names, then set ours.
			for _, h := range []string{header, "Authorization", "X-Api-Key", "Proxy-Authorization"} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Set(header, r.Value)
		},
	}
}

func singleJoin(a, b string) string {
	switch {
	case a == "":
		if b == "" {
			return "/"
		}
		return b
	case b == "" || b == "/":
		// "/r/name/" means the upstream URL itself, not upstream+"/":
		// "https://host/mcp" must stay "/mcp", which servers route apart
		// from "/mcp/".
		return a
	}
	return strings.TrimSuffix(a, "/") + "/" + strings.TrimPrefix(b, "/")
}

// ServeHTTP serves CONNECT egress and /r/<name>/ routes; everything else 403.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		g.connect(w, r)
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, RoutePrefix); ok && r.URL.Host == "" {
		name, _, _ := strings.Cut(rest, "/")
		if p := g.routes[name]; p != nil {
			p.ServeHTTP(w, r)
			return
		}
	}
	g.log.Warn("gateway denied", "method", r.Method, "host", r.Host, "path", r.URL.Path)
	http.Error(w, "not allowed", http.StatusForbidden)
}

func (g *Gateway) connect(w http.ResponseWriter, r *http.Request) {
	target, ok := g.allow.match(r.Host)
	if !ok {
		g.log.Warn("egress denied", "target", r.Host)
		http.Error(w, "egress not allowed", http.StatusForbidden)
		return
	}
	up, err := g.dialer.Dial("tcp", target) //nolint:gosec // target passed the allow-list
	if err != nil {
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = up.Close()
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		_ = up.Close()
		return
	}
	var once sync.Once
	closeBoth := func() { _ = client.Close(); _ = up.Close() }
	go func() { _, _ = io.Copy(up, buf); once.Do(closeBoth) }()
	_, _ = io.Copy(client, up)
	once.Do(closeBoth)
}
