// Package daemon is the long-running half of Bulkhead. It owns the engine, the
// run records and the gateway; the broker will listen from here too.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

// Options say what a daemon runs with.
type Options struct {
	Engine string
	// State is the folder that holds everything the daemon keeps.
	State string
	// Port is where the gateway listens. It listens on this Mac's own address
	// only; the engine brings the guests' requests there.
	Port int
	// Exactly one of Key and PlanToken is set; see gateway.Config.
	Key, PlanToken string
	// Day is the most all runs together may spend in a day.
	Day ledger.MicroUSD
}

// GatewayLog is where a daemon with this state folder keeps the gateway's log.
func GatewayLog(state string) string { return filepath.Join(state, "gateway") }

// Run opens the engine, the run records and the gateway, serves until ctx ends
// and closes them. It returns nil for that ordinary end.
func Run(ctx context.Context, engines engine.Set, o Options, out io.Writer) (err error) {
	state := o.State
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	records, err := ledger.Open(workspace.Records(state))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, records.Close()) }()
	guests, err := engines.Open(ctx, o.Engine, engine.Options{StateDir: filepath.Join(state, "engine")})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, guests.Close()) }()
	model, err := gateway.Open(ctx, gateway.Config{Dir: GatewayLog(state), Ledger: records,
		Upstream: gateway.Anthropic, Key: o.Key, PlanToken: o.PlanToken, Day: o.Day})
	if err != nil {
		return err
	}
	port, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", o.Port))
	if err != nil {
		return errors.Join(err, model.Close())
	}
	fmt.Fprintf(out, "bulkhead daemon ready, engine %s, gateway on %s\n", o.Engine, port.Addr())
	return model.Serve(ctx, port)
}
