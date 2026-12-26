package broker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// version is the one revision of the Model Context Protocol spoken here, in which
// each request stands alone. The Claude Code of the guest image asks for it first.
const version = "2026-07-28"

// The protocol's error codes.
const (
	badRequest     = -32600
	unknownMethod  = -32601
	wrongHeader    = -32020
	unknownVersion = -32022
)

// maxCall is the longest request: a note of the greatest length with each letter
// escaped fits.
const maxCall = 256 << 10

// Call is a guest's call of one tool.
type Call struct {
	Tool      string
	Arguments json.RawMessage
}

// Answer is what the guest gets back. Failed tells its agent that the tool did not
// do what was asked.
type Answer struct {
	Text   string
	Failed bool
}

// Server answers the tool calls of guests over HTTP.
type Server struct {
	Tools *Tools
	// Do does one call. Its context ends when nobody waits for the answer.
	Do func(ctx context.Context, run string, call Call) Answer
}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Meta      map[string]json.RawMessage `json:"_meta"`
		Name      string                     `json:"name"`
		Arguments json.RawMessage            `json:"arguments"`
	} `json:"params"`
}

type failure struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type response struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *failure        `json:"error,omitempty"`
}

// Serve answers one request of a run's guest.
func (s *Server) Serve(w http.ResponseWriter, q *http.Request, run string) {
	if q.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Bulkhead: this address takes only POST", http.StatusMethodNotAllowed)
		return
	}
	// Only a web page sends one, and no page has business here.
	if q.Header.Get("Origin") != "" {
		http.Error(w, "Bulkhead: this address is not for web pages", http.StatusForbidden)
		return
	}
	conn := http.NewResponseController(w)
	conn.SetReadDeadline(time.Now().Add(time.Minute))
	body, err := io.ReadAll(http.MaxBytesReader(w, q.Body, maxCall))
	conn.SetReadDeadline(time.Time{})
	var m message
	if err == nil {
		err = json.Unmarshal(body, &m)
	}
	fail := func(status, code int, data any, format string, args ...any) {
		reply(w, status, response{ID: m.ID, Error: &failure{code, fmt.Sprintf(format, args...), data}})
	}
	if err != nil {
		fail(http.StatusBadRequest, badRequest, nil, "the request cannot be read: %v", err)
		return
	}
	if len(m.ID) == 0 || string(m.ID) == "null" {
		w.WriteHeader(http.StatusAccepted) // a notification, and none matters here
		return
	}
	var asked string
	json.Unmarshal(m.Params.Meta["io.modelcontextprotocol/protocolVersion"], &asked)
	switch {
	case asked != version:
		fail(http.StatusBadRequest, unknownVersion, map[string]any{"supported": []string{version}, "requested": asked},
			"Bulkhead speaks only the protocol version %s", version)
		return
	case q.Header.Get("Mcp-Protocol-Version") != asked, q.Header.Get("Mcp-Method") != m.Method,
		m.Method == "tools/call" && named(q.Header.Get("Mcp-Name")) != m.Params.Name:
		fail(http.StatusBadRequest, wrongHeader, nil, "a header does not say what the body says")
		return
	}
	switch m.Method {
	case "server/discover":
		reply(w, http.StatusOK, response{ID: m.ID, Result: map[string]any{"resultType": "complete",
			"supportedVersions": []string{version}, "capabilities": map[string]any{"tools": map[string]any{}}, "ttlMs": 0, "cacheScope": "private",
			"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]string{"name": "bulkhead", "version": "1"}}}})
	case "tools/list":
		reply(w, http.StatusOK, response{ID: m.ID, Result: map[string]any{"resultType": "complete",
			"tools": s.Tools.offered(), "ttlMs": 0, "cacheScope": "private"}})
	case "tools/call":
		s.call(w, q, run, m)
	default:
		fail(http.StatusNotFound, unknownMethod, nil, "there is no method %q", m.Method)
	}
}

// named reads the header with a tool's name, which a client may pack.
func named(value string) string {
	if packed, ok := strings.CutPrefix(value, "=?base64?"); ok {
		if name, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(packed, "?=")); err == nil {
			return string(name)
		}
	}
	return value
}

func reply(w http.ResponseWriter, status int, r response) {
	r.Version = "2.0"
	if r.ID == nil {
		r.ID = json.RawMessage("null")
	}
	body, err := json.Marshal(r)
	if err != nil {
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(patience))
	w.WriteHeader(status)
	w.Write(body)
}

const (
	// patience is how long a guest may take to accept a piece of an answer.
	patience = 30 * time.Second
	// beat is how often an open answer shows that it is still coming. Whatever lies
	// between would take a silent connection for a dead one.
	beat = 15 * time.Second
)

// call does one call and streams the answer, since the owner may take hours to
// decide.
func (s *Server) call(w http.ResponseWriter, q *http.Request, run string, m message) {
	ctx, cancel := context.WithCancel(q.Context())
	defer cancel()
	answered := make(chan Answer, 1)
	go func() { answered <- s.Do(ctx, run, Call{m.Params.Name, m.Params.Arguments}) }()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	conn := http.NewResponseController(w)
	send := func(text string) {
		conn.SetWriteDeadline(time.Now().Add(patience))
		_, err := io.WriteString(w, text)
		if errors.Join(err, conn.Flush()) != nil {
			cancel()
		}
	}
	send(": Bulkhead has the call\n\n")
	alive := time.NewTicker(beat)
	defer alive.Stop()
	for {
		select {
		case <-alive.C:
			send(": it still waits\n\n")
		case a := <-answered:
			r := response{Version: "2.0", ID: m.ID, Result: map[string]any{"resultType": "complete", "isError": a.Failed,
				"content": []any{map[string]string{"type": "text", "text": a.Text}}}}
			body, err := json.Marshal(r)
			if err == nil {
				send("event: message\ndata: " + string(body) + "\n\n")
			}
			return
		}
	}
}
