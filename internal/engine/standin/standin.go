// Package standin is an engine with no VM, so that everything above the engine
// can be tested on a machine that cannot start one.
//
// A guest is a folder. A command is a Go function the test supplies: the
// stand-in never starts a program, because a folder walls nothing in. It keeps
// every rule of package engine but proves nothing about a real wall; only
// vmcheck does that.
package standin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// HostName is the name guests of this engine use for the Mac.
const HostName = "host.stand-in.internal"

// Program acts as one program in a guest and returns its exit status. The
// command's Stdin, Stdout and Stderr are never nil. It must return soon after
// ctx ends, which is how stopping the guest ends it.
type Program func(ctx context.Context, guest *Guest, command engine.Command) int

// Guest is what a Program sees of the guest it runs in.
type Guest struct {
	// Files is the guest's file system, with "." as its root folder. A path or
	// link that leaves it fails.
	Files   *os.Root
	name    string
	watch   func(engine.Traffic) error
	network func() (limits engine.Network, running bool)
}

// Allowed reports whether the guest's network limits let a request through now,
// and tells of it as an engine must. A path may have a query. A stopped guest
// reaches nothing.
func (g *Guest) Allowed(method, host string, port int, path string, body bool) bool {
	n, running := g.network()
	if !running {
		return false
	}
	if host == HostName && n.GatewayPort != 0 && port == n.GatewayPort {
		return true
	}
	t := engine.Traffic{Guest: g.name, Time: time.Now(), Method: method, Host: host, Port: port, Path: path}
	if !allows(n, method, host, port, path, body) {
		t.Refused = "not in the guest's limits"
		g.watch(t)
		return false
	}
	return g.watch(t) == nil
}

func allows(n engine.Network, method, host string, port int, path string, body bool) bool {
	plain, _, _ := strings.Cut(path, "?")
	return slices.ContainsFunc(n.Allow, func(e engine.Endpoint) bool {
		return e.Host == host && e.Port == port &&
			((method == "GET" || method == "HEAD") && !body || slices.Contains(e.Actions, engine.Action{Method: method, Path: plain}))
	})
}

// Engine is the stand-in engine.
type Engine struct {
	dir      string
	programs map[string]Program
	watch    func(engine.Traffic) error

	mu     sync.Mutex
	guests map[string]*guest
}

// A guest's folder holds its file system and its state. While it is made or
// deleted its name ends in half, which no guest's name can, so what a killed
// daemon left is told apart from a guest and from somebody else's folder.
const (
	filesDir  = "files"
	stateFile = "state.json"
	half      = ".half-guest"
)

type guest struct {
	dir   string
	files *os.Root
	state state
	boot  *boot // nil while the guest is stopped
}

// state is what an engine opened again must still know.
type state struct {
	Running bool
	Network engine.Network
}

// boot is one stretch of a guest running.
type boot struct {
	ctx      context.Context
	halt     context.CancelFunc
	commands sync.WaitGroup
}

// set stores s, and starts the guest if s says so. Halting a guest is left to
// the caller, which must not wait for its commands with Engine.mu held.
func (g *guest) set(s state) error {
	if err := save(g.dir, s); err != nil {
		return err
	}
	g.state = s
	if s.Running && g.boot == nil {
		ctx, halt := context.WithCancel(context.Background())
		g.boot = &boot{ctx: ctx, halt: halt}
	}
	return nil
}

func save(dir string, s state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// Renamed into place, so a killed daemon never leaves half a state.
	path := filepath.Join(dir, stateFile)
	if err := os.WriteFile(path+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// halt ends the guest's commands, and returns a function that waits for them.
// Commands ask the engine for their limits, so call that one without Engine.mu.
func (g *guest) halt() (wait func()) {
	b := g.boot
	if b == nil {
		return func() {}
	}
	g.boot = nil
	b.halt()
	return b.commands.Wait
}

// Open opens a stand-in whose guests have no programs.
func Open(ctx context.Context, options engine.Options) (engine.Engine, error) {
	return New(options, nil)
}

// New opens a stand-in whose guests have the given programs, by name.
func New(options engine.Options, programs map[string]Program) (*Engine, error) {
	if err := os.MkdirAll(options.StateDir, 0o700); err != nil {
		return nil, err
	}
	e := &Engine{dir: options.StateDir, programs: programs, guests: map[string]*guest{}, watch: options.Watch}
	if e.watch == nil {
		e.watch = func(engine.Traffic) error { return nil }
	}
	// Folders already here are the guests of an engine that was closed or killed.
	left, err := os.ReadDir(options.StateDir)
	if err != nil {
		return nil, err
	}
	for _, entry := range left {
		dir := filepath.Join(options.StateDir, entry.Name())
		if strings.HasSuffix(dir, half) {
			if err := os.RemoveAll(dir); err != nil {
				return nil, err
			}
			continue
		}
		g, err := reopen(dir)
		if err != nil {
			return nil, fmt.Errorf("cannot open %s as a guest: %w", dir, err)
		}
		e.guests[entry.Name()] = g
	}
	return e, nil
}

func reopen(dir string) (*guest, error) {
	data, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return nil, err
	}
	var s state
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return openGuest(dir, s)
}

// makeGuest fills the folder dir+half and renames it to dir. It opens the guest
// only then, because an os.Root keeps the name it was opened by and programs use
// that name.
func makeGuest(dir string, s state) (*guest, error) {
	if err := os.Mkdir(filepath.Join(dir+half, filesDir), 0o700); err != nil {
		return nil, err
	}
	if err := save(dir+half, s); err != nil {
		return nil, err
	}
	if err := os.Rename(dir+half, dir); err != nil {
		return nil, err
	}
	return openGuest(dir, s)
}

func openGuest(dir string, s state) (*guest, error) {
	files, err := os.OpenRoot(filepath.Join(dir, filesDir))
	if err != nil {
		return nil, err
	}
	g := &guest{dir: dir, files: files}
	if err := g.set(s); err != nil {
		return nil, errors.Join(err, files.Close())
	}
	return g, nil
}

// HostName implements engine.Engine.
func (e *Engine) HostName() string { return HostName }

// HasInterface implements engine.Engine. These guests have no network at all.
func (e *Engine) HasInterface() bool { return false }

// Create implements engine.Engine.
func (e *Engine) Create(ctx context.Context, spec engine.Spec) error {
	if err := spec.Validate(HostName); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.guests[spec.Name] != nil {
		return fmt.Errorf("%s: %w", spec.Name, engine.ErrExists)
	}
	if err := e.free(); err != nil {
		return err
	}
	dir := filepath.Join(e.dir, spec.Name)
	// Delete works without e.mu. Until it is done, an earlier guest of this name
	// has one of these two folders.
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(fmt.Errorf("%s is still there", dir), err)
	}
	if err := os.Mkdir(dir+half, 0o700); err != nil {
		return err
	}
	g, err := makeGuest(dir, state{Running: true, Network: clone(spec.Network)})
	if err != nil {
		return errors.Join(err, os.RemoveAll(dir+half), os.RemoveAll(dir))
	}
	e.guests[spec.Name] = g
	return nil
}

// Start implements engine.Engine.
func (e *Engine) Start(ctx context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	g, err := e.find(name)
	if err != nil || g.boot != nil {
		return err
	}
	if err := e.free(); err != nil {
		return err
	}
	return g.set(state{Running: true, Network: g.state.Network})
}

// Exec implements engine.Engine.
func (e *Engine) Exec(ctx context.Context, name string, command engine.Command) (int, error) {
	if len(command.Args) == 0 {
		return 0, fmt.Errorf("%w: no command", engine.ErrInvalid)
	}
	if _, err := e.findRunning(name); err != nil {
		return 0, err
	}
	input, err := command.Input()
	if err != nil {
		return 0, err
	}
	program := e.programs[command.Args[0]]
	if program == nil {
		// 127 is what a shell answers for a program that is not there.
		return 127, nil
	}
	command.Stdin = bytes.NewReader(input)
	if command.Stdout == nil {
		command.Stdout = io.Discard
	}
	if command.Stderr == nil {
		command.Stderr = io.Discard
	}
	g, b, err := e.enter(name)
	if err != nil {
		return 0, err
	}
	status := e.run(ctx, g, b, program, command)
	if b.ctx.Err() != nil {
		return 0, fmt.Errorf("%s was stopped during a command: %w", name, engine.ErrNotRunning)
	}
	if ctx.Err() != nil {
		if err := e.Stop(context.WithoutCancel(ctx), name); err != nil && !errors.Is(err, engine.ErrNotFound) {
			return 0, fmt.Errorf("stop %s: %w", name, err)
		}
		return 0, ctx.Err()
	}
	return status, nil
}

// run runs a program until it returns, and tells it when ctx or the guest ends.
func (e *Engine) run(ctx context.Context, g *guest, b *boot, program Program, command engine.Command) int {
	defer b.commands.Done()
	running, end := context.WithCancel(ctx)
	defer end()
	defer context.AfterFunc(b.ctx, end)()
	return program(running, &Guest{Files: g.files, name: filepath.Base(g.dir), watch: e.watch, network: func() (engine.Network, bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		return g.state.Network, g.boot == b
	}}, command)
}

// enter counts one more command in a running guest, until commands.Done.
func (e *Engine) enter(name string) (*guest, *boot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	g, err := e.running(name)
	if err != nil {
		return nil, nil, err
	}
	g.boot.commands.Add(1)
	return g, g.boot, nil
}

// CopyIn implements engine.Engine.
func (e *Engine) CopyIn(ctx context.Context, name, macPath, guestPath string) error {
	to, err := inside(guestPath)
	if err != nil {
		return err
	}
	g, err := e.findRunning(name)
	if err != nil {
		return err
	}
	if _, err := g.files.Lstat(to); err == nil {
		return fmt.Errorf("%w: %s is already in the guest", engine.ErrInvalid, guestPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := g.files.MkdirAll(path.Dir(to), 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(macPath, func(from string, entry fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(macPath, from)
		if err != nil {
			return err
		}
		return copyEntry(g.files, from, path.Join(to, filepath.ToSlash(rel)), entry)
	})
}

func copyEntry(files *os.Root, from, to string, entry fs.DirEntry) error {
	info, err := entry.Info()
	if err != nil {
		return err
	}
	switch entry.Type() {
	case fs.ModeDir:
		return files.Mkdir(to, 0o755)
	case fs.ModeSymlink:
		target, err := os.Readlink(from)
		if err != nil {
			return err
		}
		return files.Symlink(target, to)
	case 0:
		in, err := os.Open(from)
		if err != nil {
			return err
		}
		defer in.Close()
		// Git keeps its objects read-only; the owner's write bit lets a guest
		// replace them, as it could in a real VM.
		out, err := files.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm()|0o200)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Close())
	}
	return fmt.Errorf("%w: %s is not a file, folder or link", engine.ErrInvalid, from)
}

// CopyOut implements engine.Engine.
func (e *Engine) CopyOut(ctx context.Context, name, guestPath string, w io.Writer, limit int64) error {
	from, err := inside(guestPath)
	if err != nil {
		return err
	}
	g, err := e.findRunning(name)
	if err != nil {
		return err
	}
	info, err := g.files.Lstat(from)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", engine.ErrInvalid, guestPath)
	}
	in, err := g.files.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	n, err := io.Copy(w, io.LimitReader(in, limit))
	if err != nil {
		return err
	}
	if n == limit {
		if more, _ := in.Read(make([]byte, 1)); more > 0 {
			return fmt.Errorf("%s is over %d bytes: %w", guestPath, limit, engine.ErrTooLarge)
		}
	}
	return nil
}

// Stop implements engine.Engine.
func (e *Engine) Stop(ctx context.Context, name string) error {
	e.mu.Lock()
	g, err := e.find(name)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	wait := g.halt()
	err = g.set(state{Network: g.state.Network})
	e.mu.Unlock()
	wait()
	return err
}

// Delete implements engine.Engine.
func (e *Engine) Delete(ctx context.Context, name string) error {
	e.mu.Lock()
	g := e.guests[name]
	if g == nil {
		e.mu.Unlock()
		return nil
	}
	delete(e.guests, name)
	wait := g.halt()
	e.mu.Unlock()
	wait()
	if err := errors.Join(g.files.Close(), os.Rename(g.dir, g.dir+half)); err != nil {
		return err
	}
	return os.RemoveAll(g.dir + half)
}

// Close implements engine.Engine.
func (e *Engine) Close() error {
	e.mu.Lock()
	guests := e.guests
	e.guests = map[string]*guest{}
	var waits []func()
	var errs []error
	for _, g := range guests {
		waits = append(waits, g.halt())
		errs = append(errs, g.set(state{Network: g.state.Network}))
	}
	e.mu.Unlock()
	for _, wait := range waits {
		wait()
	}
	for _, g := range guests {
		errs = append(errs, g.files.Close())
	}
	return errors.Join(errs...)
}

// SetNetwork implements engine.Engine.
func (e *Engine) SetNetwork(ctx context.Context, name string, network engine.Network) error {
	if err := network.Validate(HostName); err != nil {
		return err
	}
	e.mu.Lock()
	g, err := e.find(name)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	if err = ctx.Err(); err == nil {
		err = g.set(state{Running: g.state.Running, Network: clone(network)})
	}
	wait := func() {}
	if err != nil {
		wait = g.halt()
		err = errors.Join(err, g.set(state{Network: g.state.Network}))
	}
	e.mu.Unlock()
	wait()
	return err
}

// find must be called with e.mu held.
func (e *Engine) find(name string) (*guest, error) {
	if g := e.guests[name]; g != nil {
		return g, nil
	}
	return nil, fmt.Errorf("%s: %w", name, engine.ErrNotFound)
}

func (e *Engine) findRunning(name string) (*guest, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running(name)
}

// running must be called with e.mu held.
func (e *Engine) running(name string) (*guest, error) {
	g, err := e.find(name)
	if err == nil && g.boot == nil {
		return nil, fmt.Errorf("%s: %w", name, engine.ErrNotRunning)
	}
	return g, err
}

// free fails if a guest is running. It must be called with e.mu held.
func (e *Engine) free() error {
	for name, g := range e.guests {
		if g.boot != nil {
			return fmt.Errorf("%s: %w", name, engine.ErrBusy)
		}
	}
	return nil
}

// clone keeps a caller from changing limits through the slice it passed.
func clone(n engine.Network) engine.Network {
	n.Allow = slices.Clone(n.Allow)
	for i := range n.Allow {
		n.Allow[i].Actions = slices.Clone(n.Allow[i].Actions)
	}
	return n
}

// inside turns a guest path into one for the guest's os.Root.
func inside(guestPath string) (string, error) {
	if !path.IsAbs(guestPath) || path.Clean(guestPath) != guestPath || guestPath == "/" {
		return "", fmt.Errorf("%w: guest path %q must be absolute and plain", engine.ErrInvalid, guestPath)
	}
	return strings.TrimPrefix(guestPath, "/"), nil
}
