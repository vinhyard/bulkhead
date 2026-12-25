package standin_test

import (
	"context"
	"io"
	"testing"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/enginetest"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
)

var programs = map[string]standin.Program{
	"cat": func(_ context.Context, _ *standin.Guest, c engine.Command) int {
		if _, err := io.Copy(c.Stdout, c.Stdin); err != nil {
			return 1
		}
		return 0
	},
	"false": func(context.Context, *standin.Guest, engine.Command) int { return 1 },
}

var spec = engine.Spec{Name: "guest", Image: "none", Main: []string{"sleep", "infinity"}, CPUs: 2, MemoryMiB: 2048}

func open(_ context.Context, o engine.Options) (engine.Engine, error) {
	return standin.New(o, programs)
}

// Goal: a stand-in engine, so everything above the engine runs without a VM. It
// is only useful for that if it keeps the rules real engines keep.
func TestStandInKeepsTheEngineRules(t *testing.T) {
	subject := enginetest.Subject{Open: open, Options: engine.Options{StateDir: t.TempDir()}, Spec: spec, Folder: "/sandbox"}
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
				reached[r] = g.Allowed(r.method, r.host, r.port)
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
	docs := func(a engine.Access) []engine.Endpoint {
		return []engine.Endpoint{{Host: "docs.example.com", Port: 443, Access: a}}
	}
	for _, step := range []struct {
		name    string
		network engine.Network
		allowed map[request]bool
	}{
		{"read-only site", engine.Network{GatewayPort: 18080, Allow: docs(engine.ReadOnly)}, map[request]bool{gateway: true, read: true}},
		{"full site, no gateway", engine.Network{Allow: docs(engine.Full)}, map[request]bool{read: true, send: true}},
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
