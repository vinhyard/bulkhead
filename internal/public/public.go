// Package public tells addresses on the public internet from all others.
//
// A guest may be allowed a website by name, and whoever owns the name decides
// what it points to: also the Mac, or a router beside it. So Bulkhead goes by
// the address.
package public

import (
	"net"
	"net/netip"
	"slices"
)

// special are the ranges inside whole that are not on the public internet, from
// IANA's two special-purpose registries. Some reach other addresses in disguise:
// 2002::/16 and 2001::/32 hold an IPv4 address.
var (
	whole = prefixes("0.0.0.0/0", "2000::/3")

	special = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20")
)

func prefixes(texts ...string) (all []netip.Prefix) {
	for _, text := range texts {
		all = append(all, netip.MustParsePrefix(text))
	}
	return all
}

// Ranges returns the public internet without this computer's own networks: a
// Mac's IPv6 address is a public one.
func Ranges() ([]netip.Prefix, error) {
	own, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	holes := slices.Clone(special)
	for _, address := range own {
		if network, err := netip.ParsePrefix(address.String()); err == nil {
			holes = append(holes, network.Masked())
		}
	}
	return without(holes), nil
}

func without(holes []netip.Prefix) []netip.Prefix {
	left := whole
	for _, hole := range holes {
		var next []netip.Prefix
		for _, prefix := range left {
			next = append(next, cut(prefix, hole)...)
		}
		left = next
	}
	return left
}

// cut returns what is left of from without hole.
func cut(from, hole netip.Prefix) []netip.Prefix {
	if !from.Overlaps(hole) {
		return []netip.Prefix{from}
	}
	if hole.Bits() <= from.Bits() {
		return nil
	}
	low := netip.PrefixFrom(from.Addr(), from.Bits()+1)
	bytes := from.Addr().AsSlice()
	bytes[from.Bits()/8] |= 0x80 >> (from.Bits() % 8)
	middle, _ := netip.AddrFromSlice(bytes)
	return append(cut(low, hole), cut(netip.PrefixFrom(middle, from.Bits()+1), hole)...)
}

// Is reports whether an address is on the public internet.
func Is(address netip.Addr) bool {
	in := func(p netip.Prefix) bool { return p.Contains(address.Unmap()) }
	return slices.ContainsFunc(whole, in) && !slices.ContainsFunc(special, in)
}
