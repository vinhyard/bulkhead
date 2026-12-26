// Package enginetest checks that an engine keeps the rules of package engine.
//
// Every engine runs the same checks, which is what lets a caller use any of
// them. They show of a guest's network limits only that web requests keep to them
// and are told to Options.Watch. That nothing gets around them, and that no
// allowed name leads to the Mac, takes a real guest and more tries.
package enginetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// Subject is an engine to check. Its guests need the programs cat, false
// and tail.
type Subject struct {
	Open    engine.Factory
	Options engine.Options
	// Spec is a guest the engine can create. Check picks the names.
	Spec engine.Spec
	// Folder is a guest folder that commands may write to and Stop keeps.
	Folder string
	// Site is a website that answers GET /, and OtherSite another.
	Site, OtherSite string
	// Request is a command that sends one web request over TLS, with a body unless
	// it is empty, and succeeds if the website's answer is a success.
	Request func(method, host, path, body string) []string
}

// Check runs a guest through its whole life and reports every rule the engine
// broke. macDir is an empty folder on the Mac for Check to use.
func Check(ctx context.Context, s Subject, macDir string) error {
	c := &checker{ctx: ctx, subject: s, folder: s.Folder}
	s.Options.Watch = c.watch
	e, err := s.Open(ctx, s.Options)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	c.engine = e
	c.spec, c.other = s.Spec, s.Spec
	c.spec.Name, c.other.Name = "check-one", "check-two"

	c.refusals()
	if err := e.Create(ctx, c.spec); err != nil {
		return errors.Join(append(c.broken, fmt.Errorf("create: %w", err), e.Close())...)
	}
	c.oneAtATime()
	c.commands()
	c.copies(macDir)
	c.stopAndStart()
	c.network()
	c.traffic()

	c.want("close", e.Close(), nil)
	reopened, err := s.Open(ctx, s.Options)
	if err != nil {
		c.fail("open again: %v", err)
	} else {
		c.engine = reopened
		c.reopened()
		c.deletes()
		c.want("close the engine opened again", reopened.Close(), nil)
	}
	return errors.Join(c.broken...)
}

type checker struct {
	ctx         context.Context
	engine      engine.Engine
	spec, other engine.Spec
	subject     Subject
	folder      string
	broken      []error

	mu     sync.Mutex
	told   []engine.Traffic
	refuse bool // answer the engine that a request may not go out
}

func (c *checker) watch(t engine.Traffic) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.told = append(c.told, t)
	if c.refuse {
		return errors.New("refused by the check")
	}
	return nil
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
	open.Network.Allow = []engine.Endpoint{{Host: c.engine.HostName(), Port: 22}}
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
	// Text that never repeats at a power of two, so a lost block shows.
	most := bytes.Repeat([]byte("bulkhead\n"), 4<<20/9+1)[:4<<20]
	out.Reset()
	status, err = c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}, Stdin: bytes.NewReader(most), Stdout: &out})
	if status != 0 || err != nil || !bytes.Equal(out.Bytes(), most) {
		c.fail("cat exactly 4 MiB: got %d bytes back, status %d, error %v", out.Len(), status, err)
	}
	big := bytes.NewReader(append(most, '\n'))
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
	// The Mac's own path leads nowhere in the guest: only the copy is there.
	var out bytes.Buffer
	status, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat", filepath.Join(project, "src", "main.go")}, Stdout: &out})
	if status == 0 || err != nil || out.Len() > 0 {
		c.fail("read a file of the Mac by its path there: got %q, status %d, error %v, want a failing command", out.String(), status, err)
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
	c.endsCommand("the end of its context", context.Canceled, func(cancel func()) error {
		c.beside()
		cancel()
		return nil
	})
	_, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}})
	c.want("run a command after one was cut off by its context", err, engine.ErrNotRunning)
	c.want("start a guest whose command was cut off", c.engine.Start(c.ctx, c.spec.Name), nil)
	c.kept("after a command was cut off")

	c.endsCommand("stop", engine.ErrNotRunning, func(func()) error { return c.engine.Stop(c.ctx, c.spec.Name) })
	c.want("stop again", c.engine.Stop(c.ctx, c.spec.Name), nil)
	_, err = c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}})
	c.want("run a command in a stopped guest", err, engine.ErrNotRunning)

	// Not the limits that network sets later, so that each of the two is a change.
	files := engine.Network{Allow: []engine.Endpoint{{Host: "files.example.com", Port: 443}}}
	c.want("change a stopped guest's limits", c.engine.SetNetwork(c.ctx, c.spec.Name, files), nil)
	c.want("create a second guest beside a stopped one", c.engine.Create(c.ctx, c.other), nil)
	c.want("start a guest beside a running one", c.engine.Start(c.ctx, c.spec.Name), engine.ErrBusy)
	c.want("delete a running guest", c.engine.Delete(c.ctx, c.other.Name), nil)

	c.want("start", c.engine.Start(c.ctx, c.spec.Name), nil)
	c.kept("after stop and start")
}

// patience is how long a command may take to begin and to end, and how long calls that
// have little to do may take.
const patience = 30 * time.Second

// beside checks that a running command holds up no other call. The project must have
// been copied in.
func (c *checker) beside() {
	ended := make(chan error, 1)
	go func() {
		file := c.folder + "/project/src/main.go"
		var read, copied bytes.Buffer
		status, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat", file}, Stdout: &read})
		if err != nil || status != 0 || read.String() != "package main\n" {
			err = fmt.Errorf("a second command got %q, status %d, error %v", read.String(), status, err)
		}
		if failed := c.engine.CopyOut(c.ctx, c.spec.Name, file, &copied, 13); failed != nil {
			err = errors.Join(err, fmt.Errorf("copy a file out: %w", failed))
		}
		docs := engine.Network{Allow: []engine.Endpoint{{Host: "docs.example.com", Port: 443}}}
		if failed := c.engine.SetNetwork(c.ctx, c.spec.Name, docs); failed != nil {
			err = errors.Join(err, fmt.Errorf("change the guest's limits: %w", failed))
		}
		ended <- err
	}()
	select {
	case err := <-ended:
		if err != nil {
			c.fail("beside a running command: %w", err)
		}
	case <-time.After(patience):
		c.fail("a running command held up another call for %s", patience)
	}
}

// firstWrite is a writer that says when something was first written to it.
type firstWrite struct {
	once sync.Once
	seen chan struct{}
}

func (w *firstWrite) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.seen) })
	return len(p), nil
}

// endsCommand checks that a command in the middle of its work ends with the error
// want when end stops or deletes the guest, or cancels the command's context. The
// project must have been copied in.
func (c *checker) endsCommand(what string, want error, end func(cancel func()) error) {
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	// tail -f prints the file and then waits for more, so its first output
	// shows that it runs.
	out := &firstWrite{seen: make(chan struct{})}
	ended := make(chan error, 1)
	go func() {
		_, err := c.engine.Exec(ctx, c.spec.Name, engine.Command{
			Args: []string{"tail", "-f", c.folder + "/project/src/main.go"}, Stdout: out})
		ended <- err
	}()
	started := false
	select {
	case <-out.seen:
		started = true
	case err := <-ended:
		c.fail("tail -f ended before %s: %v", what, err)
	case <-time.After(patience):
		c.fail("tail -f printed nothing in %s", patience)
	}
	c.want(what, end(cancel), nil)
	if !started {
		return
	}
	select {
	case err := <-ended:
		c.want("a command running during "+what, err, want)
	case <-time.After(patience):
		c.fail("a command was still running %s after %s", patience, what)
	}
}

func (c *checker) network() {
	docs := engine.Network{Allow: []engine.Endpoint{{Host: "docs.example.com", Port: 443}}}
	c.want("change a running guest's limits", c.engine.SetNetwork(c.ctx, c.spec.Name, docs), nil)
	for _, bad := range []engine.Endpoint{
		{Host: "1.1.1.1", Port: 443},
		{Host: "*.example.com", Port: 443},
		{Host: "docs.example.com", Port: 0},
		{Host: "docs.example.com", Port: 443, Actions: []engine.Action{{Method: "CONNECT", Path: "/"}}},
		{Host: "docs.example.com", Port: 443, Actions: []engine.Action{{Method: "POST", Path: "/**"}}},
		{Host: "docs.example.com", Port: 443, Actions: []engine.Action{{Method: "POST", Path: "/a/../b"}}},
		{Host: c.engine.HostName(), Port: 22},
		{Host: "host.docker.internal", Port: 22},
		{Host: "my-mac.local", Port: 22},
	} {
		err := c.engine.SetNetwork(c.ctx, c.spec.Name, engine.Network{Allow: []engine.Endpoint{bad}})
		c.want(fmt.Sprintf("allow %+v", bad), err, engine.ErrInvalid)
	}
	c.want("limit a guest that was never made", c.engine.SetNetwork(c.ctx, c.other.Name, docs), engine.ErrNotFound)

	// The one failure that can be had from any engine, unless it is done by then.
	gone, leave := context.WithCancel(c.ctx)
	leave()
	if err := c.engine.SetNetwork(gone, c.spec.Name, docs); err != nil {
		_, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}})
		c.want("run a command after a change of limits failed", err, engine.ErrNotRunning)
		c.want("start a guest whose limits did not change", c.engine.Start(c.ctx, c.spec.Name), nil)
	}
}

// traffic checks that web requests keep to a guest's limits, and that Watch hears
// of each: before it goes out if it may, and by the time the guest is stopped if
// it may not.
func (c *checker) traffic() {
	site, other := c.subject.Site, c.subject.OtherSite
	limits := engine.Network{Allow: []engine.Endpoint{{Host: site, Port: 443, Actions: []engine.Action{{Method: "POST", Path: "/approved"}}}}}
	c.want("allow "+site, c.engine.SetNetwork(c.ctx, c.spec.Name, limits), nil)
	send := func(method, host, path, body string) (answered bool) {
		status, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: c.subject.Request(method, host, path, body)})
		c.want("send "+method+" "+host+path, err, nil)
		return status == 0
	}
	heard := func(method, path string) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return slices.ContainsFunc(c.told, func(t engine.Traffic) bool {
			return t.Refused == "" && t.Guest == c.spec.Name && t.Method == method && t.Host == site && t.Port == 443 && t.Path == path
		})
	}
	if !send("GET", site, "/?check=1", "") || !heard("GET", "/?check=1") {
		c.fail("an allowed GET did not go out, or Watch did not hear of it first")
	}
	// The website need not know the path.
	if send("POST", site, "/approved", "x"); !heard("POST", "/approved") {
		c.fail("Watch did not hear of an approved POST")
	}
	c.mu.Lock()
	c.refuse = true
	c.mu.Unlock()
	if send("GET", site, "/", "") {
		c.fail("a GET went out although Watch refused it")
	}
	c.mu.Lock()
	c.refuse, c.told = false, nil
	c.mu.Unlock()
	refused := []struct{ method, host, path, body string }{
		{"POST", site, "/", "x"}, {"POST", site, "/approved/not", "x"}, {"PUT", site, "/approved", "x"}, {"DELETE", site, "/", ""},
		{"OPTIONS", site, "/options", ""}, {"GET", site, "/upload", "x"}, {"GET", other, "/", ""},
	}
	for _, r := range refused {
		if send(r.method, r.host, r.path, r.body) {
			c.fail("%s %s%s went out against the guest's limits", r.method, r.host, r.path)
		}
	}
	c.want("stop after the requests", c.engine.Stop(c.ctx, c.spec.Name), nil)
	c.mu.Lock()
	told := slices.Clone(c.told)
	c.mu.Unlock()
	for _, r := range refused {
		times := 0
		for _, t := range told {
			// An engine may refuse a host before there is a request.
			if t.Guest == c.spec.Name && t.Host == r.host && t.Refused != "" && (t.Method == r.method && t.Path == r.path || r.host == other && t.Method == "") {
				times++
			}
		}
		if times == 0 || times > 1 && r.host == site {
			c.fail("Watch heard %d times that %s %s%s was refused, want once", times, r.method, r.host, r.path)
		}
	}
	c.want("start after the requests", c.engine.Start(c.ctx, c.spec.Name), nil)
}

// reopened checks what an engine still knows of a guest that ran when it was
// closed. It cannot see the guest's network limits.
func (c *checker) reopened() {
	c.want("create a guest from before the engine was closed", c.engine.Create(c.ctx, c.spec), engine.ErrExists)
	_, err := c.engine.Exec(c.ctx, c.spec.Name, engine.Command{Args: []string{"cat"}})
	c.want("run a command in a guest that Close stopped", err, engine.ErrNotRunning)
	c.want("start a guest that Close stopped", c.engine.Start(c.ctx, c.spec.Name), nil)
	c.kept("after the engine was closed and opened again")
}

func (c *checker) deletes() {
	c.endsCommand("delete", engine.ErrNotRunning, func(func()) error { return c.engine.Delete(c.ctx, c.spec.Name) })
	c.want("delete it again", c.engine.Delete(c.ctx, c.spec.Name), nil)
	c.want("start a deleted guest", c.engine.Start(c.ctx, c.spec.Name), engine.ErrNotFound)
	c.want("reuse a deleted guest's name", c.engine.Create(c.ctx, c.spec), nil)
	c.want("delete the last guest", c.engine.Delete(c.ctx, c.spec.Name), nil)
}
