package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
)

// watched notes that it was closed.
type watched struct {
	engine.Engine
	closed *bool
}

func (w watched) Close() error {
	*w.closed = true
	return w.Engine.Close()
}

// Goal: a second engine can be added without changing any caller. The command
// line and the daemon take whatever engines the program was built with.
func TestCommandsUseWhateverEnginesTheyAreGiven(t *testing.T) {
	var opened string
	closed := false
	engines := engine.Set{
		"stand-in": standin.Open,
		"second": func(ctx context.Context, o engine.Options) (engine.Engine, error) {
			opened = o.StateDir
			e, err := standin.Open(ctx, o)
			return watched{e, &closed}, err
		},
	}
	var out bytes.Buffer
	if code := Run(t.Context(), []string{"engines"}, engines, "", nil, &out, io.Discard); code != 0 || out.String() != "second\nstand-in\n" {
		t.Errorf("engines: status %d, printed %q", code, out.String())
	}

	// Goal: one program holds the daemon and the command line.
	state := t.TempDir()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	printed, write := io.Pipe()
	ended := make(chan int, 1)
	go func() {
		code := Run(ctx, []string{"daemon", "-engine", "second", "-state", state, "-pay", "plan", "-port", "0"},
			engines, "", strings.NewReader("sk-ant-oat01-made-up\n"), write, io.Discard)
		write.Close()
		ended <- code
	}()
	line := make([]byte, 200)
	n, err := printed.Read(line)
	if err != nil || !strings.Contains(string(line[:n]), "ready, engine second") {
		t.Fatalf("daemon printed %q, error %v", line[:n], err)
	}
	stop()
	select {
	case code := <-ended:
		if code != 0 {
			t.Errorf("daemon ended with status %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not end when it was interrupted")
	}
	if want := filepath.Join(state, "engine"); opened != want {
		t.Errorf("second engine opened on %q, want %q", opened, want)
	}
	if !closed {
		t.Error("the daemon ended without closing its engine, which may own programs of its own")
	}
}

// Goal: one program holds the command line. A mistake must fail, so a script
// around it notices.
func TestAMistakeEndsWithANonZeroStatus(t *testing.T) {
	empty := t.TempDir()
	engines := engine.Set{"stand-in": standin.Open}
	for _, c := range []struct {
		args  []string
		stdin string
		code  int
		says  string
	}{
		{nil, "", 2, "usage:"},
		{[]string{"lnad"}, "", 2, `unknown command "lnad"`},
		{[]string{"run", "x"}, "", 2, `unknown command "run"`},
		{[]string{"engines", "x"}, "", 2, "engines takes no arguments"},
		{[]string{"daemon", "-engine", "stand-in"}, "", 2, "needs -engine, -state"},
		{[]string{"daemon", "-engine", "stand-in", "-state", t.TempDir(), "-pay", "plan"}, "\n", 1, "no credential"},
		{[]string{"verify-log", "-state", t.TempDir()}, "", 1, "no such file"},
		{[]string{"daemon", "-engine", "opneshell", "-state", t.TempDir(), "-pay", "key"}, "sk-ant-api03-made-up\n", 1,
			`no engine named "opneshell"; this build has: stand-in`},
		{[]string{"land", "r1"}, "", 2, "land needs -state and one run"},
		{[]string{"review", "-state", empty}, "", 2, "review needs -state and one run"},
		{[]string{"land", "-state", empty, "r1"}, "", 1, "no runs in " + empty},
	} {
		var said bytes.Buffer
		if code := Run(t.Context(), c.args, engines, "", strings.NewReader(c.stdin), io.Discard, &said); code != c.code || !strings.Contains(said.String(), c.says) {
			t.Errorf("%q: status %d, said %q; want status %d and %q", c.args, code, said.String(), c.code, c.says)
		}
	}
	if left, err := os.ReadDir(empty); err != nil || len(left) > 0 {
		t.Errorf("a wrong folder was written to: %v, error %v", left, err)
	}
}
