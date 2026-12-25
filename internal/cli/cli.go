// Package cli reads the command line and runs one command.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"

	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

const usage = `usage: bulkhead <command>

  version                   print this build and the engine version it is made for
  engines                   list the engines this build has
  daemon                    run the daemon until it is interrupted
    -engine NAME            the engine that runs guests
    -state FOLDER           where to keep the run records, logs and engine files
    -pay plan|key           pay with a Claude plan's login token or an API key,
                            which is read from the first line of standard input
    -port 18080             where the gateway listens
    -day 20                 the most all runs may spend in a day, in dollars
  verify-log -state FOLDER  check that nobody changed the gateway's log
  review -state FOLDER RUN  show a run's patch, scripts, CI and hooks first
  land -state FOLDER RUN    put a run's patch on a new branch of its project
`

// Exit statuses of Run.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

// Run runs the command in args and returns the program's exit status. madeFor
// names the engine release this build is made for.
func Run(ctx context.Context, args []string, engines engine.Set, madeFor string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	command, rest := args[0], args[1:]
	switch command {
	case "daemon":
		return runDaemon(ctx, rest, engines, stdin, stdout, stderr)
	case "verify-log":
		return verifyLog(rest, stdout, stderr)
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

func runDaemon(ctx context.Context, args []string, engines engine.Set, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("daemon", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o daemon.Options
	flags.StringVar(&o.Engine, "engine", "", "the engine that runs guests; see bulkhead engines")
	flags.StringVar(&o.State, "state", "", "the folder that holds the run records, logs and engine files")
	flags.IntVar(&o.Port, "port", 18080, "the port the gateway listens on")
	pay := flags.String("pay", "", "plan or key: what the credential on standard input is")
	day := flags.Float64("day", float64(gateway.DefaultDay)/1e6, "the most all runs may spend in a day, in dollars")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if o.Engine == "" || o.State == "" || *pay != "plan" && *pay != "key" || flags.NArg() > 0 {
		fmt.Fprintf(stderr, "bulkhead: daemon needs -engine, -state and -pay plan or -pay key\n\n%s", usage)
		return exitUsage
	}
	o.Day = ledger.MicroUSD(*day * 1e6)
	// Every program on the Mac can read a command line, so a credential never
	// goes there.
	credential, err := firstLine(ctx, stdin)
	if err == nil && credential == "" {
		err = errors.New("no credential on the first line of standard input")
	}
	if err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	if *pay == "key" {
		o.Key = credential
	} else {
		o.PlanToken = credential
	}
	if err := daemon.Run(ctx, engines, o, stdout); err != nil {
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

// firstLine reads one line, unless ctx ends first: somebody may start the
// daemon at a terminal and interrupt it there.
func firstLine(ctx context.Context, from io.Reader) (string, error) {
	type read struct {
		line string
		err  error
	}
	done := make(chan read, 1)
	go func() {
		line, err := bufio.NewReader(from).ReadString('\n')
		if err == io.EOF {
			err = nil
		}
		done <- read{strings.TrimSpace(line), err}
	}()
	select {
	case r := <-done:
		return r.line, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func verifyLog(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("verify-log", flag.ContinueOnError)
	flags.SetOutput(stderr)
	state := flags.String("state", "", "the daemon's state folder")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if *state == "" || flags.NArg() > 0 {
		fmt.Fprintf(stderr, "bulkhead: verify-log needs -state, and nothing else\n\n%s", usage)
		return exitUsage
	}
	report, err := gateway.Verify(daemon.GatewayLog(*state))
	if err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "%d entries, unbroken\nlast hash %s\n", report.Entries, report.Head)
	if report.CutOff > 0 {
		fmt.Fprintf(stdout, "a crash cut off a last line after %d bytes\n", report.CutOff)
	}
	return exitOK
}
