package cli

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// tokenItem is the Keychain item that holds a plan's login token.
const tokenItem = "bulkhead-claude-token"

// security is macOS's program for the Keychain. Tests put another in its place.
var security = "/usr/bin/security"

// planToken reads the token from the owner's Keychain. The owner put it there
// with a rule that trusts no program, so macOS asks them at every read. The
// engine's own credential store never gets it.
func planToken(ctx context.Context) (string, error) {
	c := exec.CommandContext(ctx, security, "find-generic-password", "-s", tokenItem, "-w")
	var said bytes.Buffer
	c.Stderr = &said
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("read the plan token %s from the Keychain; the README says how to put it there: %w: %s", tokenItem, err, bytes.TrimSpace(said.Bytes()))
	}
	return strings.TrimSpace(string(out)), nil
}
