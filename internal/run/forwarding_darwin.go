package run

import (
	"fmt"
	"syscall"
)

// Forwarding reports whether this Mac passes traffic between its networks.
func Forwarding() (bool, error) {
	for _, name := range []string{"net.inet.ip.forwarding", "net.inet6.ip6.forwarding"} {
		on, err := syscall.SysctlUint32(name)
		if err != nil {
			return false, fmt.Errorf("read %s: %w", name, err)
		}
		if on != 0 {
			return true, nil
		}
	}
	return false, nil
}
