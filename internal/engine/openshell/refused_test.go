package openshell

import (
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
