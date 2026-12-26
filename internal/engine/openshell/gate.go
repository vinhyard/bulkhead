package openshell

import (
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// gateName is what OpenShell knows the gate by.
const gateName = "bulkhead"

// gate answers OpenShell's question whether a request that its rules let through
// may go out. It is there for two things that OpenShell 0.1.12 does not do: its
// rules cannot refuse a GET that carries a body, which is an upload, and its log
// may drop lines and leaves the query out.
//
// OpenShell asks before a request leaves and refuses it without an answer. The
// questions are gRPC, of which this speaks the three calls it needs: a library
// would be another package in a program that holds credentials.
//
// Any program of the owner's could ask it too, and so put a line in the log. The
// same program could write to the log itself. A guest cannot: this port of the
// Mac is none it reaches.
type gate struct {
	server *http.Server
	port   int
	watch  func(engine.Traffic) error
}

// openGate serves with the certificate OpenShell made for this Mac.
func openGate(certificate, key string, watch func(engine.Traffic) error) (*gate, error) {
	pair, err := tls.LoadX509KeyPair(certificate, key)
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g := &gate{port: l.Addr().(*net.TCPAddr).Port, watch: watch}
	mux := http.NewServeMux()
	const calls = "POST /openshell.middleware.v1."
	mux.HandleFunc(calls+"SupervisorMiddleware/Describe", answer(func([]byte) ([]byte, error) { return manifest(), nil }))
	mux.HandleFunc(calls+"SupervisorMiddleware/ValidateConfig", answer(func([]byte) ([]byte, error) { return number(1, 1), nil }))
	mux.HandleFunc(calls+"HttpHooks/EvaluateHttpRequestHook", answer(g.judge))
	g.server = &http.Server{Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13},
		ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go g.server.ServeTLS(l, "", "")
	return g, nil
}

func (g *gate) close() error { return g.server.Close() }

// manifest tells OpenShell to ask about each request's head, never its body.
func manifest() []byte {
	const contract, hooks = "openshell.supervisor-middleware.contract", "openshell.supervisor-middleware.http-hooks"
	peer := join(text(1, number(1, 1)), text(2, []byte(gateName)), text(3, []byte(Version)),
		text(4, []byte(contract)), text(4, []byte(hooks)), text(5, []byte(hooks)))
	const httpRequest, preCredentials = 1, 1
	return join(text(1, []byte(gateName)), text(3, join(number(1, httpRequest), number(2, preCredentials))), text(5, peer))
}

// judge answers for one request.
func (g *gate) judge(event []byte) ([]byte, error) {
	seen, bodyless, err := readHead(event)
	if err != nil {
		return nil, err
	}
	code := ""
	if (seen.Method == http.MethodGet || seen.Method == http.MethodHead) && !bodyless {
		seen.Refused, code = "a "+seen.Method+" may carry no body", "body_not_allowed"
	}
	if g.watch != nil {
		if err := g.watch(seen); err != nil && code == "" {
			code = "not_logged"
		}
	}
	if code != "" {
		return text(6, text(1, text(2, []byte(code)))), nil
	}
	return text(1, text(1, nil)), nil
}

// readHead reads the first event of a request: its head, before any of its body.
func readHead(event []byte) (t engine.Traffic, bodyless bool, err error) {
	t.Time = time.Now()
	preflight, err := field(event, 1)
	if err != nil {
		return t, false, err
	}
	head, err := field(preflight.data, 1)
	if err != nil {
		return t, false, err
	}
	target, err := field(head.data, 1)
	if err != nil {
		return t, false, err
	}
	about, err := field(preflight.data, 3)
	if err != nil {
		return t, false, err
	}
	query := ""
	for number, to := range map[int]*string{2: &t.Host, 4: &t.Method, 5: &t.Path, 6: &query} {
		value, err := field(target.data, number)
		if err != nil && number != 6 {
			return t, false, err
		}
		*to = string(value.data)
	}
	if query != "" {
		t.Path += "?" + query
	}
	port, err := field(target.data, 3)
	if err != nil {
		return t, false, err
	}
	t.Port = int(port.number)
	name, err := field(about.data, 4)
	if err != nil {
		return t, false, err
	}
	t.Guest = string(name.data)
	// Missing means that nobody knows the body's length, as when it is chunked.
	length, err := field(preflight.data, 9)
	return t, err == nil && length.number == 0, nil
}

// maxQuestion is more than OpenShell puts in a request's head.
const maxQuestion = 1 << 20

// answer makes a gRPC call of a function: one message in, one out.
func answer(call func([]byte) ([]byte, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, q *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		out, err := func() ([]byte, error) {
			var prefix [5]byte
			if _, err := io.ReadFull(q.Body, prefix[:]); err != nil {
				return nil, err
			}
			size := binary.BigEndian.Uint32(prefix[1:])
			if prefix[0] != 0 || size > maxQuestion {
				return nil, errors.New("compressed or too large")
			}
			in := make([]byte, size)
			if _, err := io.ReadFull(q.Body, in); err != nil {
				return nil, err
			}
			return call(in)
		}()
		status := "0"
		if err != nil {
			status = "3" // INVALID_ARGUMENT
		} else {
			var prefix [5]byte
			binary.BigEndian.PutUint32(prefix[1:], uint32(len(out)))
			w.Write(append(prefix[:], out...))
		}
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", status)
	}
}

// What follows writes and reads protocol buffers, as far as the gate uses them.

func number(field int, value uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3), value)
}

// text writes a string, bytes or a message.
func text(field int, value []byte) []byte {
	b := binary.AppendUvarint(nil, uint64(field)<<3|2)
	return append(binary.AppendUvarint(b, uint64(len(value))), value...)
}

func join(parts ...[]byte) (all []byte) {
	for _, part := range parts {
		all = append(all, part...)
	}
	return all
}

// value is what one field holds: a number or data.
type value struct {
	number uint64
	data   []byte
}

var errMissing = errors.New("a field is missing")

// field finds a field in a message, and fails if it is not there. The last one
// counts, as the format says.
func field(message []byte, want int) (found value, err error) {
	err = fmt.Errorf("%w: %d", errMissing, want)
	for len(message) > 0 {
		key, n := binary.Uvarint(message)
		if n <= 0 {
			return value{}, io.ErrUnexpectedEOF
		}
		message = message[n:]
		var v value
		switch key & 7 {
		case 0:
			if v.number, n = binary.Uvarint(message); n <= 0 {
				return value{}, io.ErrUnexpectedEOF
			}
		case 1:
			n = 8
		case 5:
			n = 4
		case 2:
			size, m := binary.Uvarint(message)
			if m <= 0 || size > uint64(len(message)-m) {
				return value{}, io.ErrUnexpectedEOF
			}
			n = m + int(size)
			v.data = message[m:n]
		default:
			return value{}, errors.New("a field of an unknown kind")
		}
		if n > len(message) {
			return value{}, io.ErrUnexpectedEOF
		}
		message = message[n:]
		if key>>3 == uint64(want) {
			found, err = v, nil
		}
	}
	return found, err
}
