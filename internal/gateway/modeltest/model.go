// Package modeltest is a stand-in for the Messages API. It costs nothing, and
// the gateway's tests and the VM checks share it.
//
// Words in the last prompt tell it what to do:
//
//	OUTPUT=MAX    report a reply as long as max_tokens allows
//	USAGE={...}   report this usage
//	REPEAT        say the credential it was sent, one character at a time
//	HANG          start a reply and never finish it
//	CUT           break the connection in the middle of a reply
//	LONG          stream eight million bytes
//	UNCOUNTED     fail to count this prompt's tokens
//	CMD<<...>>    ask Claude Code to run a command, once
//	TIMES=5       have it run the command so many times instead, one after another
//	CALL<<NAME {...}>>
//	              ask it to call the tool of that name with this input. With one of
//	              these in the prompt, each CALL and CMD is a step, done in order
//	SAY<<...>>    say this instead of the usual reply
//	LOOP<<...>>   ask for it again and again, without end
//	RUN=name      note the request under this name
package modeltest

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Job holds the sizes of one real job, one line a call: the bytes Claude Code
// sent and the usage Anthropic reported, on Claude Opus with an hour's cache.
//
//go:embed job.json
var Job []byte

// Seen is one request that reached the model.
type Seen struct {
	Path   string
	Header http.Header
	Body   []byte
	// Run is the name the prompt gave, and Usage what the reply reports, both
	// for a Messages request that was answered.
	Run   string
	Model string
	Usage map[string]any
}

// Model is the stand-in. It answers 401 to any credential but its own.
type Model struct {
	// Header and Value are the credential it takes.
	Header, Value string

	mu   sync.Mutex
	seen []Seen
}

// Seen returns every request so far.
func (m *Model) Seen() []Seen {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Seen(nil), m.seen...)
}

var (
	command = regexp.MustCompile(`(?s)(CMD|LOOP)<<(.*?)>>`)
	step    = regexp.MustCompile(`(?s)(CMD|CALL)<<(.*?)>>`)
	times   = regexp.MustCompile(`TIMES=(\d+)`)
	say     = regexp.MustCompile(`(?s)SAY<<(.*?)>>`)
	named   = regexp.MustCompile(`RUN=(\w+)`)
	usage   = regexp.MustCompile(`USAGE=(\{.*\})`)
)

type block struct {
	Type    string
	Text    string
	Content json.RawMessage
}

func (m *Model) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	body, err := io.ReadAll(q.Body)
	if err != nil {
		return
	}
	m.mu.Lock()
	at := len(m.seen)
	m.seen = append(m.seen, Seen{Path: q.URL.RequestURI(), Header: q.Header.Clone(), Body: body})
	m.mu.Unlock()
	if q.Header.Get(m.Header) != m.Value {
		answer(w, http.StatusUnauthorized, map[string]any{"type": "error",
			"error": map[string]string{"type": "authentication_error", "message": "not the registered credential"}})
		return
	}
	// In the measured jobs, one token took 2.36 bytes or more.
	tokens := len(body) * 100 / 236
	if q.URL.Path == "/v1/messages/count_tokens" {
		if bytes.Contains(body, []byte("UNCOUNTED")) {
			answer(w, 529, map[string]any{"type": "error",
				"error": map[string]string{"type": "overloaded_error", "message": "Overloaded"}})
			return
		}
		answer(w, http.StatusOK, map[string]any{"input_tokens": tokens})
		return
	}
	var r struct {
		Model     string
		MaxTokens int64 `json:"max_tokens"`
		Stream    bool
		Messages  []struct{ Content json.RawMessage }
		Tools     []struct{ Name string }
	}
	if err := json.Unmarshal(body, &r); err != nil {
		answer(w, http.StatusBadRequest, map[string]any{"type": "error",
			"error": map[string]string{"type": "invalid_request_error", "message": err.Error()}})
		return
	}
	var said []string
	ran := 0
	for _, message := range r.Messages {
		var one string
		var blocks []block
		if json.Unmarshal(message.Content, &one) == nil {
			said = append(said, one)
		} else if json.Unmarshal(message.Content, &blocks) == nil {
			for _, b := range blocks {
				said = append(said, b.Text)
				if b.Type == "tool_result" {
					ran++
				}
			}
		}
	}
	all := strings.Join(said, "\n")
	last := ""
	if len(said) > 0 {
		last = said[len(said)-1]
	}

	output := int64(60)
	if strings.Contains(last, "OUTPUT=MAX") {
		output = r.MaxTokens
	}
	used := map[string]any{"input_tokens": tokens}
	if found := usage.FindStringSubmatch(last); found != nil {
		var given struct{ Input, Write, Read, Output int64 }
		if json.Unmarshal([]byte(found[1]), &given) == nil {
			output = min(given.Output, r.MaxTokens)
			used = map[string]any{"input_tokens": given.Input, "cache_creation_input_tokens": given.Write,
				"cache_read_input_tokens": given.Read,
				"cache_creation":          map[string]any{"ephemeral_5m_input_tokens": 0, "ephemeral_1h_input_tokens": given.Write}}
		}
	}
	words := []string{"Stand-in ", "model ", "streams ", "this ", "reply. "}
	if strings.Contains(last, "REPEAT") {
		words = strings.Split(m.Value, "")
	}
	if found := say.FindStringSubmatch(all); found != nil {
		words = []string{found[1]}
	}
	wanted := 1
	if found := times.FindStringSubmatch(all); found != nil {
		wanted, _ = strconv.Atoi(found[1])
	}
	found := command.FindStringSubmatch(all)
	if steps := step.FindAllStringSubmatch(all, -1); steps != nil && strings.Contains(all, "CALL<<") {
		wanted = len(steps)
		found = steps[min(ran, wanted-1)]
	}
	var tool map[string]any
	if found != nil && (ran < wanted || found[1] == "LOOP") && len(r.Tools) > 0 {
		tool = map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", time.Now().UnixNano()), "name": "Bash",
			"input": map[string]any{"command": found[2], "description": "check step"}}
		if name, input, _ := strings.Cut(found[2], " "); found[1] == "CALL" {
			tool["name"], tool["input"] = name, json.RawMessage(input)
		}
	}
	stop := "end_turn"
	if tool != nil {
		stop = "tool_use"
	}
	if strings.Contains(last, "LONG") {
		words = slices.Repeat([]string{strings.Repeat("a", 8000)}, 1000)
	}
	reported := maps.Clone(used)
	reported["output_tokens"] = output
	name := ""
	if found := named.FindStringSubmatch(all); found != nil {
		name = found[1]
	}
	m.mu.Lock()
	m.seen[at].Run, m.seen[at].Model, m.seen[at].Usage = name, r.Model, reported
	m.mu.Unlock()
	used["output_tokens"] = 1
	message := map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": r.Model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": used}
	if !r.Stream {
		content := []any{map[string]any{"type": "text", "text": strings.Join(words, "")}}
		if tool != nil {
			content = append(content, tool)
		}
		used["output_tokens"], message["content"], message["stop_reason"] = output, content, stop
		answer(w, http.StatusOK, message)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event string, data map[string]any) {
		data["type"] = event
		var line bytes.Buffer
		if json.NewEncoder(&line).Encode(data) == nil {
			fmt.Fprintf(w, "event: %s\ndata: %s\n", event, line.Bytes())
			http.NewResponseController(w).Flush()
		}
	}
	send("message_start", map[string]any{"message": message})
	send("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
	for i, word := range words {
		send("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": word}})
		if i == 0 && strings.Contains(last, "HANG") {
			<-q.Context().Done()
			return
		}
		if i == 0 && strings.Contains(last, "CUT") {
			panic(http.ErrAbortHandler)
		}
	}
	send("content_block_stop", map[string]any{"index": 0})
	if tool != nil {
		input, _ := json.Marshal(tool["input"])
		tool["input"] = map[string]any{}
		send("content_block_start", map[string]any{"index": 1, "content_block": tool})
		send("content_block_delta", map[string]any{"index": 1,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
		send("content_block_stop", map[string]any{"index": 1})
	}
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": output}})
	send("message_stop", map[string]any{})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
