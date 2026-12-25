// Package cli reads the command line and runs one command.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

const usage = `usage: bulkhead <command>

  version                            print this build and the engine version it is made for
  engines                            list the engines this build has
  daemon -engine NAME -state FOLDER  run the daemon until it is interrupted
  review -state FOLDER RUN           show a run's patch, scripts, CI and hooks first
  land -state FOLDER RUN             put a run's patch on a new branch of its project
`

// Exit statuses of Run.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

// Run runs the command in args and returns the program's exit status. madeFor
// names the engine release this build is made for.
func Run(ctx context.Context, args []string, engines engine.Set, madeFor string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	command, rest := args[0], args[1:]
	switch command {
	case "daemon":
		return runDaemon(ctx, rest, engines, stdout, stderr)
	case "review", "land":
		return runPatch(ctx, command, rest, stdout, stderr)
	case "version", "engines":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "bulkhead: %s takes no arguments\n\n%s", command, usage)
			return exitUsage
		}
	default:
		fmt.Fprintf(stderr, "bulkhead: unknown command %q\n\n%s", command, usage)
		return exitUsage
	}
	if command == "version" {
		build := "(devel)"
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
			build = info.Main.Version
		}
		fmt.Fprintf(stdout, "bulkhead %s\n%s (pinned)\n", build, madeFor)
		return exitOK
	}
	for _, name := range engines.Names() {
		fmt.Fprintln(stdout, name)
	}
	return exitOK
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

// runPatch runs review or land.
func runPatch(ctx context.Context, command string, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	state := flags.String("state", "", "the daemon's state folder")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if *state == "" || flags.NArg() != 1 {
		fmt.Fprintf(stderr, "bulkhead: %s needs -state and one run\n\n%s", command, usage)
		return exitUsage
	}
	if err := reviewOrLand(ctx, command, *state, flags.Arg(0), stdout); err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	return exitOK
}

func reviewOrLand(ctx context.Context, command, state, id string, stdout io.Writer) (err error) {
	// Opening the records would make them, in whatever folder was named.
	if _, err := os.Stat(workspace.Records(state)); err != nil {
		return fmt.Errorf("no runs in %s: %w", state, err)
	}
	records, err := ledger.Open(workspace.Records(state))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, records.Close()) }()
	if command == "review" {
		return workspace.Review(ctx, records, state, id, stdout)
	}
	branch, err := workspace.Land(ctx, records, state, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "run %s is on the new branch %s; no working copy was changed\n", id, branch)
	return nil
}
