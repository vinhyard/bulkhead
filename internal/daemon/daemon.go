// Package daemon is the long-running half of Bulkhead. It owns the engine, the
// run records, the gateway, the runs and what they ask of the owner.
//
// Other programs of the same user reach it through a socket in the state folder,
// and that is where the owner decides. A guest cannot: it reaches one port of the
// Mac, which is the gateway's.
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

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/image"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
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
	// Image, Forwarding, Keep and Taking are as in run.Runner.
	Image      func(context.Context) (string, error)
	Forwarding func() (bool, error)
	Keep       time.Duration
	Taking     time.Duration
	// Tools are the definitions of the guests' tools, as broker.Definitions.
	Tools []byte
}

// GatewayLog is where a daemon with this state folder keeps the gateway's log.
func GatewayLog(state string) string { return filepath.Join(state, "gateway") }

func socket(state string) string { return filepath.Join(state, "daemon.sock") }

// Run opens the engine, the run records and the gateway, ends what a killed
// daemon left, and serves until ctx ends. Then it ends the run that is going on,
// deletes its guest and closes everything. The guests of stopped runs stay, shut
// down, for the next daemon. It returns nil for that ordinary end.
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
	if o.Tools == nil {
		o.Tools = broker.Definitions
	}
	tools, err := broker.OpenTools(filepath.Join(state, "tools.json"), o.Tools)
	if err != nil {
		return err
	}
	// The runner logs what guests do on the network, so the engine needs it first.
	// It is whole before there is a run, and until then it takes no traffic.
	runner := &run.Runner{Name: o.Engine, Records: records, PlanToken: o.PlanToken, State: state, Keep: o.Keep, Taking: o.Taking,
		Tools: tools, Image: o.Image, Forwarding: o.Forwarding}
	guests, err := engines.Open(ctx, o.Engine, engine.Options{StateDir: filepath.Join(state, "engine"), Watch: runner.Watch})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, guests.Close()) }()
	if o.Upstream == "" {
		o.Upstream = gateway.Anthropic
	}
	model, err := gateway.Open(ctx, gateway.Config{Dir: GatewayLog(state), Ledger: records,
		Upstream: o.Upstream, Key: o.Key, PlanToken: o.PlanToken, Day: o.Day, Narrow: runner.Narrow,
		Tools: (&broker.Server{Tools: tools, Do: runner.Call}).Serve})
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

	runner.Engine, runner.Gateway, runner.Port = guests, model, port.Addr().(*net.TCPAddr).Port
	if runner.Keep == 0 {
		runner.Keep = run.Kept
	}
	if runner.Taking == 0 {
		runner.Taking = run.Taking
	}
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
	tidied := make(chan struct{})
	go func() {
		defer close(tidied)
		tidy(serving, runner, out)
	}()
	defer func() {
		stopServing()
		<-tidied
	}()
	return serve(ctx, state, runner, served, func() {
		says := fmt.Sprintf("bulkhead daemon ready, engine %s, gateway on %s\n", o.Engine, port.Addr())
		for _, q := range tools.Changed() {
			says += q.Headline() + "; see: bulkhead asks\n"
		}
		io.WriteString(out, says)
	})
}

// tidy deletes the guests whose time is over, until ctx ends. It looks at the
// clock again and again, because a timer stands still while the Mac sleeps.
func tidy(ctx context.Context, runner *run.Runner, out io.Writer) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(time.Minute, runner.Keep)):
		}
		if err := runner.Tidy(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(out, "a stopped run could not be ended: %v\n", err)
		}
	}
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
	mux.HandleFunc("POST /run", func(w http.ResponseWriter, q *http.Request) {
		answer(w, q, func(asked run.Request, say func(string)) (ledger.Run, error) {
			return runner.Run(ctx, q.Context(), asked, say)
		})
	})
	mux.HandleFunc("POST /resume", func(w http.ResponseWriter, q *http.Request) {
		answer(w, q, func(asked run.Resume, say func(string)) (ledger.Run, error) {
			return runner.Resume(ctx, q.Context(), asked, say)
		})
	})
	mux.HandleFunc("POST /kill", func(w http.ResponseWriter, q *http.Request) {
		answer(w, q, func(id string, _ func(string)) (ledger.Run, error) {
			// Once asked, it is done, whether or not anybody waits for it.
			return runner.Kill(context.WithoutCancel(ctx), id)
		})
	})
	mux.HandleFunc("GET /day", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(runner.Gateway.Today())
	})
	mux.HandleFunc("GET /asks", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(runner.Asks())
	})
	mux.HandleFunc("POST /decide", func(w http.ResponseWriter, q *http.Request) {
		var verdict run.Verdict
		err := json.NewDecoder(http.MaxBytesReader(w, q.Body, 1<<20)).Decode(&verdict)
		var said string
		if err == nil {
			said, err = runner.Decide(q.Context(), verdict)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		io.WriteString(w, said)
	})
	mux.HandleFunc("POST /profile", func(w http.ResponseWriter, q *http.Request) {
		var asked change
		err := json.NewDecoder(http.MaxBytesReader(w, q.Body, 1<<20)).Decode(&asked)
		if err == nil {
			err = runner.Change(q.Context(), asked.Run, asked.Rules)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	})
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

// change asks for other rules for a live run.
type change struct {
	Run   string
	Rules policy.Rules
}

// event is one line of the daemon's answer to a request about a run. The last one
// holds the run's record, an error or both.
type event struct {
	News  string      `json:"news,omitempty"`
	Run   *ledger.Run `json:"run,omitempty"`
	Error string      `json:"error,omitempty"`
}

// answer reads what is asked, does it, and sends events meanwhile.
func answer[Asked any](w http.ResponseWriter, q *http.Request, do func(Asked, func(string)) (ledger.Run, error)) {
	var asked Asked
	if err := json.NewDecoder(http.MaxBytesReader(w, q.Body, 8<<20)).Decode(&asked); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	send := func(e event) {
		if json.NewEncoder(w).Encode(e) == nil {
			http.NewResponseController(w).Flush()
		}
	}
	record, err := do(asked, func(news string) { send(event{News: news}) })
	last := event{}
	if record.ID != "" {
		last.Run = &record
	}
	if err != nil {
		last.Error = err.Error()
	}
	send(last)
}

// Start has the daemon of a state folder do one run, and waits until it is over or
// stopped. When ctx ends or this program does, the daemon stops the run. See
// run.Runner.Run for the rest.
func Start(ctx context.Context, state string, asked run.Request, say func(string)) (ledger.Run, error) {
	return ask(ctx, state, "/run", asked, say)
}

// Resume has a stopped run go on, and is otherwise like Start.
func Resume(ctx context.Context, state string, asked run.Resume, say func(string)) (ledger.Run, error) {
	return ask(ctx, state, "/resume", asked, say)
}

// Kill stops a run, or ends one that is stopped. See run.Runner.Kill.
func Kill(ctx context.Context, state, id string) (ledger.Run, error) {
	return ask(ctx, state, "/kill", id, func(string) {})
}

// Today is what all runs of a state folder have used of the day's limit.
func Today(ctx context.Context, state string) (gateway.Day, error) {
	r, err := call(ctx, state, http.MethodGet, "/day", nil)
	if err != nil {
		return gateway.Day{}, err
	}
	defer r.Body.Close()
	var day gateway.Day
	return day, json.NewDecoder(r.Body).Decode(&day)
}

// Asks lists what waits for the owner.
func Asks(ctx context.Context, state string) ([]broker.Request, error) {
	r, err := call(ctx, state, http.MethodGet, "/asks", nil)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	var all []broker.Request
	return all, json.NewDecoder(r.Body).Decode(&all)
}

// Decide tells the daemon the owner's verdict on one request, and returns what came
// of it.
func Decide(ctx context.Context, state string, verdict run.Verdict) (string, error) {
	body, err := json.Marshal(verdict)
	if err != nil {
		return "", err
	}
	r, err := call(ctx, state, http.MethodPost, "/decide", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	said, err := io.ReadAll(r.Body)
	return string(said), err
}

// ErrNoDaemon means that no daemon runs with the state folder.
var ErrNoDaemon = errors.New("no daemon runs")

// call sends one request to the daemon.
func call(ctx context.Context, state, method, path string, body io.Reader) (*http.Response, error) {
	q, err := http.NewRequestWithContext(ctx, method, "http://daemon"+path, body)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket(state))
	}}}
	r, err := client.Do(q)
	if dial := new(net.OpError); errors.As(err, &dial) && dial.Op == "dial" {
		return nil, fmt.Errorf("%w with the state folder %s; start one with bulkhead daemon", ErrNoDaemon, state)
	} else if err != nil {
		return nil, err
	}
	if r.StatusCode != http.StatusOK {
		defer r.Body.Close()
		said, _ := io.ReadAll(io.LimitReader(r.Body, 1000))
		return nil, fmt.Errorf("the daemon answered %s: %s", r.Status, bytes.TrimSpace(said))
	}
	return r, nil
}

// Change puts a live run on other rules.
func Change(ctx context.Context, state, run string, rules policy.Rules) error {
	body, err := json.Marshal(change{run, rules})
	if err != nil {
		return err
	}
	r, err := call(ctx, state, http.MethodPost, "/profile", bytes.NewReader(body))
	if err != nil {
		return err
	}
	return r.Body.Close()
}

// ask sends the daemon a request that events answer.
func ask(ctx context.Context, state, path string, asked any, say func(string)) (ledger.Run, error) {
	body, err := json.Marshal(asked)
	if err != nil {
		return ledger.Run{}, err
	}
	r, err := call(ctx, state, http.MethodPost, path, bytes.NewReader(body))
	if err != nil {
		return ledger.Run{}, err
	}
	defer r.Body.Close()
	for in := json.NewDecoder(bufio.NewReader(r.Body)); ; {
		var e event
		if err := in.Decode(&e); err != nil {
			if ctx.Err() != nil {
				return ledger.Run{}, errors.New("interrupted; the daemon stops the run, and bulkhead ps shows when it has")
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
