// Command bulkhead is the daemon and the command line in one program.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/vinhyard/bulkhead/internal/cli"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/openshell"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
)

// engines is the only place that names the engines Bulkhead has. Everything
// else picks one by its name here, so adding an engine is one line.
var engines = engine.Set{
	"openshell": openshell.Open,
	"stand-in":  standin.Open,
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], engines, "OpenShell "+openshell.Version, os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
