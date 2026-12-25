// Command gatecheck runs the real gateway in front of a stand-in model, for the
// VM checks. The daemon itself cannot do that: it talks to Anthropic only.
//
// It reads one JSON command a line on standard input and answers each with one
// line. The first line sets it up. It ends with its input.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/gateway/modeltest"
	"github.com/vinhyard/bulkhead/internal/ledger"
)

type setup struct {
	Dir       string
	Port      int
	Key, Plan string
	Day       ledger.MicroUSD
}

type command struct {
	Add    string // starts a run and answers its token
	Limits ledger.Limits
	Allow  gateway.Allow
	End    string // ends a run
	Resume string // lets a stopped run go on under Limits and answers its new token
	Get    string // answers a run's record
	Seen   bool   // answers what reached the model
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gatecheck:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	in, out := json.NewDecoder(bufio.NewReader(os.Stdin)), json.NewEncoder(os.Stdout)
	var s setup
	if err := in.Decode(&s); err != nil {
		return err
	}
	model := &modeltest.Model{Header: "X-Api-Key", Value: s.Key}
	if s.Plan != "" {
		model = &modeltest.Model{Header: "Authorization", Value: "Bearer " + s.Plan}
	}
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go http.Serve(upstream, model)
	records, err := ledger.Open(filepath.Join(s.Dir, "runs.db"))
	if err != nil {
		return err
	}
	defer records.Close()
	g, err := gateway.Open(ctx, gateway.Config{Dir: filepath.Join(s.Dir, "gateway"), Ledger: records,
		Upstream: "http://" + upstream.Addr().String(), Key: s.Key, PlanToken: s.Plan, Day: s.Day})
	if err != nil {
		return err
	}
	port, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.Port))
	if err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- g.Serve(ctx, port) }()
	out.Encode(map[string]string{"model": upstream.Addr().String()})
	for {
		var c command
		if in.Decode(&c) != nil {
			stop()
			return <-ended
		}
		answer, err := do(ctx, c, g, records, model)
		if err != nil {
			answer = map[string]string{"error": err.Error()}
		}
		out.Encode(answer)
	}
}

func do(ctx context.Context, c command, g *gateway.Gateway, records *ledger.Ledger, model *modeltest.Model) (any, error) {
	switch {
	case c.Add != "":
		if err := records.Add(ctx, ledger.Run{ID: c.Add, State: ledger.Running, Limits: c.Limits}); err != nil {
			return nil, err
		}
		token, err := g.Add(ctx, c.Add, c.Allow)
		return map[string]string{"token": token}, err
	case c.Resume != "":
		err := records.Update(ctx, c.Resume, func(r *ledger.Run) error {
			r.State, r.Limits = ledger.Running, c.Limits
			return nil
		})
		if err != nil {
			return nil, err
		}
		token, err := g.Add(ctx, c.Resume, c.Allow)
		return map[string]string{"token": token}, err
	case c.End != "":
		g.End(c.End)
		return map[string]string{}, nil
	case c.Get != "":
		return records.Get(ctx, c.Get)
	}
	type arrival struct {
		Path, Run, Model string
		Usage            map[string]any
		// WithToken is true if the run token arrived too. It never should.
		WithToken bool
	}
	all := []arrival{}
	for _, q := range model.Seen() {
		all = append(all, arrival{q.Path, q.Run, q.Model, q.Usage,
			strings.Contains(fmt.Sprint(q.Header), "bhr_") || q.Header.Get(gateway.TokenHeader) != ""})
	}
	return all, nil
}
