//go:build !darwin

package run

import "errors"

// Forwarding cannot tell here: Bulkhead's guests run on a Mac.
func Forwarding() (bool, error) {
	return false, errors.New("only a Mac's forwarding setting is known")
}
