// Package policy will turn a run's network profile into the limits an engine
// enforces, and refuse combinations no profile allows.
//
// It decides; it does not enforce. OpenShell enforces the web allowlist, opens
// TLS and keeps the connection log, all outside the guest.
package policy
