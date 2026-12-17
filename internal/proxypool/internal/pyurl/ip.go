package pyurl

import "net/netip"

// Python's ipaddress is_private network lists (CPython 3.12).
var privateNets = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/29", "192.0.0.170/31", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32",
	"::1/128", "::/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "2001::/23",
	"2001:db8::/32", "2001:10::/28", "fc00::/7", "fe80::/10",
)

// Exceptions inside 2001::/23 that are not private.
var privateExceptions = mustPrefixes(
	"192.0.0.9/32", "192.0.0.10/32",
	"2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28",
)

func mustPrefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// ParseIP parses like ipaddress.ip_address; ok=false on ValueError.
func ParseIP(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return a, true
}

// IsPrivate mirrors ipaddress.ip_address(x).is_private.
func IsPrivate(a netip.Addr) bool {
	a = a.WithZone("")
	if a.Is4In6() {
		// CPython 3.12: IPv4-mapped addresses use the IPv4 rules.
		return IsPrivate(a.Unmap())
	}
	for _, p := range privateExceptions {
		if p.Contains(a) {
			return false
		}
	}
	for _, p := range privateNets {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// IsLoopback / IsLinkLocal mirror the Python properties.
func IsLoopback(a netip.Addr) bool { return a.WithZone("").Unmap().IsLoopback() }
func IsLinkLocal(a netip.Addr) bool {
	return a.WithZone("").IsLinkLocalUnicast() || (a.Is4() && a.IsLinkLocalUnicast())
}

var reservedNets = mustPrefixes(
	"240.0.0.0/4",
	"::/8", "100::/8", "200::/7", "400::/6", "800::/5", "1000::/4", "4000::/3", "6000::/3",
	"8000::/3", "a000::/3", "c000::/3", "e000::/4", "f000::/5", "f800::/6", "fe00::/9",
)

// IsReserved mirrors ipaddress is_reserved.
func IsReserved(a netip.Addr) bool {
	a = a.WithZone("")
	if a.Is4In6() {
		a = a.Unmap()
	}
	for _, p := range reservedNets {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// IsMulticast mirrors ipaddress is_multicast.
func IsMulticast(a netip.Addr) bool { return a.WithZone("").IsMulticast() }
