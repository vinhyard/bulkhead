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
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/run"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

const usage = `usage: bulkhead <command>

  version                   print this build and the engine version it is made for
  engines                   list the engines this build has
  daemon                    run the daemon until it is interrupted
    -pay plan|key           pay with a Claude plan or with an API key
    -stdin                  read the credential from the first line of standard
                            input; always so for a key, while a plan's token
                            comes from the macOS Keychain
    -engine openshell       the engine that runs guests
    -port 18080             where the gateway listens
    -day 20                 the most all runs may spend in a day, in dollars
  run PROJECT "GOAL"        have Claude Code work on a goal in a new guest
    -model MODEL            the model to use
    -commit HEAD            the commit of the project to start from
    -dollars 2              the most the run may spend
    -minutes 60             the most minutes Claude Code may work
  review RUN                show a run's patch, scripts, CI and hooks first
  land RUN                  put a run's patch on a new branch of its project
  verify-log                check that nobody changed the gateway's log

Every command but version and engines takes -state FOLDER before its arguments,
the folder with the run records, logs and engine files. It is ~/.bulkhead unless
you name another.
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
	case "run":
		return runGoal(ctx, rest, stdout, stderr)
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
	var o daemon.Options
	flags := newFlags("daemon", &o.State, stderr)
	flags.StringVar(&o.Engine, "engine", "openshell", "the engine that runs guests; see bulkhead engines")
	stdinHolds := flags.Bool("stdin", false, "read the credential from the first line of standard input")
	flags.IntVar(&o.Port, "port", 18080, "the port the gateway listens on")
	pay := flags.String("pay", "", "plan or key: who pays")
	day := flags.Float64("day", float64(gateway.DefaultDay)/1e6, "the most all runs may spend in a day, in dollars")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if o.State == "" || *pay != "plan" && *pay != "key" || flags.NArg() > 0 {
		fmt.Fprintf(stderr, "bulkhead: daemon needs -pay plan or -pay key\n\n%s", usage)
		return exitUsage
	}
	o.Day = ledger.MicroUSD(*day * 1e6)
	// Every program on the Mac can read a command line, so a credential never
	// goes there.
	var credential string
	var err error
	if *pay == "plan" && !*stdinHolds {
		credential, err = planToken(ctx)
	} else if credential, err = firstLine(ctx, stdin); err == nil && credential == "" {
		err = errors.New("no credential on the first line of standard input")
	}
	if err == nil && *pay == "plan" && !strings.HasPrefix(credential, "sk-ant-oat") {
		err = errors.New("the credential is no plan token; make one with: claude setup-token")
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

// newFlags returns the flags of a command that uses the state folder.
func newFlags(command string, state *string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	usual := ""
	if home, err := os.UserHomeDir(); err == nil {
		usual = filepath.Join(home, ".bulkhead")
	}
	flags.StringVar(state, "state", usual, "the folder with the run records, logs and engine files")
	return flags
}

// runGoal has the daemon do one run. It succeeds only if the run ended as it
// should, so a script around it notices when one did not.
func runGoal(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var state string
	asked := run.Request{Limits: gateway.DefaultLimits}
	flags := newFlags("run", &state, stderr)
	flags.StringVar(&asked.Model, "model", gateway.DefaultModel, "the model to use")
	flags.StringVar(&asked.Commit, "commit", "HEAD", "the commit of the project to start from")
	dollars := flags.Float64("dollars", float64(asked.Limits.Cost)/1e6, "the most the run may spend")
	minutes := flags.Float64("minutes", asked.Limits.Time.Minutes(), "the most minutes Claude Code may work")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if state == "" || flags.NArg() != 2 {
		fmt.Fprintf(stderr, "bulkhead: run needs a project and one goal in quotes\n\n%s", usage)
		return exitUsage
	}
	asked.Limits.Cost = ledger.MicroUSD(*dollars * 1e6)
	asked.Limits.Time = time.Duration(*minutes * float64(time.Minute))
	asked.Goal = flags.Arg(1)
	var err error
	// The daemon has another working folder.
	if asked.Project, err = filepath.Abs(flags.Arg(0)); err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	done, err := daemon.Start(ctx, state, asked, func(news string) { fmt.Fprintln(stderr, news) })
	if err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	if done.Result != "" {
		fmt.Fprintf(stdout, "%s\n\n", done.Result)
	}
	about := ""
	if done.Spent.Estimated {
		about = "about "
	}
	fmt.Fprintf(stdout, "run %s is over; it took %d steps and %s$%.2f\nread its patch with: bulkhead review %s\n",
		done.ID, done.Spent.Steps, about, float64(done.Spent.Cost)/1e6, done.ID)
	if done.Problem != "" {
		fmt.Fprintf(stderr, "bulkhead: the run did not end well: %s\n", done.Problem)
		return exitFailed
	}
	return exitOK
}

// runPatch runs review or land.
func runPatch(ctx context.Context, command string, args []string, stdout, stderr io.Writer) int {
	var state string
	flags := newFlags(command, &state, stderr)
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if state == "" || flags.NArg() != 1 {
		fmt.Fprintf(stderr, "bulkhead: %s needs one run\n\n%s", command, usage)
		return exitUsage
	}
	if err := reviewOrLand(ctx, command, state, flags.Arg(0), stdout); err != nil {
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
	var state string
	flags := newFlags("verify-log", &state, stderr)
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if state == "" || flags.NArg() > 0 {
		fmt.Fprintf(stderr, "bulkhead: verify-log takes nothing but -state\n\n%s", usage)
		return exitUsage
	}
	report, err := gateway.Verify(daemon.GatewayLog(state))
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
