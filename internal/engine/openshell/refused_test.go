package openshell

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// Goal: "each refusal is in the log", and an allowed request is there once. The
// files are lines OpenShell 0.1.12 wrote about real guests, one of each kind.
func TestEveryRefusalInOpenShellsLogsIsTold(t *testing.T) {
	for _, c := range []struct {
		file string
		read func([]byte) (engine.Traffic, bool)
		want []string
	}{
		{proxyLog, refusal, []string{
			" 1.1.1.1:53 transparent_tcp_policy_denied",
			"OPTIONS example.com:443/options L7_REQUEST deny OPTIONS example.com:443/options reason=OPTIONS /options not permitted by policy",
			"PUT example.com:443/upload L7_REQUEST deny PUT example.com:443/upload reason=PUT /upload not permitted by policy",
			"POST example.com:443/post L7_REQUEST deny POST example.com:443/post reason=POST /post not permitted by policy",
			"DELETE example.com:443/delete L7_REQUEST deny DELETE example.com:443/delete reason=DELETE /delete not permitted by policy",
			" example.com:443 HTTP upgrade is not supported for REST endpoints; use a separate protocol: websocket endpoint with explicit message rules",
			"GET example.com:443 request_authority_mismatch",
			" example.org:0 policy_dns_ineligible",
			" host.openshell.internal:18083 HTTP request-target rejected: request-target is not a valid origin-form path",
		}},
		{consoleLog, refusedCall, []string{
			" :0 neither TCP nor a name lookup, such as UDP or ping; OpenShell does not say where to",
			" :0 neither TCP nor a name lookup, such as UDP or ping; OpenShell does not say where to",
		}},
	} {
		whole, err := os.ReadFile(filepath.Join("testdata", c.file))
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var got []string
		file := filepath.Join(t.TempDir(), c.file)
		f := follow("run-x", file, c.read, func(seen engine.Traffic) error {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, fmt.Sprintf("%s %s:%d%s %s", seen.Method, seen.Host, seen.Port, seen.Path, seen.Refused))
			if seen.Guest != "run-x" || seen.Time.Year() != 2026 {
				t.Errorf("%s: told of %s at %s", c.file, seen.Guest, seen.Time)
			}
			return nil
		})
		// As OpenShell writes it: after the following began, and cut anywhere.
		out, err := os.Create(file)
		if err != nil {
			t.Fatal(err)
		}
		for part := range slices.Chunk(whole, 777) {
			if _, err := out.Write(part); err != nil {
				t.Fatal(err)
			}
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
		f.end()
		if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s: told\n%s\nwant\n%s", c.file, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
		}
	}
}

// Bug: a guest whose VM had ended by itself was still followed, in a file that Start
// deletes, so nothing it was refused after that was told. The program here answers
// as OpenShell does; the refusal is a line OpenShell wrote.
func TestAGuestIsWatchedAgainAfterItsVMEndedByItself(t *testing.T) {
	whole, err := os.ReadFile(filepath.Join("testdata", proxyLog))
	if err != nil {
		t.Fatal(err)
	}
	var line []byte
	for l := range bytes.Lines(whole) {
		if seen, ok := refusal(l); ok && seen.Path == "/post" {
			line = l
		}
	}
	dir := t.TempDir()
	guest := filepath.Join(dir, "os", "sandboxes", "g1")
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "refused"), string(line), 0o600)
	write(filepath.Join(dir, "phase"), "Ready", 0o600)
	write(filepath.Join(guest, proxyLog), "", 0o600)
	write(filepath.Join(dir, "bin", "openshell"), `#!/bin/sh
case "$1 $2" in
"gateway info") echo '{"version": "`+Version+`", "compute_drivers": [{"name": "vm", "capabilities": {"driver_name": "openshell-driver-vm"}}]}' ;;
"sandbox list") echo '{"sandboxes": [{"id": "g1", "name": "run-x", "phase": "'"$(cat phase)"'"}]}' ;;
"policy get") echo '{"policy": {}}' ;;
"sandbox start") cp refused os/sandboxes/g1/`+proxyLog+` && printf Ready > phase ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`, 0o700)

	var mu sync.Mutex
	var told []string
	e := &Engine{dir: dir, env: []string{"PATH=/usr/bin:/bin"}, boots: map[string]chan struct{}{}, followers: map[string][]*follower{},
		watch: func(seen engine.Traffic) error {
			mu.Lock()
			defer mu.Unlock()
			told = append(told, seen.Method+" "+seen.Path)
			return nil
		}}
	if err := e.watchGuest(t.Context(), "run-x"); err != nil {
		t.Fatal(err)
	}
	// As for a new guest that gets the name of one OpenShell lost.
	lost := e.followers["run-x"]
	if err := e.watchGuest(t.Context(), "run-x"); err != nil {
		t.Fatal(err)
	}
	for _, f := range lost {
		select {
		case <-f.done:
		default:
			t.Error("a lost guest is still followed")
		}
	}
	write(filepath.Join(dir, "phase"), "Stopped", 0o600)
	if err := e.Start(t.Context(), "run-x"); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "phase"), "Stopped", 0o600)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// After Close, all is told and nothing follows any more.
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(told, ",") != "POST /post" || len(e.followers) != 0 {
		t.Errorf("told %q, want the POST once; %d guests are still followed", told, len(e.followers))
	}
}
