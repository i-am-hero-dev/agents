package gateway

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"time"
)

type lookupIP func(context.Context, string, string) ([]netip.Addr, error)

type dialFunc func(context.Context, string, string) (net.Conn, error)

// pinnedDial changes only this proxy's connection destination. The URL retains
// its hostname for Host, TLS SNI and certificate verification.
func pinnedDial(up *url.URL, timeout time.Duration, lookup lookupIP) (dialFunc, error) {
	target, err := pinTarget(up, timeout, lookup)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: timeout}
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp", target)
	}, nil
}

func pinTarget(up *url.URL, timeout time.Duration, lookup lookupIP) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ips, err := lookup(ctx, "ip", up.Hostname())
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", errors.New("no upstream address")
	}
	ip := ips[0].Unmap()
	if ip.Zone() != "" || !(publicIP(ip) || ip.IsPrivate() || ip.IsLoopback()) {
		return "", errors.New("invalid upstream address")
	}
	port := up.Port()
	if port == "" {
		port = "443"
		if up.Scheme == "http" {
			port = "80"
		}
	}
	return net.JoinHostPort(ip.String(), port), nil
}
