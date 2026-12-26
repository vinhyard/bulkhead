// Package engine is the line between Bulkhead and whatever runs its guests. A
// guest is one disposable Linux VM.
//
// The rules below come from measuring OpenShell 0.1.12 on a Mac, and every
// engine keeps them. Package enginetest checks an engine against them.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Limits that hold on every engine, so that a caller written against one engine
// works on the next.
const (
	// MaxName is the longest guest name. OpenShell 0.1.12 fails on longer ones.
	MaxName = 19
	// MaxStdin is the most a command may read from its input. OpenShell 0.1.12
	// refuses more, with the status 1 a failing command also gives; CopyIn has no
	// such limit.
	MaxStdin = 4 << 20
)

// Errors a caller can test for with errors.Is.
var (
	// ErrNotFound means there is no guest with that name.
	ErrNotFound = errors.New("no such guest")
	// ErrExists means a guest with that name was already created.
	ErrExists = errors.New("guest already exists")
	// ErrBusy means another guest is running. A 16 GB Mac holds one at a time.
	ErrBusy = errors.New("another guest is running")
	// ErrNotRunning means the guest is stopped.
	ErrNotRunning = errors.New("guest is not running")
	// ErrTooLarge means input or output passed its limit.
	ErrTooLarge = errors.New("too large")
	// ErrInvalid means the caller asked for something no engine accepts.
	ErrInvalid = errors.New("invalid")
)

// Engine runs guests, at most one at a time. Its methods are safe for
// concurrent use.
//
// An engine opened again on the same Options still knows its guests, their files
// and their network limits. After Close they are all stopped. After a daemon
// that was killed, a guest may still be running, and the engine says so: it
// counts as the one running guest until it is stopped or deleted.
//
// An engine enforces a guest's network limits from outside the guest, and
// blocks what they do not allow. An engine that can only log a broken limit is
// not an Engine.
//
// An engine also refuses an allowed host whenever its name resolves to the Mac
// or to any other private address. Validate cannot: it sees names, and any name
// can be made to point at the Mac.
//
// Nothing of the owner is in a guest but what CopyIn and Exec bring: an engine
// mounts no folder of the Mac, passes on no SSH agent and makes no account for
// the owner. Apple's container machine mode does all of these, so no engine may
// use it.
type Engine interface {
	// HostName is the name a guest uses to reach the Mac. The engine may answer
	// to others too; Network.Validate refuses those.
	HostName() string

	// HasInterface reports whether guests get a network interface of their own.
	// If the Mac then forwards traffic between its networks, a guest can get
	// around its limits, so the caller ends every guest when forwarding is on.
	HasInterface() bool

	// Create makes a guest and starts it, with its network limits already in
	// force. If it fails, no guest is left.
	Create(ctx context.Context, spec Spec) error

	// Start starts a stopped guest again, with the files it had.
	Start(ctx context.Context, name string) error

	// Exec runs one command in a running guest and waits for it. A command that
	// ends with a non-zero status is not an error.
	//
	// If ctx ends first, the guest is stopped as by Stop, and Exec then fails with
	// ctx's error: only that surely ends a command and all it started. Start
	// brings the guest back with its files. An Exec that could not stop the guest
	// fails with another error.
	Exec(ctx context.Context, name string, command Command) (status int, err error)

	// CopyIn puts a file or folder from the Mac at guestPath, which must not
	// exist yet. Links are copied as links, never followed.
	CopyIn(ctx context.Context, name, macPath, guestPath string) error

	// CopyOut writes one regular file from the guest to w, and fails with
	// ErrTooLarge past limit bytes. A guest is hostile, so it never picks a path
	// on the Mac, and a folder or a link is refused with ErrInvalid. On an error
	// the bytes already written must be thrown away.
	CopyOut(ctx context.Context, name, guestPath string, w io.Writer, limit int64) error

	// Stop shuts a guest down and keeps its files. A command still running in it
	// ends, and its Exec fails with ErrNotRunning. Stopping a stopped guest does
	// nothing.
	Stop(ctx context.Context, name string) error

	// Delete removes a guest and its files, running or not. A command still
	// running ends as in Stop. Deleting a guest that does not exist does nothing,
	// so cleaning up after a crash can repeat.
	Delete(ctx context.Context, name string) error

	// SetNetwork replaces the network limits of a guest, running or stopped. They
	// hold when it returns, and stay through Stop and Start: a stopped guest must
	// not run under its old ones for a moment once it starts.
	SetNetwork(ctx context.Context, name string, network Network) error

	// Close stops every running guest, as Stop does, and ends every program the
	// engine started on the Mac. The engine cannot be used afterwards.
	Close() error
}

// Spec describes a guest.
type Spec struct {
	Name  string
	Image string
	// Main is the guest's first process. It must run until Stop: OpenShell
	// 0.1.12 keeps a stopped guest's files only if it was still running.
	Main      []string
	CPUs      int
	MemoryMiB int
	Network   Network
}

var validName = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// Validate reports the first thing in s that no engine accepts. hostName is the
// engine's HostName.
func (s Spec) Validate(hostName string) error {
	switch {
	case len(s.Name) > MaxName || !validName.MatchString(s.Name):
		return fmt.Errorf("%w: guest name %q: use up to %d lowercase letters, digits and hyphens, starting with a letter", ErrInvalid, s.Name, MaxName)
	case s.Image == "":
		return fmt.Errorf("%w: guest %s has no image", ErrInvalid, s.Name)
	case len(s.Main) == 0:
		return fmt.Errorf("%w: guest %s has no main process", ErrInvalid, s.Name)
	case s.CPUs < 1 || s.MemoryMiB < 1:
		return fmt.Errorf("%w: guest %s needs processors and memory", ErrInvalid, s.Name)
	}
	return s.Network.Validate(hostName)
}

// Command is one command to run in a guest. It has no field for environment
// variables because engines pass those on a command line, which every program on
// the Mac can read. A secret goes in through Stdin.
type Command struct {
	Args []string
	// Dir is the guest folder to run in; empty means the image's own.
	Dir string
	// Stdin may be nil. Past MaxStdin the command does not start and Exec fails
	// with ErrTooLarge.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

// Head is a writer for what a guest says: it keeps the first Room bytes and drops
// the rest, so that no guest can fill the Mac's memory. It holds its bytes in a
// field and not in an embedded buffer, whose ReadFrom and WriteString would let
// io.Copy go around Write.
type Head struct {
	Room int
	kept []byte
}

func (h *Head) Write(p []byte) (int, error) {
	h.kept = append(h.kept, p[:min(len(p), h.Room-len(h.kept))]...)
	return len(p), nil
}

// Bytes returns what was kept.
func (h *Head) Bytes() []byte { return h.kept }

// Input reads all of c's input, so that an engine can refuse too much of it
// before the command starts.
func (c Command) Input() ([]byte, error) {
	if c.Stdin == nil {
		return nil, nil
	}
	input, err := io.ReadAll(io.LimitReader(c.Stdin, MaxStdin+1))
	if err != nil {
		return nil, fmt.Errorf("read command input: %w", err)
	}
	if len(input) > MaxStdin {
		return nil, fmt.Errorf("command input is over %d bytes; use CopyIn: %w", MaxStdin, ErrTooLarge)
	}
	return input, nil
}

// Network is everything a guest may reach. The zero value reaches nothing.
type Network struct {
	// GatewayPort is Bulkhead's own port on the Mac, or 0 for none. No other
	// port on the Mac may open, whatever Allow says.
	GatewayPort int
	Allow       []Endpoint
}

// Endpoint is one web server a guest may reach.
type Endpoint struct {
	Host   string
	Port   int
	Access Access
}

// Access is what a guest may ask of an Endpoint.
type Access string

const (
	// ReadOnly allows GET and HEAD.
	ReadOnly Access = "read-only"
	// Full allows every method.
	Full Access = "full"
)

// The last label must hold a letter, which leaves out IPv4 addresses.
var validHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]([a-z0-9-]*[a-z0-9])?$`)

var privateName = regexp.MustCompile(`\.(internal|local|localhost)$`)

// Validate reports the first thing in n that no engine accepts. It catches the
// names known to mean the Mac; what other names resolve to is the engine's to
// check. hostName is the engine's HostName; allowing it would open other ports on the Mac. So would
// other names: OpenShell 0.1.12 also takes host.docker.internal and
// host.containers.internal for the Mac, and a Mac answers to its own .local name.
// All of .internal and .local are private names, so no public site is lost.
func (n Network) Validate(hostName string) error {
	if n.GatewayPort < 0 || n.GatewayPort > 65535 {
		return fmt.Errorf("%w: gateway port %d", ErrInvalid, n.GatewayPort)
	}
	for _, e := range n.Allow {
		switch {
		case !validHost.MatchString(e.Host):
			return fmt.Errorf("%w: host %q: use a full lowercase name, not an address or a pattern", ErrInvalid, e.Host)
		case e.Host == hostName || privateName.MatchString(e.Host):
			return fmt.Errorf("%w: host %q is or may be the Mac itself", ErrInvalid, e.Host)
		case e.Port < 1 || e.Port > 65535:
			return fmt.Errorf("%w: port %d for %s", ErrInvalid, e.Port, e.Host)
		case e.Access != ReadOnly && e.Access != Full:
			return fmt.Errorf("%w: access %q for %s", ErrInvalid, e.Access, e.Host)
		}
	}
	return nil
}

// Options is what every engine gets when it opens.
type Options struct {
	// StateDir is a folder for the engine's own files. It may not exist yet.
	StateDir string
}

// Factory opens an engine. It fails if the engine cannot run here, or cannot
// enforce network limits. Two engines must not be open on the same Options.
type Factory func(ctx context.Context, options Options) (Engine, error)

// Set is the engines a program has, by name.
type Set map[string]Factory

// Names lists the engines in order.
func (s Set) Names() []string { return slices.Sorted(maps.Keys(s)) }

// Open opens the named engine.
func (s Set) Open(ctx context.Context, name string, options Options) (Engine, error) {
	open, ok := s[name]
	if !ok {
		return nil, fmt.Errorf("no engine named %q; this build has: %s", name, strings.Join(s.Names(), ", "))
	}
	e, err := open(ctx, options)
	if err != nil {
		return nil, fmt.Errorf("engine %s: %w", name, err)
	}
	return e, nil
}
