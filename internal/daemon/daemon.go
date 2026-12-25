// Package daemon is the long-running half of Bulkhead. It owns the engine and
// the run records; the gateway and the broker will listen from here.
package daemon

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

// Run opens the named engine and the run records in the state folder, then
// waits until ctx ends and closes the engine. It returns nil for that ordinary
// end.
func Run(ctx context.Context, engines engine.Set, engineName, state string, out io.Writer) error {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	records, err := ledger.Open(workspace.Records(state))
	if err != nil {
		return err
	}
	defer records.Close()
	guests, err := engines.Open(ctx, engineName, engine.Options{StateDir: filepath.Join(state, "engine")})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "bulkhead daemon ready, engine %s\n", engineName)
	<-ctx.Done()
	return guests.Close()
}
