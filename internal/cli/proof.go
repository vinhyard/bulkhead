package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/run"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

// proofKinds reads a list such as "ci,studio".
func proofKinds(list string) (kinds []ledger.ProofKind, err error) {
	for _, word := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' }) {
		kind := ledger.ProofKind(word)
		if !slices.Contains(ledger.ProofKinds, kind) {
			return nil, fmt.Errorf("there is no proof %q; use ci, studio or mac", word)
		}
		kinds = append(kinds, kind)
	}
	return kinds, nil
}

// proof shows what a run's patch needs before it lands, or takes down what came of
// one check. Whoever made the check says so; Bulkhead cannot see it.
func proof(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var state string
	flags := newFlags("proof", &state, stderr)
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitOK
	} else if err != nil {
		return exitUsage
	}
	id, kind, came := flags.Arg(0), ledger.ProofKind(flags.Arg(1)), flags.Arg(2)
	if state == "" || flags.NArg() != 1 && (flags.NArg() != 3 || !slices.Contains(ledger.ProofKinds, kind) || came != "passed" && came != "failed") {
		fmt.Fprintf(stderr, "bulkhead: proof needs a run, and to report a check also ci, studio or mac and passed or failed\n\n%s", usage)
		return exitUsage
	}
	var fix *run.Request
	err := withRecords(state, func(records *ledger.Ledger) (err error) {
		if came == "" {
			return showProof(ctx, records, state, id, stdout)
		}
		if kind == ledger.CI && came == "failed" {
			// Before anything is taken down: without the output nobody could repair it.
			fix, err = repair(ctx, records, state, id, stdin, stderr)
			if err != nil {
				return err
			}
		}
		return takeDown(ctx, records, id, kind, came == "passed", stdout)
	})
	if err != nil {
		fmt.Fprintf(stderr, "bulkhead: %v\n", err)
		return exitFailed
	}
	if fix == nil {
		return exitOK
	}
	done, err := daemon.Start(ctx, state, *fix, func(news string) { fmt.Fprintln(stderr, news) })
	if err != nil {
		err = fmt.Errorf("the failed check is noted, but the run that repairs it did not end well: %w", err)
	}
	return report(done, err, stdout, stderr)
}

func showProof(ctx context.Context, records *ledger.Ledger, state, id string, w io.Writer) error {
	run, err := records.Get(ctx, id)
	if err != nil {
		return err
	}
	branch, commit, err := workspace.Propose(ctx, state, run)
	if err != nil {
		return err
	}
	for _, proof := range run.Proof {
		came := "needed"
		if proof.Passed {
			came = "passed"
		} else if proof.Failed {
			came = "failed"
		}
		fmt.Fprintf(w, "%s: %s\n", proof.Kind, came)
	}
	if run.FixedBy != "" {
		fmt.Fprintf(w, "run %s works on what failed\n", run.FixedBy)
	}
	if run.MayLand() == nil {
		fmt.Fprintf(w, "run %s can land\n", id)
	}
	fmt.Fprintf(w, "the change to check is on the branch %s, commit %s\n", branch, commit)
	return nil
}

// takeDown records what came of one check.
func takeDown(ctx context.Context, records *ledger.Ledger, id string, kind ledger.ProofKind, passed bool, w io.Writer) error {
	var now ledger.Run
	err := records.Update(ctx, id, func(run *ledger.Run) error {
		if run.State != ledger.Done {
			return fmt.Errorf("run %s is %s, and only a run that is %s takes proof", id, run.State, ledger.Done)
		}
		at := slices.IndexFunc(run.Proof, func(p ledger.Proof) bool { return p.Kind == kind })
		if at < 0 {
			return fmt.Errorf("run %s needs no %s proof", id, kind)
		}
		run.Proof[at].Passed, run.Proof[at].Failed = passed, !passed
		now = *run
		return nil
	})
	if err != nil {
		return err
	}
	if left := proofNote(now); left != "" {
		fmt.Fprintf(w, "run %s %s\n", id, left)
	} else {
		fmt.Fprintf(w, "run %s has all its proof; land it with: bulkhead land %s\n", id, id)
	}
	return nil
}

// repair is the request for a run that repairs a failed CI. It puts the failed
// patch on its branch, since that is where the new guest starts.
func repair(ctx context.Context, records *ledger.Ledger, state, id string, output io.Reader, stderr io.Writer) (*run.Request, error) {
	failed, err := records.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if failed.State != ledger.Done {
		return nil, fmt.Errorf("run %s is %s, and only a run that is %s takes proof", id, failed.State, ledger.Done)
	}
	first := failed
	for first.Fixes != "" {
		if first, err = records.Get(ctx, first.Fixes); err != nil {
			return nil, err
		}
	}
	_, commit, err := workspace.Propose(ctx, state, failed)
	if err != nil {
		return nil, err
	}
	if isTerminal(output) {
		fmt.Fprintln(stderr, "paste the output of the failed check, then press Return and Control-D")
	}
	fix, err := reading(ctx, func() (run.Request, error) { return run.Fix(failed, first, commit, output) })
	return &fix, err
}
