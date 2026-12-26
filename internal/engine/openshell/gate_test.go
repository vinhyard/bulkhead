package openshell

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// recorded is a question OpenShell 0.1.12 asked about a request of a real guest.
func recorded(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Goal: fetch is "GET and HEAD", and an upload is refused. OpenShell's rules let
// a GET with a body through, so the gate must not. "Every allowed request goes in
// the log", so none leaves that could not be logged. The answers are bytes that
// OpenShell was seen to obey.
func TestTheGateLetsOutOnlyALoggedRequestWithoutABody(t *testing.T) {
	yes := []byte{0x0a, 0x02, 0x0a, 0x00}
	no := func(code string) []byte {
		return append([]byte{0x32, byte(len(code) + 4), 0x0a, byte(len(code) + 2), 0x12, byte(len(code))}, code...)
	}
	broken := errors.New("the disk is full")
	for _, c := range []struct {
		file   string
		watch  error
		want   []byte
		method string
		path   string
		refuse bool
	}{
		{"get", nil, yes, "GET", "/get?page=2", false},
		{"get", broken, no("not_logged"), "GET", "/get?page=2", false},
		{"get-body", nil, no("body_not_allowed"), "GET", "/get-body", true},
		{"get-chunked", nil, no("body_not_allowed"), "GET", "/get-chunked", true},
		{"approved", nil, yes, "POST", "/approved", false},
	} {
		var saw []engine.Traffic
		status, got := call(t, "HttpHooks/EvaluateHttpRequestHook", recorded(t, c.file), func(seen engine.Traffic) error {
			saw = append(saw, seen)
			return c.watch
		})
		if status != "0" || !bytes.Equal(got, c.want) {
			t.Errorf("%s, watch says %v: status %s and %q, want %q", c.file, c.watch, status, got, c.want)
		}
		if len(saw) != 1 || saw[0].Method != c.method || saw[0].Path != c.path || saw[0].Port != 443 || saw[0].Guest == "" || (saw[0].Refused != "") != c.refuse {
			t.Errorf("%s: it told %+v", c.file, saw)
		}
	}
	// What it cannot read it must not allow: an error makes OpenShell refuse.
	whole := recorded(t, "get")
	for _, bad := range [][]byte{nil, whole[:len(whole)/2], []byte("no protocol buffer")} {
		if status, got := call(t, "HttpHooks/EvaluateHttpRequestHook", bad, func(engine.Traffic) error { return nil }); status == "0" {
			t.Errorf("%.20q got the answer %q", bad, got)
		}
	}
}

// call asks a gate as OpenShell does: gRPC over HTTP/2 and TLS.
func call(t *testing.T, name string, message []byte, watch func(engine.Traffic) error) (status string, answer []byte) {
	t.Helper()
	// Borrowed for its certificate, which is for 127.0.0.1.
	other := httptest.NewTLSServer(http.NotFoundHandler())
	defer other.Close()
	pair := other.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for file, block := range map[string]*pem.Block{"crt": {Type: "CERTIFICATE", Bytes: pair.Certificate[0]}, "key": {Type: "PRIVATE KEY", Bytes: key}} {
		if err := os.WriteFile(filepath.Join(dir, file), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	g, err := openGate(filepath.Join(dir, "crt"), filepath.Join(dir, "key"), watch)
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()

	trusted := x509.NewCertPool()
	trusted.AddCert(other.Certificate())
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: trusted}, ForceAttemptHTTP2: true}
	defer transport.CloseIdleConnections()
	framed := append([]byte{0, 0, 0, byte(len(message) >> 8), byte(len(message))}, message...)
	r, err := (&http.Client{Transport: transport}).Post(fmt.Sprintf("https://127.0.0.1:%d/openshell.middleware.v1.%s", g.port, name),
		"application/grpc", bytes.NewReader(framed))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	answer, err = io.ReadAll(r.Body)
	if err != nil || r.ProtoMajor != 2 {
		t.Fatalf("HTTP/%d, error %v", r.ProtoMajor, err)
	}
	if len(answer) >= 5 {
		answer = answer[5:]
	}
	return r.Trailer.Get("Grpc-Status"), answer
}
