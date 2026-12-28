package ssrf

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// specialIPv4 are the IPv4 ranges that are not ordinary public addresses.
// Source: the IANA IPv4 Special-Purpose Address Registry, plus multicast.
var specialIPv4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // this host
	netip.MustParsePrefix("10.0.0.0/8"),      // private
	netip.MustParsePrefix("100.64.0.0/10"),   // carriers and VPNs
	netip.MustParsePrefix("127.0.0.0/8"),     // loopback
	netip.MustParsePrefix("169.254.0.0/16"),  // link-local, AWS metadata
	netip.MustParsePrefix("172.16.0.0/12"),   // private
	netip.MustParsePrefix("192.0.0.0/24"),    // protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("192.88.99.0/24"),  // old 6to4 relays
	netip.MustParsePrefix("192.168.0.0/16"),  // private
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarks
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("224.0.0.0/4"),     // multicast
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, broadcast
}

// publicIPv6 is the only range from which public IPv6 addresses are given out.
// Loopback, private, link-local, multicast and NAT64 are all outside it.
var publicIPv6 = netip.MustParsePrefix("2000::/3")

// specialIPv6 are the ranges inside publicIPv6 that are not ordinary public
// addresses. Source: the IANA IPv6 Special-Purpose Address Registry.
var specialIPv6 = []netip.Prefix{
	netip.MustParsePrefix("2001::/23"),     // protocol assignments, Teredo
	netip.MustParsePrefix("2001:db8::/32"), // documentation
	netip.MustParsePrefix("2002::/16"),     // 6to4, which can hide an IPv4 address
	netip.MustParsePrefix("3fff::/20"),     // documentation
}

// isPublic reports whether ip is an ordinary public address.
func isPublic(ip netip.Addr) bool {
	// ::ffff:127.0.0.1 is 127.0.0.1 written as IPv6.
	ip = ip.Unmap()
	if ip.Is4() {
		return !inAny(specialIPv4, ip)
	}
	return publicIPv6.Contains(ip) && !inAny(specialIPv6, ip)
}

func inAny(prefixes []netip.Prefix, ip netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// ParseAllowed reads the SSRF_ALLOWED_ADDRS setting: the addresses that may be
// reached although they are not public, as "IP:port" separated by commas.
// An empty setting allows none.
func ParseAllowed(setting string) ([]netip.AddrPort, error) {
	if strings.TrimSpace(setting) == "" {
		return nil, nil
	}
	var allowed []netip.AddrPort
	for entry := range strings.SplitSeq(setting, ",") {
		addr, err := parseAllowedEntry(strings.TrimSpace(entry))
		if err != nil {
			return nil, fmt.Errorf("allowed address %q: %w", entry, err)
		}
		allowed = append(allowed, addr)
	}
	return allowed, nil
}

func parseAllowedEntry(entry string) (netip.AddrPort, error) {
	addr, err := netip.ParseAddrPort(entry)
	if err != nil {
		return netip.AddrPort{}, errors.New("want IP:port, such as 127.0.0.5:8080")
	}
	if addr.Port() == 0 {
		return netip.AddrPort{}, errors.New("port 0 is not a real port")
	}
	return addr, nil
}
