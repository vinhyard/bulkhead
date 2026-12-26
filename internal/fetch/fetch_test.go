package fetch

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serve starts a website. With trust, the client's rule on private addresses is
// off, because the website is on this computer.
func serve(t *testing.T, trust bool, answer http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewTLSServer(answer)
	t.Cleanup(server.Close)
	if trust {
		real := client.Transport
		client.Transport = server.Client().Transport
		t.Cleanup(func() { client.Transport = real })
	}
	return server.URL
}

const (
	content = "a tool\n"
	digest  = "99e29f83703d695b9d2e446c6992c279ddb30a42bdd32a51f7b3e7c294d9198c"
)

// Goal: "each guest gets its project's own tools, declared per project". They are
// downloads from anywhere, so only the very file the project names is kept.
func TestOnlyThePinnedFileIsKept(t *testing.T) {
	asked := 0
	url := serve(t, true, func(w http.ResponseWriter, q *http.Request) {
		asked++
		switch q.URL.Path {
		case "/tool":
			w.Write([]byte(content))
		case "/plain":
			http.Redirect(w, q, "http://127.0.0.1:1/tool", http.StatusFound)
		default:
			http.NotFound(w, q)
		}
	})
	for _, c := range []struct {
		name, path, sum string
		limit           int64
		says            string
	}{
		{"another checksum", "/tool", strings.Repeat("0", 64), 100, "its SHA-256 is " + digest},
		{"too large", "/tool", digest, int64(len(content)) - 1, "it is over"},
		{"not there", "/nothing", digest, 100, "404"},
		{"sent on without encryption", "/plain", digest, 100, "refused a redirect"},
	} {
		dir := t.TempDir()
		err := File(t.Context(), url+c.path, nil, c.sum, c.limit, filepath.Join(dir, "tool"))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: got %v, want an error that says %q", c.name, err, c.says)
		}
		if left, _ := os.ReadDir(dir); len(left) > 0 {
			t.Errorf("%s: it left %v", c.name, left)
		}
	}

	path := filepath.Join(t.TempDir(), "tool")
	for _, when := range []string{"first", "again"} {
		asked = 0
		if err := File(t.Context(), url+"/tool", nil, digest, 100, path); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Errorf("%s: the file holds %q, error %v", when, data, err)
		}
	}
	if asked != 0 {
		t.Error("a file that was already there was downloaded again")
	}
}

// Goal: a project may be somebody else's. Its list of tools must not make the Mac
// ask an address in the owner's own network.
func TestNoPrivateAddressIsAsked(t *testing.T) {
	asked := false
	url := serve(t, false, func(http.ResponseWriter, *http.Request) { asked = true })
	err := File(t.Context(), url+"/tool", nil, digest, 100, filepath.Join(t.TempDir(), "tool"))
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1 is not a public address") || asked {
		t.Errorf("got %v, asked %t; want a refusal before anything is asked", err, asked)
	}
}
