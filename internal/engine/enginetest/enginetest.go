// Package enginetest checks that an engine keeps the rules of package engine.
//
// Every engine runs the same checks, which is what lets a caller use any of
// them. They do not show that a guest's network limits hold; only vmcheck does,
// on a real guest.
package enginetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// Subject is an engine to check. Its guests need the programs cat and false.
type Subject struct {
	Open    engine.Factory
	Options engine.Options
	// Spec is a guest the engine can create. Check picks the names.
	Spec engine.Spec
	// Folder is a guest folder that commands may write to and Stop keeps.
	Folder string
}

// Check runs a guest through its whole life and reports every rule the engine
// broke. macDir is an empty folder on the Mac for Check to use.
func Check(ctx context.Context, s Subject, macDir string) error {
	e, err := s.Open(ctx, s.Options)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	c := &checker{ctx: ctx, engine: e, folder: s.Folder}
	c.spec, c.other = s.Spec, s.Spec
	c.spec.Name, c.other.Name = "check-one", "check-two"

	c.refusals()
	if err := e.Create(ctx, c.spec); err != nil {
		return errors.Join(append(c.broken, fmt.Errorf("create: %w", err))...)
	}
	c.oneAtATime()
	c.commands()
	c.copies(macDir)
	c.stopAndStart()
	c.network()

	reopened, err := s.Open(ctx, s.Options)
	if err != nil {
		c.fail("open again: %v", err)
	} else {
		c.engine = reopened
		c.deletes()
	}
	return errors.Join(c.broken...)
}

type checker struct {
	ctx         context.Context
	engine      engine.Engine
	spec, other engine.Spec
	folder      string
	broken      []error
}

func (c *checker) fail(format string, args ...any) {
	c.broken = append(c.broken, fmt.Errorf(format, args...))
}

func (c *checker) want(what string, got, want error) {
	if !errors.Is(got, want) {
		c.fail("%s: got error %v, want %v", what, got, want)
	}
}

func (c *checker) refusals() {
	long := c.spec
	long.Name = "a-name-of-20-letters"
	c.want("create with a 20-character name", c.engine.Create(c.ctx, long), engine.ErrInvalid)
	open := c.spec
	open.Network.Allow = []engine.Endpoint{{Host: c.engine.HostName(), Port: 22, Access: engine.Full}}
	c.want("create with another Mac port open", c.engine.Create(c.ctx, open), engine.ErrInvalid)
	c.want("start a guest that was never made", c.engine.Start(c.ctx, c.spec.Name), engine.ErrNotFound)
	c.want("stop a guest that was never made", c.engine.Stop(c.ctx, c.spec.Name), engine.ErrNotFound)
	_, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}})
	c.want("run a command in a guest that was never made", err, engine.ErrNotFound)
}

func (c *checker) oneAtATime() {
	c.want("create the same guest twice", c.engine.Create(c.ctx, c.spec), engine.ErrExists)
	c.want("create a second guest beside a running one", c.engine.Create(c.ctx, c.other), engine.ErrBusy)
}

func (c *checker) commands() {
	var out bytes.Buffer
	status, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}, Stdin: strings.NewReader("hello"), Stdout: &out})
	if status != 0 || err != nil || out.String() != "hello" {
		c.fail("cat hello: got %q, status %d, error %v", out.String(), status, err)
	}
	if status, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"false"}}); status != 1 || err != nil {
		c.fail("a failing command: got status %d, error %v, want status 1 and no error", status, err)
	}
	big := bytes.NewReader(make([]byte, 4<<20+1))
	_, err = c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}, Stdin: big})
	c.want("4 MiB and one byte of input", err, engine.ErrTooLarge)
}

func (c *checker) copies(macDir string) {
	project := filepath.Join(macDir, "project")
	err := errors.Join(
		os.MkdirAll(filepath.Join(project, "src"), 0o755),
		os.WriteFile(filepath.Join(project, "src", "main.go"), []byte("package main\n"), 0o644),
		os.Symlink("/etc/passwd", filepath.Join(project, "link")),
	)
	if err != nil {
		c.fail("prepare a project: %v", err)
		return
	}
	guestProject := c.folder + "/project"
	if err := c.engine.CopyIn(c.ctx, c.spec.Name, project, guestProject); err != nil {
		c.fail("copy a project in: %v", err)
		return
	}
	c.want("copy over a folder already there", c.engine.CopyIn(c.ctx, c.spec.Name, project, guestProject), engine.ErrInvalid)
	c.kept("after copy in")

	copyOut := func(name string, limit int64) error {
		return c.engine.CopyOut(c.ctx, c.spec.Name, guestProject+"/"+name, io.Discard, limit)
	}
	c.want("copy out one byte past the limit", copyOut("src/main.go", 12), engine.ErrTooLarge)
	c.want("copy out a link", copyOut("link", 1<<20), engine.ErrInvalid)
	c.want("copy out a folder", copyOut("src", 1<<20), engine.ErrInvalid)
}

// kept checks that the 13 bytes copied in come back, at exactly their size.
func (c *checker) kept(when string) {
	var out bytes.Buffer
	err := c.engine.CopyOut(c.ctx, c.spec.Name, c.folder+"/project/src/main.go", &out, 13)
	if err != nil || out.String() != "package main\n" {
		c.fail("copy a file out %s: got %q, error %v", when, out.String(), err)
	}
}

func (c *checker) stopAndStart() {
	c.want("stop", c.engine.Stop(c.ctx, c.spec.Name), nil)
	c.want("stop again", c.engine.Stop(c.ctx, c.spec.Name), nil)
	_, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}})
	c.want("run a command in a stopped guest", err, engine.ErrNotRunning)

	c.want("create a second guest beside a stopped one", c.engine.Create(c.ctx, c.other), nil)
	c.want("start a guest beside a running one", c.engine.Start(c.ctx, c.spec.Name), engine.ErrBusy)
	c.want("delete a running guest", c.engine.Delete(c.ctx, c.other.Name), nil)

	c.want("start", c.engine.Start(c.ctx, c.spec.Name), nil)
	c.kept("after stop and start")
}

func (c *checker) network() {
	docs := engine.Network{Allow: []engine.Endpoint{{Host: "docs.example.com", Port: 443, Access: engine.ReadOnly}}}
	c.want("change a running guest's limits", c.engine.SetNetwork(c.ctx, c.spec.Name, docs), nil)
	for _, bad := range []engine.Endpoint{
		{Host: "1.1.1.1", Port: 443, Access: engine.Full},
		{Host: "*.example.com", Port: 443, Access: engine.Full},
		{Host: "docs.example.com", Port: 0, Access: engine.Full},
		{Host: "docs.example.com", Port: 443},
		{Host: c.engine.HostName(), Port: 22, Access: engine.Full},
	} {
		err := c.engine.SetNetwork(c.ctx, c.spec.Name, engine.Network{Allow: []engine.Endpoint{bad}})
		c.want(fmt.Sprintf("allow %+v", bad), err, engine.ErrInvalid)
	}
	c.want("limit a guest that was never made", c.engine.SetNetwork(c.ctx, c.other.Name, docs), engine.ErrNotFound)
}

func (c *checker) deletes() {
	c.want("delete a guest from before the engine was opened again", c.engine.Delete(c.ctx, c.spec.Name), nil)
	c.want("delete it again", c.engine.Delete(c.ctx, c.spec.Name), nil)
	c.want("start a deleted guest", c.engine.Start(c.ctx, c.spec.Name), engine.ErrNotFound)
	c.want("reuse a deleted guest's name", c.engine.Create(c.ctx, c.spec), nil)
	c.want("delete the last guest", c.engine.Delete(c.ctx, c.spec.Name), nil)
}
