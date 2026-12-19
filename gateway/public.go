package gateway

import (
	"fmt"
	"net"
	"net/netip"
	"syscall"
)

// refusedRanges are addresses that are not on the public internet, beyond what
// netip already calls private, loopback, link-local or multicast: CGNAT,
// benchmarking, reserved, documentation, NAT64 and 6to4 space.
var refusedRanges = parsePrefixes(
	"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
	"64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001:db8::/32", "2002::/16",
)

func parsePrefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// publicIP says whether ip is a routable public address.
func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range refusedRanges {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// publicControl is a net.Dialer Control: it runs after the name is resolved,
// on the address about to be connected to, so a name that resolved to a public
// address when it was configured but to a private one now (DNS rebinding)
// is refused at connect time. Used when Config.PublicOnly is set.
func publicControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("gateway: bad dial address %q: %w", address, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !publicIP(ip) {
		return fmt.Errorf("gateway: %s is not a public address", host)
	}
	return nil
}
