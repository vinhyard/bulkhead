package standin_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/enginetest"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
)

var programs = map[string]standin.Program{
	"cat": func(_ context.Context, g *standin.Guest, c engine.Command) int {
		if len(c.Args) > 1 {
			data, err := g.Files.ReadFile(strings.TrimPrefix(c.Args[1], "/"))
			if err != nil {
				return 1
			}
			c.Stdin = bytes.NewReader(data)
		}
		if _, err := io.Copy(c.Stdout, c.Stdin); err != nil {
			return 1
		}
		return 0
	},
	"tail": func(ctx context.Context, g *standin.Guest, c engine.Command) int {
		data, err := g.Files.ReadFile(strings.TrimPrefix(c.Args[2], "/"))
		if err != nil {
			return 1
		}
		if _, err := c.Stdout.Write(data); err != nil {
			return 1
		}
		<-ctx.Done()
		return 0
	},
	"false": func(context.Context, *standin.Guest, engine.Command) int { return 1 },
	"request": func(_ context.Context, g *standin.Guest, c engine.Command) int {
		if g.Allowed(c.Args[1], c.Args[2], 443, c.Args[3], c.Args[4] != "") {
			return 0
		}
		return 1
	},
}

var spec = engine.Spec{Name: "guest", Image: "none", Main: []string{"sleep", "infinity"}, CPUs: 2, MemoryMiB: 2048}

func open(_ context.Context, o engine.Options) (engine.Engine, error) {
	return standin.New(o, programs)
}

// Goal: a stand-in engine, so everything above the engine runs without a VM. It
// is only useful for that if it keeps the rules real engines keep.
func TestStandInKeepsTheEngineRules(t *testing.T) {
	subject := enginetest.Subject{Open: open, Options: engine.Options{StateDir: t.TempDir()}, Spec: spec, Folder: "/sandbox",
		Site: "docs.example.com", OtherSite: "example.org",
		Request: func(method, host, path, body string) []string { return []string{"request", method, host, path, body} }}
	if err := enginetest.Check(t.Context(), subject, t.TempDir()); err != nil {
		t.Error(err)
	}
}

// Goal: the interface carries network limits. A profile test needs the stand-in
// to answer as those limits say, including after they change.
func TestGuestReachesOnlyWhatItsLimitsAllow(t *testing.T) {
	type request struct {
		method, host string
		port         int
	}
	gateway := request{"POST", standin.HostName, 18080}
	read := request{"GET", "docs.example.com", 443}
	send := request{"POST", "docs.example.com", 443}
	otherMacPort := request{"GET", standin.HostName, 22}
	otherSite := request{"GET", "example.com", 443}
	all := []request{gateway, read, send, otherMacPort, otherSite}

	reached := map[request]bool{}
	e, err := standin.New(engine.Options{StateDir: t.TempDir()}, map[string]standin.Program{
		"try": func(_ context.Context, g *standin.Guest, _ engine.Command) int {
			for _, r := range all {
				reached[r] = g.Allowed(r.method, r.host, r.port, "/", false)
			}
			return 0
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	docs := func(actions ...engine.Action) []engine.Endpoint {
		return []engine.Endpoint{{Host: "docs.example.com", Port: 443, Actions: actions}}
	}
	for _, step := range []struct {
		name    string
		network engine.Network
		allowed map[request]bool
	}{
		{"a site", engine.Network{GatewayPort: 18080, Allow: docs()}, map[request]bool{gateway: true, read: true}},
		{"a site and an action, no gateway", engine.Network{Allow: docs(engine.Action{Method: "POST", Path: "/"})}, map[request]bool{read: true, send: true}},
		{"nothing", engine.Network{}, nil},
	} {
		if err := e.SetNetwork(t.Context(), spec.Name, step.network); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Exec(t.Context(), spec.Name, engine.Command{Args: []string{"try"}}); err != nil {
			t.Fatal(err)
		}
		for _, r := range all {
			if reached[r] != step.allowed[r] {
				t.Errorf("%s: %v allowed %t, want %t", step.name, r, reached[r], step.allowed[r])
			}
		}
	}
}

// Goal: everything above the engine runs without a VM. Recovery after a crash
// does so only if a guest is found as the killed daemon left it, and one after a
// restart only if a resumed guest still reaches the gateway.
func TestAReopenedStandInKnowsItsGuests(t *testing.T) {
	var gateway, otherPort bool
	programs := map[string]standin.Program{
		"try": func(_ context.Context, g *standin.Guest, _ engine.Command) int {
			gateway = g.Allowed("POST", standin.HostName, 18080, "/", true)
			otherPort = g.Allowed("POST", standin.HostName, 22, "/", true)
			return 0
		},
	}
	options := engine.Options{StateDir: t.TempDir()}
	reopen := func() *standin.Engine {
		e, err := standin.New(options, programs)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	reaches := func(when string, e *standin.Engine) {
		t.Helper()
		gateway, otherPort = false, true
		if _, err := e.Exec(t.Context(), "guest", engine.Command{Args: []string{"try"}}); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if !gateway || otherPort {
			t.Errorf("%s: gateway allowed %t, another port %t; want true, false", when, gateway, otherPort)
		}
	}
	killed := reopen()
	if err := killed.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := killed.SetNetwork(t.Context(), "guest", engine.Network{GatewayPort: 18080}); err != nil {
		t.Fatal(err)
	}

	// No Close: the daemon was killed.
	after := reopen()
	other := spec
	other.Name = "other"
	if err := after.Create(t.Context(), other); !errors.Is(err, engine.ErrBusy) {
		t.Errorf("create beside a guest a killed daemon left running: got %v, want ErrBusy", err)
	}
	reaches("after a kill", after)

	if err := after.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := reopen()
	if err := restarted.Start(t.Context(), "guest"); err != nil {
		t.Fatal(err)
	}
	reaches("after Close and Start", restarted)
}

// Goal: everything above the engine runs without a VM. A run is stopped at its
// limit by stopping its guest, so nothing in it may get out after that.
func TestAStoppedGuestReachesNothing(t *testing.T) {
	started := make(chan bool, 1)
	after := true
	e, err := standin.New(engine.Options{StateDir: t.TempDir()}, map[string]standin.Program{
		"agent": func(ctx context.Context, g *standin.Guest, _ engine.Command) int {
			started <- g.Allowed("POST", standin.HostName, 18080, "/", true)
			<-ctx.Done()
			after = g.Allowed("POST", standin.HostName, 18080, "/", true)
			return 0
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	limited := spec
	limited.Network.GatewayPort = 18080
	if err := e.Create(t.Context(), limited); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := e.Exec(t.Context(), "guest", engine.Command{Args: []string{"agent"}})
		ended <- err
	}()
	if !<-started {
		t.Error("a running guest could not reach the gateway")
	}
	if err := e.Stop(t.Context(), "guest"); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; !errors.Is(err, engine.ErrNotRunning) {
		t.Errorf("the command ended with %v, want ErrNotRunning", err)
	}
	if after {
		t.Error("a stopped guest could still reach the gateway")
	}
}

// Bug: a daemon killed while it deleted a guest could not start again. Delete
// renames the guest's folder and then empties it; this is a kill in between.
func TestAHalfDeletedGuestIsGoneAfterReopening(t *testing.T) {
	options := engine.Options{StateDir: t.TempDir()}
	killed, err := standin.New(options, programs)
	if err != nil {
		t.Fatal(err)
	}
	if err := killed.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(options.StateDir, "guest")
	if err := os.Rename(folder, folder+".half-guest"); err != nil {
		t.Fatal(err)
	}
	again, err := standin.New(options, programs)
	if err != nil {
		t.Fatalf("open again: %v", err)
	}
	if err := again.Start(t.Context(), "guest"); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("start the half-deleted guest: got %v, want ErrNotFound", err)
	}
	if err := again.Create(t.Context(), spec); err != nil {
		t.Errorf("reuse its name: %v", err)
	}
}

// Bug: opening the engine deleted every folder it did not know. The owner picks
// the state folder, so it may hold somebody's work.
func TestOpeningLeavesAFolderItDidNotMake(t *testing.T) {
	state := t.TempDir()
	kept := filepath.Join(state, "renderer", "files", "main.go")
	if err := os.MkdirAll(filepath.Dir(kept), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := standin.New(engine.Options{StateDir: state}, programs)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(state, "renderer")) {
		t.Errorf("want an error that names the folder, got: %v", err)
	}
	if data, err := os.ReadFile(kept); err != nil || string(data) != "package main\n" {
		t.Errorf("the file now holds %q, error %v", data, err)
	}
}
