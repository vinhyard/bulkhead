// Package gateway will be the only address a guest can reach on its own: the
// proxy between Claude Code and the model.
//
// Bulkhead builds it on every engine. OpenShell can also inspect requests, but
// it never sees credential headers and cannot send Bulkhead's own refusal.
//
// It refuses by default, knows each run by a secret token, reserves a request's
// highest price before forwarding it, stops a run at its limit, and logs every
// request and reply with credentials removed.
package gateway
