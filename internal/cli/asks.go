package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/run"
)

// asks shows what waits for the owner. It has no switch that decides anything.
func asks(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runCommand("asks", args, stderr, "nothing but -state", 0, nil, func(state string, _ []string) error {
		all, err := daemon.Asks(ctx, state)
		if err != nil {
			return err
		}
		if len(all) == 0 {
			fmt.Fprintln(stdout, "nothing waits for you")
		}
		for i, request := range all {
			if i > 0 {
				fmt.Fprintln(stdout)
			}
			fmt.Fprintln(stdout, request.Draw())
		}
		return nil
	})
}

// decide sends the owner's verdict on one request.
func decide(ctx context.Context, does run.Does, args []string, stdout, stderr io.Writer) int {
	need, count := "one request", 1
	if does == run.Reply {
		need, count = "one request and the answer in quotes", 2
	}
	var flags *flag.FlagSet
	return runCommand(string(does), args, stderr, need, count, func(f *flag.FlagSet) { flags = f }, func(state string, args []string) error {
		said, err := daemon.Decide(ctx, state, run.Verdict{Request: args[0], Does: does, Answer: flags.Arg(1)})
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, said)
		return nil
	})
}
