package public

import (
	"net"
	"net/netip"
	"slices"
	"testing"
)

// Goal: "Refuse an allowed host name that resolves to the Mac or any private
// address". Ranges are the only addresses such a host may have.
func TestNoPrivateAddressIsInTheRanges(t *testing.T) {
	ranges, err := Ranges()
	if err != nil {
		t.Fatal(err)
	}
	private := []string{
		"0.0.0.0", "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255", "192.168.1.1",
		"198.18.0.1", "224.0.0.251", "255.255.255.255",
		"::", "::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "fc00::1", "fd12:3456::1", "fe80::1", "ff02::fb",
		"2001::1", "2002:a00:1::", // IPv6 addresses that lead to an IPv4 one
	}
	for _, text := range private {
		address := netip.MustParseAddr(text)
		if ok, err := Is(address); ok || err != nil {
			t.Errorf("%s counts as public: %t, error %v", text, ok, err)
		}
		if at := slices.IndexFunc(ranges, func(p netip.Prefix) bool { return p.Contains(address) }); at >= 0 {
			t.Errorf("%s is in the range %s", text, ranges[at])
		}
	}
	// A Mac's own IPv6 address is a public one, and so are its neighbours'.
	own, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range own {
		address := netip.MustParsePrefix(a.String()).Addr()
		if ok, err := Is(address); ok || err != nil {
			t.Errorf("this computer's address %s counts as public: %t, error %v", address, ok, err)
		}
		if at := slices.IndexFunc(ranges, func(p netip.Prefix) bool { return p.Contains(address) }); at >= 0 {
			t.Errorf("this computer's address %s is in the range %s", address, ranges[at])
		}
	}
	for _, text := range []string{"1.1.1.1", "9.255.255.255", "11.0.0.0", "172.32.0.0", "192.169.0.0", "223.255.255.255", "2606:4700:4700::1111", "2a00:1450::1"} {
		address := netip.MustParseAddr(text)
		if ok, err := Is(address); !ok || err != nil {
			t.Errorf("%s counts as public: %t, error %v", text, ok, err)
		}
		if !slices.ContainsFunc(ranges, func(p netip.Prefix) bool { return p.Contains(address) }) {
			t.Errorf("%s is in no range", text)
		}
	}
}

// Goal: as above. With a network of this computer's own in the middle of the
// public internet, exactly that network is left out.
func TestAnOwnNetworkIsLeftOut(t *testing.T) {
	ranges := without([]netip.Prefix{netip.MustParsePrefix("2a00:1450:4001::/64")})
	for text, want := range map[string]bool{
		"2a00:1450:4000:ffff:ffff:ffff:ffff:ffff": true, "2a00:1450:4001::": false,
		"2a00:1450:4001:0:ffff:ffff:ffff:ffff": false, "2a00:1450:4001:1::": true,
	} {
		in := func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr(text)) }
		if got := slices.ContainsFunc(ranges, in); got != want {
			t.Errorf("%s allowed %t, want %t", text, got, want)
		}
	}
}
