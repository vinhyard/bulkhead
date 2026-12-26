// Package daemon is the long-running half of Bulkhead. It owns the engine, the
// run records, the gateway and the runs; the broker will listen from here too.
//
// Other programs of the same user reach it through a socket in the state folder.
// A guest cannot: it reaches one port of the Mac, which is the gateway's.
package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/image"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/run"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

// Options say what a daemon runs with.
type Options struct {
	Engine string
	// State is the folder that holds everything the daemon keeps.
	State string
	// Port is where the gateway listens. It listens on this Mac's own address
	// only; the engine brings the guests' requests there.
	Port int
	// Exactly one of Key and PlanToken is set; see gateway.Config.
	Key, PlanToken string
	// Day is the most all runs together may spend in a day.
	Day ledger.MicroUSD

	// The rest is for checks, which put a stand-in in the place of each. Empty
	// means the real one.

	// Upstream is the model's address.
	Upstream string
	// Image and Forwarding are as in run.Runner.
	Image      func(context.Context) (string, error)
	Forwarding func() (bool, error)
}

// GatewayLog is where a daemon with this state folder keeps the gateway's log.
func GatewayLog(state string) string { return filepath.Join(state, "gateway") }

func socket(state string) string { return filepath.Join(state, "daemon.sock") }

// Run opens the engine, the run records and the gateway, ends what a killed
// daemon left, and serves until ctx ends. Then it ends the run that is going on,
// deletes its guest and closes everything. It returns nil for that ordinary end.
func Run(ctx context.Context, engines engine.Set, o Options, out io.Writer) (err error) {
	state := o.State
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	lock, err := lock(state)
	if err != nil {
		return err
	}
	defer lock.Close()
	records, err := ledger.Open(workspace.Records(state))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, records.Close()) }()
	guests, err := engines.Open(ctx, o.Engine, engine.Options{StateDir: filepath.Join(state, "engine")})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, guests.Close()) }()
	if o.Upstream == "" {
		o.Upstream = gateway.Anthropic
	}
	model, err := gateway.Open(ctx, gateway.Config{Dir: GatewayLog(state), Ledger: records,
		Upstream: o.Upstream, Key: o.Key, PlanToken: o.PlanToken, Day: o.Day})
	if err != nil {
		return err
	}
	port, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", o.Port))
	if err != nil {
		return errors.Join(err, model.Close())
	}
	// The gateway goes on for a moment after ctx: the run that is going on ends
	// first, and its last requests are still charged.
	serving, stopServing := context.WithCancel(context.WithoutCancel(ctx))
	served := make(chan error, 1)
	go func() { served <- model.Serve(serving, port) }()
	defer func() {
		stopServing()
		err = errors.Join(err, <-served)
	}()

	runner := &run.Runner{Engine: guests, Name: o.Engine, Records: records, Gateway: model,
		Port: port.Addr().(*net.TCPAddr).Port, PlanToken: o.PlanToken, State: state, Image: o.Image, Forwarding: o.Forwarding}
	if runner.Image == nil {
		runner.Image = func(ctx context.Context) (string, error) {
			return image.Build(ctx, filepath.Join(state, "cache"), nil)
		}
	}
	if runner.Forwarding == nil {
		runner.Forwarding = run.Forwarding
	}
	if err := runner.Recover(ctx); err != nil {
		return fmt.Errorf("end the runs of an earlier daemon: %w", err)
	}
	return serve(ctx, state, runner, served, func() {
		fmt.Fprintf(out, "bulkhead daemon ready, engine %s, gateway on %s\n", o.Engine, port.Addr())
	})
}

// lock makes this the only daemon of a state folder until the file is closed,
// which also happens when the daemon is killed.
func lock(state string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(state, "daemon.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("another daemon uses the state folder %s: %w", state, err), file.Close())
	}
	return file, nil
}

// serve takes requests until ctx or the gateway ends, and then waits until the
// run that is going on has ended.
func serve(ctx context.Context, state string, runner *run.Runner, gatewayEnded chan error, ready func()) error {
	// The daemon that made this one is gone, or it would hold the lock.
	if err := os.RemoveAll(socket(state)); err != nil {
		return err
	}
	l, err := net.Listen("unix", socket(state))
	if err != nil {
		return err
	}
	if err := os.Chmod(socket(state), 0o600); err != nil {
		return errors.Join(err, l.Close())
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /run", func(w http.ResponseWriter, q *http.Request) { start(w, q, runner) })
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(l) }()
	ready()
	select {
	case <-ctx.Done():
	case err = <-ended:
	case err = <-gatewayEnded:
		gatewayEnded <- nil
		err = errors.Join(errors.New("the gateway ended"), err)
	}
	stop()
	last, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return errors.Join(err, server.Shutdown(last))
}

// event is one line of the daemon's answer to a run request. The last one holds
// the run's record, an error or both.
type event struct {
	News  string      `json:"news,omitempty"`
	Run   *ledger.Run `json:"run,omitempty"`
	Error string      `json:"error,omitempty"`
}

// start does one run. When the program that asked goes away, the run ends.
func start(w http.ResponseWriter, q *http.Request, runner *run.Runner) {
	var asked run.Request
	if err := json.NewDecoder(http.MaxBytesReader(w, q.Body, 8<<20)).Decode(&asked); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	send := func(e event) {
		if json.NewEncoder(w).Encode(e) == nil {
			http.NewResponseController(w).Flush()
		}
	}
	record, err := runner.Run(q.Context(), asked, func(news string) { send(event{News: news}) })
	last := event{}
	if record.ID != "" {
		last.Run = &record
	}
	if err != nil {
		last.Error = err.Error()
	}
	send(last)
}

// Start has the daemon of a state folder do one run, and waits for its end. The
// run ends early, and its guest is deleted, when ctx ends or this program does.
// See run.Runner.Run for the rest.
func Start(ctx context.Context, state string, asked run.Request, say func(string)) (ledger.Run, error) {
	body, err := json.Marshal(asked)
	if err != nil {
		return ledger.Run{}, err
	}
	q, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon/run", bytes.NewReader(body))
	if err != nil {
		return ledger.Run{}, err
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket(state))
	}}}
	defer client.CloseIdleConnections()
	r, err := client.Do(q)
	if dial := new(net.OpError); errors.As(err, &dial) && dial.Op == "dial" {
		return ledger.Run{}, fmt.Errorf("no daemon runs with the state folder %s; start one with bulkhead daemon", state)
	} else if err != nil {
		return ledger.Run{}, err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		said, _ := io.ReadAll(io.LimitReader(r.Body, 1000))
		return ledger.Run{}, fmt.Errorf("the daemon answered %s: %s", r.Status, bytes.TrimSpace(said))
	}
	for in := json.NewDecoder(bufio.NewReader(r.Body)); ; {
		var e event
		if err := in.Decode(&e); err != nil {
			if ctx.Err() != nil {
				return ledger.Run{}, errors.New("interrupted; the daemon is deleting the guest")
			}
			return ledger.Run{}, fmt.Errorf("the daemon ended during the run: %w", err)
		}
		if e.Run == nil && e.Error == "" {
			say(e.News)
			continue
		}
		if e.Run == nil {
			e.Run = &ledger.Run{}
		}
		if e.Error != "" {
			return *e.Run, errors.New(e.Error)
		}
		return *e.Run, nil
	}
}
