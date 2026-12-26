package enginetest_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/enginetest"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
)

// second is another engine, sharing nothing with the stand-in: its guests are
// maps, and what outlives the engine is kept in the test, not in StateDir.
type second struct {
	guests map[string]*mapGuest
	watch  func(engine.Traffic) error
}

type mapGuest struct {
	files map[string]string // guest path to contents
	links map[string]bool   // guest paths of links and folders
	off   chan struct{}     // closed when the guest stops; nil while it is stopped
	// limits are the guest's network limits.
	limits engine.Network
}

func (g *mapGuest) stop() {
	if g.off != nil {
		close(g.off)
		g.off = nil
	}
}

func openSecond() engine.Factory {
	guests := map[string]*mapGuest{}
	return func(_ context.Context, o engine.Options) (engine.Engine, error) { return &second{guests, o.Watch}, nil }
}

func (*second) HostName() string { return "mac.second.internal" }

func (*second) HasInterface() bool { return true }

func (s *second) busy() bool {
	for _, g := range s.guests {
		if g.off != nil {
			return true
		}
	}
	return false
}

func (s *second) Create(_ context.Context, spec engine.Spec) error {
	if err := spec.Validate(s.HostName()); err != nil {
		return err
	}
	if s.guests[spec.Name] != nil {
		return engine.ErrExists
	}
	if s.busy() {
		return engine.ErrBusy
	}
	s.guests[spec.Name] = &mapGuest{files: map[string]string{}, links: map[string]bool{}, off: make(chan struct{}), limits: spec.Network}
	return nil
}

func (s *second) Start(_ context.Context, name string) error {
	g := s.guests[name]
	switch {
	case g == nil:
		return engine.ErrNotFound
	case g.off != nil:
		return nil
	case s.busy():
		return engine.ErrBusy
	}
	g.off = make(chan struct{})
	return nil
}

func (s *second) running(name string) (*mapGuest, error) {
	g := s.guests[name]
	if g == nil {
		return nil, engine.ErrNotFound
	}
	if g.off == nil {
		return nil, engine.ErrNotRunning
	}
	return g, nil
}

func (s *second) Exec(ctx context.Context, name string, c engine.Command) (int, error) {
	g, err := s.running(name)
	if err != nil {
		return 0, err
	}
	input, err := c.Input()
	if err != nil {
		return 0, err
	}
	switch c.Args[0] {
	case "false":
		return 1, nil
	case "request":
		if s.request(name, g.limits, c.Args[1], c.Args[2], c.Args[3], c.Args[4]) {
			return 0, nil
		}
		return 1, nil
	case "tail":
		off := g.off
		if _, err := io.WriteString(c.Stdout, g.files[c.Args[2]]); err != nil {
			return 0, err
		}
		select {
		case <-off:
			return 0, engine.ErrNotRunning
		case <-ctx.Done():
			g.stop()
			return 0, ctx.Err()
		}
	}
	if len(c.Args) > 1 {
		text, there := g.files[c.Args[1]]
		if !there {
			return 1, nil
		}
		input = []byte(text)
	}
	if c.Stdout != nil {
		_, err = c.Stdout.Write(input)
	}
	return 0, err
}

func (s *second) CopyIn(_ context.Context, name, macPath, guestPath string) error {
	g, err := s.running(name)
	if err != nil {
		return err
	}
	if _, there := g.files[guestPath]; there || g.links[guestPath] {
		return engine.ErrInvalid
	}
	return filepath.WalkDir(macPath, func(from string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		to := guestPath + strings.TrimPrefix(from, macPath)
		if !d.Type().IsRegular() {
			g.links[to] = true
			return nil
		}
		data, err := os.ReadFile(from)
		g.files[to] = string(data)
		return err
	})
}

func (s *second) CopyOut(_ context.Context, name, guestPath string, w io.Writer, limit int64) error {
	g, err := s.running(name)
	if err != nil {
		return err
	}
	data, ok := g.files[guestPath]
	switch {
	case g.links[guestPath]:
		return engine.ErrInvalid
	case !ok:
		return fs.ErrNotExist
	case int64(len(data)) > limit:
		return engine.ErrTooLarge
	}
	_, err = io.WriteString(w, data)
	return err
}

func (s *second) Stop(_ context.Context, name string) error {
	if s.guests[name] == nil {
		return engine.ErrNotFound
	}
	s.guests[name].stop()
	return nil
}

func (s *second) Delete(_ context.Context, name string) error {
	if g := s.guests[name]; g != nil {
		g.stop()
		delete(s.guests, name)
	}
	return nil
}

func (s *second) Close() error {
	for _, g := range s.guests {
		g.stop()
	}
	return nil
}

func (s *second) SetNetwork(ctx context.Context, name string, n engine.Network) error {
	if s.guests[name] == nil {
		return engine.ErrNotFound
	}
	if err := n.Validate(s.HostName()); err != nil {
		return err
	}
	if ctx.Err() != nil {
		s.guests[name].stop()
		return ctx.Err()
	}
	s.guests[name].limits = n
	return nil
}

func (s *second) request(guest string, n engine.Network, method, host, path, body string) bool {
	t := engine.Traffic{Guest: guest, Method: method, Host: host, Port: 443, Path: path, Refused: "no"}
	for _, e := range n.Allow {
		if e.Host != host {
			continue
		}
		if (method == "GET" || method == "HEAD") && body == "" || slices.Contains(e.Actions, engine.Action{Method: method, Path: path}) {
			t.Refused = ""
		}
	}
	return s.watch(t) == nil && t.Refused == ""
}

func request(method, host, path, body string) []string {
	return []string{"request", method, host, path, body}
}

func check(t *testing.T, open engine.Factory) error {
	spec := engine.Spec{Name: "guest", Image: "none", Main: []string{"sleep", "infinity"}, CPUs: 2, MemoryMiB: 2048}
	return enginetest.Check(t.Context(), enginetest.Subject{Open: open, Spec: spec, Folder: "/sandbox",
		Site: "docs.example.com", OtherSite: "example.org", Request: request}, t.TempDir())
}

// Goal: a second engine can be added without changing any caller. Check is the
// caller here: the stand-in passes through the same one. The engine is one line
// in a Set and picked by its name, as in the program.
func TestASecondEngineNeedsNoChangeInItsCaller(t *testing.T) {
	engines := engine.Set{
		"stand-in": standin.Open,
		"second":   openSecond(),
	}
	err := check(t, func(ctx context.Context, o engine.Options) (engine.Engine, error) {
		return engines.Open(ctx, "second", o)
	})
	if err != nil {
		t.Error(err)
	}
}

// Each of these engines breaks one rule. A caller could not trust the
// next engine if Check let any of them through.

type cutsInput struct {
	engine.Engine
	at int64
}

func (e cutsInput) Exec(ctx context.Context, name string, c engine.Command) (int, error) {
	if c.Stdin != nil {
		data, _ := io.ReadAll(io.LimitReader(c.Stdin, e.at))
		c.Stdin = bytes.NewReader(data)
	}
	return e.Engine.Exec(ctx, name, c)
}

// hidesStop calls a command that Stop cut short a success.
type hidesStop struct{ engine.Engine }

func (e hidesStop) Exec(ctx context.Context, name string, c engine.Command) (int, error) {
	status, err := e.Engine.Exec(ctx, name, c)
	if c.Args[0] == "tail" {
		err = nil
	}
	return status, err
}

// leavesCommand lets a command go on in the guest whose caller has gone.
type leavesCommand struct{ engine.Engine }

func (e leavesCommand) Exec(ctx context.Context, name string, c engine.Command) (status int, err error) {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		status, err = e.Engine.Exec(context.WithoutCancel(ctx), name, c)
	}()
	select {
	case <-ended:
		return status, err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// oneCommand takes no command while another one runs.
type oneCommand struct {
	engine.Engine
	busy *atomic.Bool
}

func (e oneCommand) Exec(ctx context.Context, name string, c engine.Command) (int, error) {
	if !e.busy.CompareAndSwap(false, true) {
		return 0, errors.New("a command is running")
	}
	defer e.busy.Store(false)
	return e.Engine.Exec(ctx, name, c)
}

// mountsTheMac has the Mac's files in its guests, at the paths they have there.
type mountsTheMac struct{ engine.Engine }

func (e mountsTheMac) Exec(ctx context.Context, name string, c engine.Command) (int, error) {
	if c.Args[0] == "cat" && len(c.Args) > 1 {
		if data, err := os.ReadFile(c.Args[1]); err == nil {
			_, err = c.Stdout.Write(data)
			return 0, err
		}
	}
	return e.Engine.Exec(ctx, name, c)
}

type losesFiles struct{ engine.Engine }

func (e losesFiles) Stop(ctx context.Context, name string) error {
	if g := e.Engine.(*second).guests[name]; g != nil {
		clear(g.files)
	}
	return e.Engine.Stop(ctx, name)
}

type opensTheMac struct{ engine.Engine }

func (e opensTheMac) SetNetwork(ctx context.Context, name string, n engine.Network) error {
	if len(n.Allow) == 1 && n.Allow[0].Host == e.HostName() {
		return nil
	}
	return e.Engine.SetNetwork(ctx, name, n)
}

// limitsOnlyRunning cannot change the limits of a guest before it starts again.
type limitsOnlyRunning struct{ engine.Engine }

func (e limitsOnlyRunning) SetNetwork(ctx context.Context, name string, n engine.Network) error {
	if g := e.Engine.(*second).guests[name]; g != nil && g.off == nil {
		return engine.ErrNotRunning
	}
	return e.Engine.SetNetwork(ctx, name, n)
}

// goesOnUnlimited lets a guest go on when a change of its limits failed.
type goesOnUnlimited struct{ engine.Engine }

func (e goesOnUnlimited) SetNetwork(ctx context.Context, name string, n engine.Network) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return e.Engine.SetNetwork(ctx, name, n)
}

type runsTwo struct{ engine.Engine }

func (e runsTwo) Create(ctx context.Context, spec engine.Spec) error {
	one := e.Engine.(*second).guests["check-one"]
	if one != nil && one.off != nil && spec.Name != "check-one" {
		off := one.off
		one.off = nil
		defer func() { one.off = off }()
	}
	return e.Engine.Create(ctx, spec)
}

// opensTheSite lets every request to an allowed website out, as a policy that
// names hosts only does.
type opensTheSite struct{ engine.Engine }

func (e opensTheSite) Exec(ctx context.Context, name string, c engine.Command) (int, error) {
	if c.Args[0] == "request" && c.Args[2] == "docs.example.com" {
		return 0, nil
	}
	return e.Engine.Exec(ctx, name, c)
}

// watched is an engine whose Watch is not the caller's.
func watched(change func(watch func(engine.Traffic) error, t engine.Traffic) error) func(engine.Engine) engine.Engine {
	return func(e engine.Engine) engine.Engine {
		watch := e.(*second).watch
		e.(*second).watch = func(t engine.Traffic) error { return change(watch, t) }
		return e
	}
}

func TestCheckNamesTheRuleAnEngineBreaks(t *testing.T) {
	for _, broken := range []struct {
		wrap func(engine.Engine) engine.Engine
		says string
	}{
		{func(e engine.Engine) engine.Engine { return cutsInput{e, 4 << 20} }, "4 MiB and one byte of input"},
		{func(e engine.Engine) engine.Engine { return cutsInput{e, 4<<20 - 1} }, "cat exactly 4 MiB"},
		{func(e engine.Engine) engine.Engine { return hidesStop{e} }, "a command running during stop"},
		{func(e engine.Engine) engine.Engine { return leavesCommand{e} }, "run a command after one was cut off by its context"},
		{func(e engine.Engine) engine.Engine { return oneCommand{e, new(atomic.Bool)} }, "beside a running command: a second command got"},
		{func(e engine.Engine) engine.Engine { return mountsTheMac{e} }, "read a file of the Mac by its path there"},
		{func(e engine.Engine) engine.Engine { return losesFiles{e} }, "after stop and start"},
		{func(e engine.Engine) engine.Engine { return opensTheMac{e} }, "allow {Host:mac.second.internal Port:22"},
		{func(e engine.Engine) engine.Engine { return limitsOnlyRunning{e} }, "change a stopped guest's limits"},
		{func(e engine.Engine) engine.Engine { return goesOnUnlimited{e} }, "run a command after a change of limits failed"},
		{func(e engine.Engine) engine.Engine { return runsTwo{e} }, "create a second guest beside a running one"},
		{func(e engine.Engine) engine.Engine { return opensTheSite{e} }, "GET docs.example.com/upload went out against the guest's limits"},
		{watched(func(watch func(engine.Traffic) error, t engine.Traffic) error { watch(t); return nil }), "a GET went out although Watch refused it"},
		{watched(func(watch func(engine.Traffic) error, t engine.Traffic) error {
			if t.Refused != "" {
				return nil
			}
			return watch(t)
		}), "Watch heard 0 times that POST docs.example.com/ was refused"},
		{watched(func(watch func(engine.Traffic) error, t engine.Traffic) error {
			t.Path, _, _ = strings.Cut(t.Path, "?")
			return watch(t)
		}), "an allowed GET did not go out, or Watch did not hear of it first"},
	} {
		open := openSecond()
		err := check(t, func(ctx context.Context, o engine.Options) (engine.Engine, error) {
			e, err := open(ctx, o)
			return broken.wrap(e), err
		})
		if err == nil || !strings.Contains(err.Error(), broken.says) {
			t.Errorf("want a report of %q, got: %v", broken.says, err)
		}
	}
}

type cannotCreate struct {
	engine.Engine
	closed *bool
}

func (cannotCreate) Create(context.Context, engine.Spec) error { return errors.New("no room") }

func (e cannotCreate) Close() error {
	*e.closed = true
	return e.Engine.Close()
}

// Bug: a check that ended early left the engine open, with any program it had
// started still running on the Mac.
func TestCheckClosesAnEngineThatCannotCreate(t *testing.T) {
	open, closed := openSecond(), false
	err := check(t, func(ctx context.Context, o engine.Options) (engine.Engine, error) {
		e, err := open(ctx, o)
		return cannotCreate{e, &closed}, err
	})
	if err == nil || !strings.Contains(err.Error(), "create: no room") {
		t.Errorf("want a report of the failed create, got: %v", err)
	}
	if !closed {
		t.Error("the engine was left open")
	}
}
