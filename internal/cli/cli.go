// Package cli reads the command line and runs one command.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"runtime/debug"

	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/openshell"
)

const usage = `usage: bulkhead <command>

  version                            print this build and the engine version it is made for
  engines                            list the engines this build has
  daemon -engine NAME -state FOLDER  run the daemon until it is interrupted
`

// Exit statuses of Run.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

// Run runs the command in args and returns the program's exit status.
func Run(ctx context.Context, args []string, engines engine.Set, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	command, rest := args[0], args[1:]
	if command != "daemon" && len(rest) > 0 {
		fmt.Fprintf(stderr, "bulkhead: %s takes no arguments\n\n%s", command, usage)
		return exitUsage
	}
	switch command {
	case "version":
		build := "(devel)"
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
			build = info.Main.Version
		}
		fmt.Fprintf(stdout, "bulkhead %s\nOpenShell %s (pinned)\n", build, openshell.Version)
		return exitOK
	case "engines":
		for _, name := range engines.Names() {
			fmt.Fprintln(stdout, name)
		}
		return exitOK
	case "daemon":
		return runDaemon(ctx, rest, engines, stdout, stderr)
	}
	fmt.Fprintf(stderr, "bulkhead: unknown command %q\n\n%s", command, usage)
	return exitUsage
}

func runDaemon(ctx context.Context, args []string, engines engine.Set, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("daemon", flag.ContinueOnError)
	flags.SetOutput(stderr)
	engineName := flags.String("engine", "", "the engine that runs guests; see bulkhead engines")
	state := flags.String("state", "", "the folder that holds the run records and the engine's files")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if *engineName == "" || *state == "" || flags.NArg() > 0 {
		fmt.Fprintf(stderr, "bulkhead: daemon needs -engine and -state, and nothing else\n\n%s", usage)
		return exitUsage
	}
	if err := daemon.Run(ctx, engines, *engineName, *state, stdout); err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	return exitOK
}
