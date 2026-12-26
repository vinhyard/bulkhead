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

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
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
    -steps 200              the most requests it may send to the model
    -minutes 60             the most minutes Claude Code may work
    -proof ci,studio,mac    checks the patch needs, whatever Claude Code says
    -profile sealed         sealed: the model and nothing else
                            fetch: reads the websites on the allowlist too
                            attended: does what you approve with -allow too
    -allow SITE             approve reading a website, such as example.com, or one
                            action, such as "POST example.com/exact/path"; for
                            this run only, and as often as you like
  ps                        list the runs: live ones, and the newest that are over
    -all                    list every run
  top                       watch the live runs and the day's spending
  log RUN                   show what a run did and what each step cost
  kill RUN                  stop a run and keep its guest for 24 hours, or end a
                            stopped run for good
  resume RUN                have a stopped run go on where it was
    -dollars, -steps, -minutes
                            new limits, counted from the run's first start
  asks                      show what waits for you: what the run asks for, and tools
                            whose definition changed
  approve ID                allow one of these: a website or an action until the run
                            is over, or a tool as it is now
  deny ID                   refuse a website or an action for the whole run, or leave
                            a question unanswered
  answer ID "TEXT"          answer a question
  profile RUN PROFILE [APPROVAL ...]
                            put a run that is going on on another profile, with
                            these approvals and no others
  review RUN                show a run's patch, scripts, CI and hooks first
  proof RUN                 show what the patch still needs, and put it on a branch
                            where that can be checked
  proof RUN ci|studio|mac passed|failed
                            say what came of a check; a failed ci reads the check's
                            output from standard input and starts a run that fixes it
  land RUN                  put a run's patch on a new branch of its project
  notes RUN                 show the notes a run proposes for whoever comes after it
  land-notes RUN            put them on a new branch of the project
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
	case "ps":
		return ps(ctx, rest, stdout, stderr)
	case "top":
		return top(ctx, rest, stdout, stderr)
	case "log":
		return showLog(ctx, rest, stdout, stderr)
	case "kill":
		return kill(ctx, rest, stdout, stderr)
	case "resume":
		return resume(ctx, rest, stdout, stderr)
	case "proof":
		return proof(ctx, rest, stdin, stdout, stderr)
	case "profile":
		return changeProfile(ctx, rest, stdout, stderr)
	case "verify-log":
		return verifyLog(rest, stdout, stderr)
	case "asks":
		return asks(ctx, rest, stdout, stderr)
	case "approve", "deny", "answer":
		return decide(ctx, run.Does(command), rest, stdout, stderr)
	case "review", "land", "notes", "land-notes":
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
	limits := limitFlags(flags, asked.Limits)
	proof := flags.String("proof", "", "checks the patch needs, whatever Claude Code says: ci, studio, mac")
	profile := flags.String("profile", string(policy.Sealed), "what the run may reach: sealed, fetch or attended")
	flags.Func("allow", "a website or an action to approve for this run", func(approval string) error {
		asked.Rules.Approved = append(asked.Rules.Approved, approval)
		return nil
	})
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	asked.Rules.Profile = policy.Profile(*profile)
	if state == "" || flags.NArg() != 2 {
		fmt.Fprintf(stderr, "bulkhead: run needs a project and one goal in quotes\n\n%s", usage)
		return exitUsage
	}
	asked.Limits, asked.Goal = limits(), flags.Arg(1)
	var err error
	if asked.Require, err = proofKinds(*proof); err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitUsage
	}
	// The daemon has another working folder.
	if asked.Project, err = filepath.Abs(flags.Arg(0)); err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	done, err := daemon.Start(ctx, state, asked, func(news string) { fmt.Fprintln(stderr, news) })
	return report(done, err, stdout, stderr)
}

// limitFlags adds a flag for each limit of a run, and returns how to read them.
func limitFlags(flags *flag.FlagSet, usual ledger.Limits) func() ledger.Limits {
	most := flags.Float64("dollars", dollars(usual.Cost), "the most the run may spend")
	steps := flags.Int("steps", usual.Steps, "the most requests it may send to the model")
	minutes := flags.Float64("minutes", usual.Time.Minutes(), "the most minutes Claude Code may work")
	return func() ledger.Limits {
		return ledger.Limits{Cost: ledger.MicroUSD(*most * 1e6), Steps: *steps, Time: time.Duration(*minutes * float64(time.Minute))}
	}
}

// report says how a run ended, and what its owner can do now.
func report(done ledger.Run, err error, stdout, stderr io.Writer) int {
	if err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	if done.Result != "" {
		fmt.Fprintf(stdout, "%s\n\n", broker.Quote(done.Result))
	}
	if done.State == ledger.Stopped {
		raise := ""
		switch done.Stop {
		case ledger.AtCost, ledger.AtSteps, ledger.AtTime:
			raise = fmt.Sprintf("-%s MORE ", done.Stop)
		}
		fmt.Fprintf(stdout, "run %s is stopped after %d steps and %s; until %s it can go on with: bulkhead resume %s%s\nread what it did so far with: bulkhead review %s\n%s",
			done.ID, done.Spent.Steps, spent(done), done.Kept.Local().Format(clock), raise, done.ID, done.ID, notesNote(done))
		fmt.Fprintf(stderr, "bulkhead: %s\n", done.Problem)
		return exitFailed
	}
	fmt.Fprintf(stdout, "run %s is over; it took %d steps and %s\nread its patch with: bulkhead review %s\n%s",
		done.ID, done.Spent.Steps, spent(done), done.ID, notesNote(done))
	if left := proofNote(done); left != "" {
		fmt.Fprintf(stdout, "it %s; see: bulkhead proof %s\n", left, done.ID)
	}
	if done.Problem != "" {
		fmt.Fprintf(stderr, "bulkhead: the run did not end well: %s\n", done.Problem)
		return exitFailed
	}
	return exitOK
}

// notesNote says that a run proposes notes, which are not in its patch.
func notesNote(run ledger.Run) string {
	if len(run.Notes) == 0 {
		return ""
	}
	return fmt.Sprintf("it proposes notes too, %d in all; read them with: bulkhead notes %s\n", len(run.Notes), run.ID)
}

// kill stops a run, or ends one that is stopped.
func kill(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runCommand("kill", args, stderr, "one run", 1, nil, func(state string, args []string) error {
		done, err := daemon.Kill(ctx, state, args[0])
		if err != nil {
			return err
		}
		if done.State == ledger.Stopped {
			fmt.Fprintf(stdout, "run %s is stopped; until %s it can go on with: bulkhead resume %s\nend it for good with: bulkhead kill %s\n",
				done.ID, done.Kept.Local().Format(clock), done.ID, done.ID)
			return nil
		}
		fmt.Fprintf(stdout, "run %s is %s, and its guest is gone\n", done.ID, done.State)
		return nil
	})
}

// resume has a stopped run go on, and ends as run does.
func resume(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var limits func() ledger.Limits
	status := exitOK
	failed := runCommand("resume", args, stderr, "one run", 1, func(flags *flag.FlagSet) {
		limits = limitFlags(flags, ledger.Limits{})
	}, func(state string, args []string) error {
		done, err := daemon.Resume(ctx, state, run.Resume{Run: args[0], Limits: limits()}, func(news string) { fmt.Fprintln(stderr, news) })
		status = report(done, err, stdout, stderr)
		return nil
	})
	return max(status, failed)
}

// changeProfile is how the owner widens a run, or narrows it.
func changeProfile(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var state string
	flags := newFlags("profile", &state, stderr)
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if state == "" || flags.NArg() < 2 {
		fmt.Fprintf(stderr, "bulkhead: profile needs a run and a profile\n\n%s", usage)
		return exitUsage
	}
	id, rules := flags.Arg(0), policy.Rules{Profile: policy.Profile(flags.Arg(1)), Approved: flags.Args()[2:]}
	if err := daemon.Change(ctx, state, id, rules); err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "run %s is now on the profile %s\n", id, rules.Profile)
	return exitOK
}

// runPatch shows or lands what a run hands over: its patch or its notes.
func runPatch(ctx context.Context, command string, args []string, stdout, stderr io.Writer) int {
	return runCommand(command, args, stderr, "one run", 1, nil, func(state string, args []string) error {
		return withRecords(state, func(records *ledger.Ledger) error {
			what, land := "run "+args[0]+" is", workspace.Land
			switch command {
			case "review":
				return review(ctx, records, state, args[0], stdout)
			case "notes":
				return workspace.ReviewNotes(ctx, records, state, args[0], stdout)
			case "land-notes":
				what, land = "the notes of run "+args[0]+" are", workspace.LandNotes
			}
			branch, err := land(ctx, records, state, args[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "%s on the new branch %s; no working copy was changed\n", what, branch)
			return nil
		})
	})
}

func review(ctx context.Context, records *ledger.Ledger, state, id string, stdout io.Writer) error {
	if err := workspace.Review(ctx, records, state, id, stdout); err != nil {
		return err
	}
	run, err := records.Get(ctx, id)
	if left := proofNote(run); err == nil && left != "" {
		fmt.Fprintf(stdout, "\nThis patch %s\n", left)
	}
	fmt.Fprint(stdout, notesNote(run))
	return err
}

func firstLine(ctx context.Context, from io.Reader) (string, error) {
	return reading(ctx, func() (string, error) {
		line, err := bufio.NewReader(from).ReadString('\n')
		if err == io.EOF {
			err = nil
		}
		return strings.TrimSpace(line), err
	})
}

// reading does read, which waits for standard input, unless ctx ends first:
// somebody may start the command at a terminal and interrupt it there, and a read
// from a terminal does not end by itself.
func reading[T any](ctx context.Context, read func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := read()
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

func isTerminal(stream any) bool {
	file, ok := stream.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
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
