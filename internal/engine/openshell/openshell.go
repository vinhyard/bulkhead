// Package openshell will hold the OpenShell engine. For now it holds the pin:
// the one release that was measured, and the checksums of its Mac files.
//
// Releases after 0.1.12 ship no VM driver for macOS, so a newer version is a
// new measurement (see vmcheck), never only a new number in VERSION.
//
// The engine will drive the openshell program, not its network interface, so it
// needs no client library.
package openshell

import (
	_ "embed"
	"strings"
)

// VERSION and SHA256SUMS are plain files because vmcheck/run.py reads them too.
//
//go:embed VERSION
var version string

// Version is the OpenShell release Bulkhead is made for.
var Version = strings.TrimSpace(version)
