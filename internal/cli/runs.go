package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/run"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

// recent is how many runs that are over ps shows.
const recent = 20

// withRecords opens the run records of a state folder for one use.
func withRecords(state string, use func(*ledger.Ledger) error) (err error) {
	// Opening the records would make them, in whatever folder was named.
	if _, err := os.Stat(workspace.Records(state)); err != nil {
		return fmt.Errorf("no runs in %s: %w", state, err)
	}
	records, err := ledger.Open(workspace.Records(state))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, records.Close()) }()
	return use(records)
}

// runCommand reads the flags and arguments of a command about runs, and does it.
func runCommand(command string, args []string, stderr io.Writer, need string, count int, add func(*flag.FlagSet), do func(state string, args []string) error) int {
	var state string
	flags := newFlags(command, &state, stderr)
	if add != nil {
		add(flags)
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	if state == "" || flags.NArg() != count {
		fmt.Fprintf(stderr, "bulkhead: %s needs %s\n\n%s", command, need, usage)
		return exitUsage
	}
	if err := do(state, flags.Args()); err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	return exitOK
}

func ps(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var all bool
	return runCommand("ps", args, stderr, "nothing but its settings", 0, func(flags *flag.FlagSet) {
		flags.BoolVar(&all, "all", false, "show every run")
	}, func(state string, _ []string) error {
		day, err := daemon.Today(ctx, state)
		if err != nil && !errors.Is(err, daemon.ErrNoDaemon) {
			return err
		}
		alive := err == nil
		return withRecords(state, func(records *ledger.Ledger) error {
			runs, left, err := newest(ctx, records, all)
			if err != nil {
				return err
			}
			upToNow(runs, day)
			table(stdout, runs, alive)
			if left > 0 {
				fmt.Fprintf(stdout, "and %d older; see them with: bulkhead ps -all\n", left)
			}
			if !alive {
				fmt.Fprintln(stdout, "no daemon runs; start one with: bulkhead daemon")
			}
			return nil
		})
	})
}

func live(run ledger.Run) bool {
	return run.State == ledger.Running || run.State == ledger.Waiting || run.State == ledger.Stopped
}

// newest returns the runs from the newest on, and how many it left out. It leaves
// out none that is not over.
func newest(ctx context.Context, records *ledger.Ledger, all bool) (runs []ledger.Run, left int, err error) {
	runs, err = records.All(ctx)
	slices.SortFunc(runs, func(a, b ledger.Run) int { return b.Created.Compare(a.Created) })
	if all {
		return runs, 0, err
	}
	room := recent
	runs = slices.DeleteFunc(runs, func(run ledger.Run) bool {
		if live(run) {
			return false
		}
		if room > 0 {
			room--
			return false
		}
		left++
		return true
	})
	return runs, left, err
}

// upToNow puts what the daemon says a run has used in the place of its record's.
func upToNow(runs []ledger.Run, day gateway.Day) {
	for i := range runs {
		if spent, ok := day.Live[runs[i].ID]; ok {
			runs[i].Spent = spent
		}
	}
}

func table(w io.Writer, runs []ledger.Run, alive bool) {
	if len(runs) == 0 {
		fmt.Fprintln(w, "no runs")
		return
	}
	rows := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(rows, "RUN\tSTATE\tSPENT\tSTEPS\tTIME\tGOAL\tNOTE")
	for _, run := range runs {
		fmt.Fprintf(rows, "%s\t%s\t%s of $%.2f\t%d of %d\t%s of %s\t%s\t%s\n", run.ID, run.State, spent(run), dollars(run.Limits.Cost),
			run.Spent.Steps, run.Limits.Steps, run.Spent.Time.Round(time.Second), run.Limits.Time, brief(run.Goal, 40), note(run, alive))
	}
	rows.Flush()
}

func dollars(m ledger.MicroUSD) float64 { return float64(m) / 1e6 }

func spent(run ledger.Run) string {
	if run.Spent.Estimated {
		return fmt.Sprintf("about $%.2f", dollars(run.Spent.Cost))
	}
	return fmt.Sprintf("$%.2f", dollars(run.Spent.Cost))
}

// brief is the start of a text's first line. A tab would move the table's columns.
func brief(text string, most int) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	line = strings.ReplaceAll(workspace.Printable([]byte(line)), "\t", " ")
	if letters := []rune(line); len(letters) > most {
		return string(letters[:most-3]) + "..."
	}
	return line
}

const clock = "Jan 2 15:04"

// note is what the owner may want to know or do about a run.
func note(run ledger.Run, alive bool) string {
	problem := brief(run.Problem, 100)
	switch {
	case run.State == ledger.Stopped && !run.Kept.IsZero():
		return fmt.Sprintf("%s; can go on until %s", problem, run.Kept.Local().Format(clock))
	case live(run) && !alive:
		return "cut off; the next daemon marks it interrupted"
	case run.State == ledger.Waiting:
		return "waits for you; see: bulkhead asks"
	case run.State == ledger.Stopped:
		return "its guest is being shut down"
	case run.State == ledger.Interrupted:
		return problem
	case run.State == ledger.Done && problem != "":
		return strings.TrimSuffix(problem+"; "+proofNote(run), "; ")
	case run.State == ledger.Done:
		return cmp.Or(proofNote(run), "can land")
	}
	return ""
}

// proofNote says what proof a run's patch still misses.
func proofNote(run ledger.Run) string {
	var needs, failed []string
	for _, proof := range run.Proof {
		switch {
		case proof.Failed:
			failed = append(failed, string(proof.Kind))
		case !proof.Passed:
			needs = append(needs, string(proof.Kind))
		}
	}
	var says []string
	if failed != nil {
		text := "failed its proof: " + strings.Join(failed, ", ")
		if run.FixedBy != "" {
			text += ", see run " + run.FixedBy
		}
		says = append(says, text)
	}
	if needs != nil {
		says = append(says, "needs proof: "+strings.Join(needs, ", "))
	}
	return strings.Join(says, "; ")
}

// logged is one line of what bulkhead log shows.
type logged struct {
	at   time.Time
	text string
}

func showLog(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runCommand("log", args, stderr, "one run", 1, nil, func(state string, args []string) error {
		return withRecords(state, func(records *ledger.Ledger) error {
			run, err := records.Get(ctx, args[0])
			if err != nil {
				return err
			}
			lines, broken := history(state, run.ID)
			fmt.Fprintf(stdout, "run %s is %s; %d steps, %s\n", run.ID, run.State, run.Spent.Steps, spent(run))
			if run.Problem != "" {
				fmt.Fprintf(stdout, "%s\n", workspace.Printable([]byte(run.Problem)))
			}
			fmt.Fprintf(stdout, "\n%s\n\n", broker.Quote(run.Goal))
			for _, line := range lines {
				at := line.at.Local().Format("Jan 2 15:04:05") + "  "
				fmt.Fprintf(stdout, "%s%s\n", at, strings.ReplaceAll(line.text, "\n", "\n"+strings.Repeat(" ", len(at))))
			}
			return broken
		})
	})
}

// guests returns text that a guest had a say in as it fits into a line. If it does not
// fit, instead stands there and the text in marked lines below: a terminal would break
// the line where the guest likes.
func guests(text, instead string) (line, below string) {
	if len(text) <= broker.Width && !strings.Contains(text, "\n") {
		return text, ""
	}
	return instead, "\n" + broker.Quote(text)
}

// history is everything Bulkhead kept about a run, in order of time. It returns
// what it found even if the gateway's log turns out to be broken.
func history(state, id string) ([]logged, error) {
	news, err := run.ReadNews(state, id)
	var lines []logged
	for _, n := range news {
		lines = append(lines, logged{n.Time, n.Text})
	}
	steps := map[int64]int{}
	step := 0
	_, broken := gateway.Read(daemon.GatewayLog(state), func(e gateway.Entry) {
		if e.Run != id {
			return
		}
		switch e.Kind {
		case gateway.Request:
			step++
			steps[e.Seq] = step
			lines = append(lines, logged{e.Time, fmt.Sprintf("step %d: asks %s", step, e.Model)})
		case gateway.Reply:
			text := fmt.Sprintf("step %d: $%.4f", steps[e.Request], dollars(e.Cost))
			if u := e.Usage; u != nil {
				text += fmt.Sprintf(" for %d tokens in, %d of them cached, and %d out", u.Input+u.Write+u.Read, u.Read, u.Output)
			}
			if e.Reason != "" {
				text += "; " + e.Reason
			}
			lines = append(lines, logged{e.Time, text})
		case gateway.Refused:
			why, below := guests(e.Reason, "")
			lines = append(lines, logged{e.Time, "refused: " + why + below})
		case gateway.Stopped:
			lines = append(lines, logged{e.Time, "stopped: " + e.Reason})
		case gateway.Web, gateway.WebRefused:
			where, below := guests(net.JoinHostPort(e.Host, strconv.Itoa(e.Port))+e.Path, "a long address:")
			text := strings.TrimSpace(e.Method + " " + where)
			if e.Reason != "" {
				text += " refused: " + e.Reason
			}
			lines = append(lines, logged{e.Time, text + below})
		case gateway.Asked, gateway.Decided:
			// The news tells the same with the guest's words.
		case gateway.Profile:
			text := "may reach: " + string(e.Rules.Profile)
			if len(e.Rules.Approved) > 0 {
				text += " with " + strings.Join(e.Rules.Approved, ", ")
			}
			if e.Rules.NoList {
				text += " and without the allowlist"
			}
			lines = append(lines, logged{e.Time, text + "; " + e.Reason})
		}
	})
	if errors.Is(broken, fs.ErrNotExist) {
		broken = nil
	}
	for i := range lines {
		lines[i].text = workspace.Printable([]byte(lines[i].text))
	}
	slices.SortStableFunc(lines, func(a, b logged) int { return a.at.Compare(b.at) })
	return lines, errors.Join(err, broken)
}

// top shows what goes on, again and again until it is interrupted. Into a file or
// a pipe it writes that once.
func top(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runCommand("top", args, stderr, "nothing but -state", 0, nil, func(state string, _ []string) error {
		terminal := isTerminal(stdout)
		for {
			var screen bytes.Buffer
			if err := overview(ctx, state, &screen); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if !terminal {
				_, err := stdout.Write(screen.Bytes())
				return err
			}
			// To the top left, and clear what is there.
			fmt.Fprintf(stdout, "\x1b[H\x1b[2J%s", screen.Bytes())
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
			}
		}
	})
}

func overview(ctx context.Context, state string, w io.Writer) error {
	day, err := daemon.Today(ctx, state)
	if err != nil {
		return err
	}
	return withRecords(state, func(records *ledger.Ledger) error {
		all, _, err := newest(ctx, records, true)
		if err != nil {
			return err
		}
		runs := slices.DeleteFunc(all, func(run ledger.Run) bool { return !live(run) })
		upToNow(runs, day)
		fmt.Fprintf(w, "%s  all runs today: $%.2f of $%.2f", time.Now().Format("15:04:05"), dollars(day.Spent), dollars(day.Limit))
		if day.Held > 0 {
			fmt.Fprintf(w, ", and up to $%.2f for open requests", dollars(day.Held))
		}
		fmt.Fprint(w, "\n\n")
		table(w, runs, true)
		for _, run := range runs {
			if run.State != ledger.Running && run.State != ledger.Waiting {
				continue
			}
			lines, err := history(state, run.ID)
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "\nrun %s\n", run.ID)
			for _, line := range lines[max(0, len(lines)-12):] {
				fmt.Fprintf(w, "%s  %s\n", line.at.Local().Format("15:04:05"), brief(line.text, 68))
			}
		}
		return nil
	})
}
