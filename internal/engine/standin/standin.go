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

	"github.com/vinhyard/bulkhead/internal/engine"
)

// HostName is the name guests of this engine use for the Mac.
const HostName = "host.stand-in.internal"

// Program acts as one program in a guest and returns its exit status. The
// command's Stdin, Stdout and Stderr are never nil.
type Program func(ctx context.Context, guest *Guest, command engine.Command) int

// Guest is what a Program sees of the guest it runs in.
type Guest struct {
	// Files is the guest's file system, with "." as its root folder. A path or
	// link that leaves it fails.
	Files   *os.Root
	network func() engine.Network
}

// Allowed reports whether the guest's network limits let a request through now.
func (g *Guest) Allowed(method, host string, port int) bool {
	n := g.network()
	if host == HostName {
		return n.GatewayPort != 0 && port == n.GatewayPort
	}
	return slices.ContainsFunc(n.Allow, func(e engine.Endpoint) bool {
		return e.Host == host && e.Port == port &&
			(e.Access == engine.Full || method == "GET" || method == "HEAD")
	})
}

// Engine is the stand-in engine.
type Engine struct {
	dir      string
	programs map[string]Program

	mu     sync.Mutex
	guests map[string]*guest
}

type guest struct {
	files   *os.Root
	running bool
	network engine.Network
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
	e := &Engine{dir: options.StateDir, programs: programs, guests: map[string]*guest{}}
	// Folders already here are guests a killed daemon left behind.
	left, err := os.ReadDir(options.StateDir)
	if err != nil {
		return nil, err
	}
	for _, entry := range left {
		files, err := os.OpenRoot(filepath.Join(options.StateDir, entry.Name()))
		if err != nil {
			return nil, err
		}
		e.guests[entry.Name()] = &guest{files: files}
	}
	return e, nil
}

// HostName implements engine.Engine.
func (e *Engine) HostName() string { return HostName }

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
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	files, err := os.OpenRoot(dir)
	if err != nil {
		return errors.Join(err, os.RemoveAll(dir))
	}
	e.guests[spec.Name] = &guest{files: files, running: true, network: clone(spec.Network)}
	return nil
}

// Start implements engine.Engine.
func (e *Engine) Start(ctx context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	g, err := e.find(name)
	if err != nil || g.running {
		return err
	}
	if err := e.free(); err != nil {
		return err
	}
	g.running = true
	return nil
}

// Exec implements engine.Engine.
func (e *Engine) Exec(ctx context.Context, name string, command engine.Command) (int, error) {
	if len(command.Args) == 0 {
		return 0, fmt.Errorf("%w: no command", engine.ErrInvalid)
	}
	g, err := e.findRunning(name)
	if err != nil {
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
	status := program(ctx, &Guest{Files: g.files, network: func() engine.Network {
		e.mu.Lock()
		defer e.mu.Unlock()
		return g.network
	}}, command)
	return status, ctx.Err()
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
	defer e.mu.Unlock()
	g, err := e.find(name)
	if err == nil {
		g.running = false
	}
	return err
}

// Delete implements engine.Engine.
func (e *Engine) Delete(ctx context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	g := e.guests[name]
	if g == nil {
		return nil
	}
	delete(e.guests, name)
	return errors.Join(g.files.Close(), os.RemoveAll(filepath.Join(e.dir, name)))
}

// SetNetwork implements engine.Engine.
func (e *Engine) SetNetwork(ctx context.Context, name string, network engine.Network) error {
	if err := network.Validate(HostName); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	g, err := e.find(name)
	if err == nil {
		g.network = clone(network)
	}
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
	g, err := e.find(name)
	if err == nil && !g.running {
		return nil, fmt.Errorf("%s: %w", name, engine.ErrNotRunning)
	}
	return g, err
}

// free fails if a guest is running. It must be called with e.mu held.
func (e *Engine) free() error {
	for name, g := range e.guests {
		if g.running {
			return fmt.Errorf("%s: %w", name, engine.ErrBusy)
		}
	}
	return nil
}

// clone keeps a caller from changing limits through the slice it passed.
func clone(n engine.Network) engine.Network {
	n.Allow = slices.Clone(n.Allow)
	return n
}

// inside turns a guest path into one for the guest's os.Root.
func inside(guestPath string) (string, error) {
	if !path.IsAbs(guestPath) || path.Clean(guestPath) != guestPath || guestPath == "/" {
		return "", fmt.Errorf("%w: guest path %q must be absolute and plain", engine.ErrInvalid, guestPath)
	}
	return strings.TrimPrefix(guestPath, "/"), nil
}
