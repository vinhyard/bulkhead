package cli

import (
	"bytes"
	"context"
	"errors"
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

// shortDir is a folder with a short path: the daemon's socket is in it, and macOS
// takes no socket path over 103 bytes.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "bh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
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
	state := shortDir(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	printed, write := io.Pipe()
	ended := make(chan int, 1)
	go func() {
		code := Run(ctx, []string{"daemon", "-engine", "second", "-state", state, "-pay", "plan", "-stdin", "-port", "0"},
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
		{[]string{"run", "project"}, "", 2, "run needs a project and one goal"},
		{[]string{"profile", "r1"}, "", 2, "profile needs a run and a profile"},
		{[]string{"profile", "-state", empty, "r1", "sealed"}, "", 1, "no daemon runs with the state folder " + empty},
		{[]string{"engines", "x"}, "", 2, "engines takes no arguments"},
		{[]string{"daemon", "-engine", "stand-in"}, "", 2, "needs -pay plan or -pay key"},
		{[]string{"daemon", "-engine", "stand-in", "-state", t.TempDir(), "-pay", "plan", "-stdin"}, "\n", 1, "no credential"},
		{[]string{"verify-log", "-state", t.TempDir()}, "", 1, "no such file"},
		{[]string{"daemon", "-engine", "opneshell", "-state", t.TempDir(), "-pay", "key"}, "sk-ant-api03-made-up\n", 1,
			`no engine named "opneshell"; this build has: stand-in`},
		{[]string{"land"}, "", 2, "land needs one run"},
		{[]string{"review", "-state", empty}, "", 2, "review needs one run"},
		{[]string{"run", "-state", empty, ".", "Fix it"}, "", 1, "no daemon runs with the state folder " + empty},
		{[]string{"land", "-state", empty, "r1"}, "", 1, "no runs in " + empty},
		{[]string{"approve"}, "", 2, "approve needs one request"},
		{[]string{"approve", "-state", empty, "r1", "r2"}, "", 2, "approve needs one request"},
		{[]string{"approve", "-all"}, "", 2, "flag provided but not defined: -all"},
		{[]string{"answer", "-state", empty, "r1"}, "", 2, "answer needs one request and the answer in quotes"},
		{[]string{"deny", "-state", empty, "r1"}, "", 1, "no daemon runs with the state folder " + empty},
		{[]string{"asks", "-state", empty}, "", 1, "no daemon runs with the state folder " + empty},
		{[]string{"land-notes", "-state", empty, "r1"}, "", 1, "no runs in " + empty},
		{[]string{"ps", "-state", empty}, "", 1, "no runs in " + empty},
		{[]string{"log", "-state", empty, "r1"}, "", 1, "no runs in " + empty},
		{[]string{"top", "-state", empty}, "", 1, "no daemon runs with the state folder " + empty},
		{[]string{"kill", "-state", empty, "r1"}, "", 1, "no daemon runs with the state folder " + empty},
		{[]string{"resume", "-state", empty, "r1"}, "", 1, "no daemon runs with the state folder " + empty},
		{[]string{"resume"}, "", 2, "resume needs one run"},
		{[]string{"proof", "-state", empty, "r1", "ci", "maybe"}, "", 2, "passed or failed"},
		{[]string{"run", "-state", empty, "-proof", "windows", ".", "Fix it"}, "", 2, `no proof "windows"`},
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

// Goal: the plan token "rests in the owner's macOS Keychain". The daemon asks for
// that one item, and starts with nothing but such a token.
func TestThePlanTokenComesFromTheKeychain(t *testing.T) {
	real := security
	t.Cleanup(func() { security = real })
	for _, c := range []struct {
		name, answer, says string
	}{
		{"a plan token", "echo sk-ant-oat01-made-up", ""},
		{"no such item", "echo 'The specified item could not be found in the keychain.' >&2; exit 44", "could not be found in the keychain"},
		{"another credential", "echo sk-ant-api03-made-up", "is no plan token"},
	} {
		t.Run(c.name, func(t *testing.T) {
			security = filepath.Join(t.TempDir(), "security")
			script := "#!/bin/sh\n[ \"$*\" = 'find-generic-password -s bulkhead-claude-token -w' ] || exit 64\n" + c.answer + "\n"
			if err := os.WriteFile(security, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			opened := false
			engines := engine.Set{"stand-in": func(context.Context, engine.Options) (engine.Engine, error) {
				opened = true
				return nil, errors.New("this engine only shows that the daemon got this far")
			}}
			var said bytes.Buffer
			code := Run(t.Context(), []string{"daemon", "-engine", "stand-in", "-state", t.TempDir(), "-pay", "plan"},
				engines, "", strings.NewReader(""), io.Discard, &said)
			if want := c.says == ""; code != 1 || opened != want || !strings.Contains(said.String(), c.says) {
				t.Errorf("status %d, engine opened %t, said %q; want status 1, %t and %q", code, opened, said.String(), want, c.says)
			}
			if strings.Contains(said.String(), "made-up") {
				t.Errorf("it shows the credential: %q", said.String())
			}
		})
	}
}
