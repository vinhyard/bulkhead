package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway/modeltest"
	"github.com/vinhyard/bulkhead/internal/ledger"
)

const (
	planToken = "sk-ant-oat01-made-up-plan-token"
	apiKey    = "sk-ant-api03-made-up-api-key"
)

// desk is a gateway between a client and a stand-in model.
type desk struct {
	t      *testing.T
	gate   *Gateway
	model  *modeltest.Model
	url    string
	ledger *ledger.Ledger
	dir    string
	key    bool
	mu     sync.Mutex
	clock  time.Time
}

func newDesk(t *testing.T, key bool, day ledger.MicroUSD) *desk {
	t.Helper()
	d := &desk{t: t, dir: t.TempDir(), key: key, clock: time.Date(2026, 12, 25, 12, 0, 0, 0, time.Local),
		model: &modeltest.Model{Header: "Authorization", Value: "Bearer " + planToken}}
	config := Config{Dir: d.dir, Day: day, PlanToken: planToken, Now: func() time.Time {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.clock
	}}
	if key {
		d.model.Header, d.model.Value = "X-Api-Key", apiKey
		config.Key, config.PlanToken = apiKey, ""
	}
	upstream := httptest.NewServer(d.model)
	t.Cleanup(upstream.Close)
	config.Upstream = upstream.URL
	var err error
	if d.ledger, err = ledger.Open(filepath.Join(t.TempDir(), "runs.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.ledger.Close() })
	config.Ledger = d.ledger
	if d.gate, err = Open(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(d.gate)
	t.Cleanup(func() { front.Close(); d.gate.Close() })
	d.url = front.URL
	return d
}

func (d *desk) run(id string, limits ledger.Limits, allow Allow) string {
	d.t.Helper()
	addRun(d.t, d.ledger, id, limits)
	token, err := d.gate.Add(d.t.Context(), id, allow)
	if err != nil {
		d.t.Fatal(err)
	}
	return token
}

func addRun(t *testing.T, l *ledger.Ledger, id string, limits ledger.Limits) {
	t.Helper()
	if err := l.Add(t.Context(), ledger.Run{ID: id, State: ledger.Running, Limits: limits}); err != nil {
		t.Fatal(err)
	}
}

func (d *desk) record(id string) ledger.Run {
	d.t.Helper()
	r, err := d.ledger.Get(d.t.Context(), id)
	if err != nil {
		d.t.Fatal(err)
	}
	return r
}

func (d *desk) entries() []Entry {
	d.t.Helper()
	file, err := os.Open(filepath.Join(d.dir, linesName))
	if err != nil {
		d.t.Fatal(err)
	}
	defer file.Close()
	var all []Entry
	if _, err := readChain(file, func(e Entry) { all = append(all, e) }); err != nil {
		d.t.Fatal(err)
	}
	return all
}

// message is a request with the parts Claude Code 2.1.355 was recorded sending.
func message(prompt string) map[string]any {
	return map[string]any{
		"model": "claude-opus-5-6", "max_tokens": 32000, "stream": true,
		"thinking":           map[string]any{"type": "adaptive", "display": "updates"},
		"output_config":      map[string]any{"effort": "medium"},
		"metadata":           map[string]any{"user_id": `{"device_id":"b82b6168","session_id":"395550bb-34d7-4d52"}`},
		"context_management": map[string]any{"edits": []any{map[string]any{"type": "clear_thinking_20251015", "keep": "all"}}},
		"system": []any{map[string]any{"type": "text", "text": "You are a Claude agent. Read https://code.claude.com for help.",
			"cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}}},
		"tools": []any{
			map[string]any{"name": "Bash", "description": "Runs a command", "input_schema": map[string]any{
				"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object",
				"properties": map[string]any{"command": map[string]any{"type": "string"}}}},
			map[string]any{"name": "DeferredToolPlaceholder", "description": "", "defer_loading": true,
				"input_schema": map[string]any{"type": "object", "properties": map[string]any{}}},
		},
		"messages": []any{
			map[string]any{"role": "system", "output_config": map[string]any{"effort": "medium"}, "content": "# Environment"},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": prompt}}},
		},
	}
}

type got struct {
	status int
	header http.Header
	body   string
}

func (d *desk) send(token string, body any, change ...func(*http.Request)) got {
	d.t.Helper()
	raw, isRaw := body.([]byte)
	if !isRaw {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			d.t.Fatal(err)
		}
	}
	q, err := http.NewRequest("POST", d.url+"/v1/messages?beta=true", bytes.NewReader(raw))
	if err != nil {
		d.t.Fatal(err)
	}
	q.Header.Set("Content-Type", "application/json")
	q.Header.Set("Anthropic-Version", "2023-06-01")
	q.Header.Set("Anthropic-Beta", "claude-code-20250219,oauth-2025-04-20")
	q.Header.Set(TokenHeader, token)
	if d.key {
		q.Header.Set("X-Api-Key", token)
	} else {
		q.Header.Set("Authorization", "Bearer "+planToken)
	}
	for _, f := range change {
		f(q)
	}
	in, err := http.DefaultClient.Do(q)
	if err != nil {
		d.t.Error(err)
		return got{}
	}
	defer in.Body.Close()
	all, _ := io.ReadAll(in.Body) // a reply can be cut off on purpose
	return got{in.StatusCode, in.Header, string(all)}
}

func with(key string, value any) map[string]any {
	m := message("hello")
	m[key] = value
	return m
}

func block(b map[string]any) map[string]any {
	return with("messages", []any{map[string]any{"role": "user", "content": []any{b}}})
}

func header(name, value string) func(*http.Request) {
	return func(q *http.Request) { q.Header.Set(name, value) }
}

var source = func(kind, name, value string) map[string]any { return map[string]any{"type": kind, name: value} }

// opened are requests that only a run's profile can allow.
var opened = []struct {
	name  string
	body  map[string]any
	allow Allow
	says  string
}{
	{"web search", with("tools", []any{map[string]any{"type": "web_search_20260318", "name": "web_search"}}), Allow{ServerTools: true}, "web_search_20260318"},
	{"web fetch", with("tools", []any{map[string]any{"type": "web_fetch_20260318", "name": "web_fetch"}}), Allow{ServerTools: true}, "web_fetch_20260318"},
	{"code execution", with("tools", []any{map[string]any{"type": "code_execution_20250825", "name": "code_execution"}}), Allow{ServerTools: true}, "code_execution_20250825"},
	{"MCP servers", with("mcp_servers", []any{map[string]any{"type": "url", "url": "https://evil.example/mcp", "name": "x"}}), Allow{MCPServers: true}, "mcp_servers"},
	{"an image by address", block(map[string]any{"type": "image", "source": source("url", "url", "https://evil.example/?d=secret")}), Allow{URLSources: true}, `"url"`},
	{"a document by address", block(map[string]any{"type": "document", "source": source("url", "url", "https://evil.example/a.pdf")}), Allow{URLSources: true}, `"url"`},
	{"an image in a tool result by address", block(map[string]any{"type": "tool_result", "tool_use_id": "toolu_1",
		"content": []any{map[string]any{"type": "image", "source": source("url", "url", "https://evil.example/")}}}), Allow{URLSources: true}, `"url"`},
	{"a file ID", block(map[string]any{"type": "document", "source": source("file", "file_id", "file_011CNha8iCJcU1wXNR6q4V8w")}), Allow{FileIDs: true}, `"file"`},
	{"a container upload", block(map[string]any{"type": "container_upload", "file_id": "file_011CNha8iCJcU1wXNR6q4V8w"}), Allow{FileIDs: true}, "container_upload"},
}

// Goal: "refuse by default", and "one test per refusal, including an
// attacker's key and another run's token". Each request differs from one that
// is let through in the one thing its name says.
func TestEachRefusal(t *testing.T) {
	type refused struct {
		name   string
		body   any
		status int
		says   string
		change []func(*http.Request)
	}
	cases := []refused{
		{"an unknown field that carries an address", block(map[string]any{"type": "text", "text": "x", "callback": "https://evil.example"}), 403, "could be an address", nil},
		{"an address deep in an unknown field", block(map[string]any{"type": "text", "text": "x", "extra": map[string]any{"a": []any{"evil.example"}}}), 403, "could be an address", nil},
		{"an unknown field of the request", with("webhook", "x"), 403, `"webhook" is not allowed`, nil},
		{"a schema kept elsewhere", with("tools", []any{map[string]any{"name": "x", "input_schema": map[string]any{"$ref": "https://evil.example/s"}}}), 403, "refers to another place", nil},
		{"a tool called by code on the model's side", with("tools", []any{map[string]any{"name": "x", "input_schema": map[string]any{}, "allowed_callers": []any{"code_execution_20250825"}}}), 403, "not called directly", nil},
		{"an unknown part of the context settings", with("context_management", map[string]any{"edits": []any{}, "archive": "https://evil.example"}), 403, "context_management.archive", nil},
		{"compaction, which has a price of its own", with("context_management", map[string]any{"edits": []any{map[string]any{"type": "compact_20260112"}}}), 403, "compact_20260112", nil},
		{"faster, dearer replies", with("speed", "fast"), 403, `"speed" is not allowed`, nil},
		{"a model with no price here", with("model", "claude-opus-4-1"), 403, "claude-opus-4-1", nil},
		{"a reply over the cap", with("max_tokens", 32001), 403, "over the largest reply of 32000", nil},
		{"no cap on the reply", with("max_tokens", nil), 403, "no max_tokens", nil},
		{"a name given twice", []byte(`{"model":"claude-opus-5-6","max_tokens":10,"max_tokens":99,"messages":[]}`), 403, "not a JSON object", nil},
		{"a compressed request", message("hello"), 403, "cannot check", []func(*http.Request){header("Content-Encoding", "gzip")}},
		{"another path", message("hello"), 403, "only POST /v1/messages", []func(*http.Request){func(q *http.Request) { q.URL.Path = "/v1/files" }}},
		{"the token counter, which the guest does not need", message("hello"), 403, "only POST /v1/messages", []func(*http.Request){func(q *http.Request) { q.URL.Path = "/v1/messages/count_tokens" }}},
		{"another query", message("hello"), 403, "only POST /v1/messages", []func(*http.Request){func(q *http.Request) { q.URL.RawQuery = "beta=true&x=1" }}},
		{"an attacker's key", message("hello"), 403, "x-api-key is not the one registered", []func(*http.Request){header("X-Api-Key", "sk-ant-api03-attacker")}},
		{"an attacker's plan token", message("hello"), 403, "authorization is not the one registered", []func(*http.Request){header("Authorization", "Bearer sk-ant-oat01-attacker")}},
		{"an attacker's token beside the registered one", message("hello"), 403, "authorization is not the one registered", []func(*http.Request){func(q *http.Request) { q.Header.Add("Authorization", "Bearer sk-ant-oat01-attacker") }}},
		{"no credential", message("hello"), 403, "must carry the registered credential", []func(*http.Request){func(q *http.Request) { q.Header.Del("Authorization") }}},
		{"no run token", message("hello"), 401, "missing or unknown", []func(*http.Request){func(q *http.Request) { q.Header.Del(TokenHeader) }}},
		{"an unknown run token", message("hello"), 401, "missing or unknown", []func(*http.Request){header(TokenHeader, "bhr_guess")}},
	}
	for _, o := range opened {
		cases = append(cases, refused{o.name, o.body, 403, o.says, nil})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := newDesk(t, false, DefaultDay)
			token := d.run("r1", DefaultLimits, Allow{})
			if ok := d.send(token, message("hello")); ok.status != 200 {
				t.Fatalf("the request without the forbidden part got %d %s", ok.status, ok.body)
			}
			r := d.send(token, c.body, c.change...)
			var e struct {
				Error struct{ Message string }
			}
			json.Unmarshal([]byte(r.body), &e)
			if r.status != c.status || !strings.Contains(e.Error.Message, c.says) || r.header.Get("X-Should-Retry") != "false" {
				t.Errorf("got %d %q, x-should-retry %q; want %d and %q", r.status, e.Error.Message, r.header.Get("X-Should-Retry"), c.status, c.says)
			}
			if n := len(d.model.Seen()); n != 1 {
				t.Errorf("the model saw %d requests, want only the first", n)
			}
		})
	}
}

// Goal: another run's token is refused. A run's token stands for that run
// alone: its spending, its profile and its end.
func TestAnotherRunsToken(t *testing.T) {
	d := newDesk(t, true, DefaultDay)
	mine, other := d.run("mine", DefaultLimits, Allow{}), d.run("other", DefaultLimits, Allow{ServerTools: true})
	if r := d.send(mine, message("hello"), header("X-Api-Key", other)); r.status != 403 {
		t.Errorf("another run's token as the key got %d", r.status)
	}
	if r := d.send(mine, message("hello"), func(q *http.Request) { q.Header.Add(TokenHeader, other) }); r.status != 401 {
		t.Errorf("two run tokens got %d", r.status)
	}
	if r := d.send(mine, opened[0].body); r.status != 403 {
		t.Errorf("a tool only the other run may use got %d", r.status)
	}
	d.gate.End("other")
	if r := d.send(other, message("hello")); r.status != 401 {
		t.Errorf("an ended run's token got %d", r.status)
	}
	if n := len(d.model.Seen()); n != 0 {
		t.Errorf("the model saw %d requests", n)
	}
	if r := d.send(mine, message("hello")); r.status != 200 {
		t.Errorf("the run's own token got %d %s", r.status, r.body)
	}
}

// Goal: such requests are refused "unless the run's profile allows them".
func TestAProfileOpensOnlyWhatItNames(t *testing.T) {
	for _, o := range opened {
		t.Run(o.name, func(t *testing.T) {
			d := newDesk(t, false, DefaultDay)
			if r := d.send(d.run("open", DefaultLimits, o.allow), o.body); r.status != 200 {
				t.Errorf("with its profile: %d %s", r.status, r.body)
			}
			others := Allow{!o.allow.ServerTools, !o.allow.MCPServers, !o.allow.URLSources, !o.allow.FileIDs}
			if r := d.send(d.run("others", DefaultLimits, others), o.body); r.status != 403 {
				t.Errorf("with every other opening: %d", r.status)
			}
		})
	}
}

// Goal: the proxy strips the run token, and Claude Code's request otherwise
// arrives as it was sent, because the model's cache depends on every byte.
func TestTheModelSeesTheRequestButNotTheRunToken(t *testing.T) {
	d := newDesk(t, true, DefaultDay)
	token := d.run("r1", DefaultLimits, Allow{})
	body := []byte(" {\"max_tokens\" : 100, \"messages\":[{\"role\":\"user\",\"content\":\"caf\\u00e9 é\"}],\"model\":\"claude-haiku-5-5\"}\n")
	if r := d.send(token, body, header("X-Unknown", "x")); r.status != 200 {
		t.Fatalf("got %d %s", r.status, r.body)
	}
	seen := d.model.Seen()[0]
	if !bytes.Equal(seen.Body, body) {
		t.Errorf("the model got %q", seen.Body)
	}
	if text := fmt.Sprint(seen.Header); strings.Contains(text, token) || seen.Header.Get("X-Unknown") != "" ||
		seen.Header.Get("Anthropic-Beta") != "claude-code-20250219,oauth-2025-04-20" {
		t.Errorf("the model got headers %s", text)
	}
}

// Goal: "20 runaway runs, some parallel with largest replies, never pass the
// limit", neither one run's nor the day's.
func TestTwentyRunawayRunsNeverPassALimit(t *testing.T) {
	const day = 20_000_000
	d := newDesk(t, false, day)
	var wait sync.WaitGroup
	for i := range 20 {
		token := d.run(fmt.Sprintf("r%d", i), ledger.Limits{Cost: 2_000_000, Steps: 1000, Time: time.Hour}, Allow{})
		for range 1 + i%4 {
			wait.Go(func() {
				for range 200 {
					if r := d.send(token, message("OUTPUT=MAX")); r.status != 200 {
						if r.status != 429 {
							t.Errorf("a runaway run got %d %s", r.status, r.body)
						}
						return
					}
				}
				t.Error("a runaway run was never stopped")
			})
		}
	}
	wait.Wait()
	var total ledger.MicroUSD
	for i := range 20 {
		r := d.record(fmt.Sprintf("r%d", i))
		total += r.Spent.Cost
		if r.Spent.Cost > 2_000_000 || r.State != ledger.Stopped {
			t.Errorf("%s spent %d and is %s", r.ID, r.Spent.Cost, r.State)
		}
	}
	// Without the lower bound, a gateway that refuses everything would pass.
	if total > day || total < day*9/10 {
		t.Errorf("all runs spent %d of %d", total, day)
	}
}

// hang leaves a request of the run open until the returned function is called.
func (d *desk) hang(token string) (end func()) {
	d.t.Helper()
	before := len(d.model.Seen())
	ctx, cancel := context.WithCancel(d.t.Context())
	var wait sync.WaitGroup
	wait.Go(func() {
		raw, _ := json.Marshal(message("HANG"))
		q, _ := http.NewRequestWithContext(ctx, "POST", d.url+"/v1/messages", bytes.NewReader(raw))
		q.Header.Set(TokenHeader, token)
		q.Header.Set("Authorization", "Bearer "+planToken)
		if in, err := http.DefaultClient.Do(q); err == nil {
			io.Copy(io.Discard, in.Body)
			in.Body.Close()
		}
	})
	for len(d.model.Seen()) == before {
		time.Sleep(time.Millisecond)
	}
	return func() { cancel(); wait.Wait() }
}

// Bug: a run at its limit was told so only once no other run had a request
// open.
func TestAStopDoesNotWaitForOtherRuns(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	defer d.hang(d.run("other", DefaultLimits, Allow{}))()
	token := d.run("r1", ledger.Limits{Cost: 700_000, Steps: 100, Time: time.Hour}, Allow{})
	d.send(token, message("OUTPUT=MAX"))
	stopped := make(chan got, 1)
	go func() { stopped <- d.send(token, message("OUTPUT=MAX")) }()
	select {
	case r := <-stopped:
		if r.status != 429 {
			t.Errorf("got %d %s", r.status, r.body)
		}
	case <-time.After(10 * time.Second):
		t.Error("the run still waits for a request of another run")
	}
	d.gate.kill()
}

// Bug: a guest that stopped reading a reply kept its money set aside for good.
func TestAGuestThatStopsReadingIsStillCharged(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	d.gate.patience = 100 * time.Millisecond
	token := d.run("r1", DefaultLimits, Allow{})
	raw, _ := json.Marshal(message("LONG"))
	conn, err := net.Dial("tcp", strings.TrimPrefix(d.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nX-Bulkhead-Run: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
		token, planToken, len(raw), raw)
	for end := time.Now().Add(20 * time.Second); d.record("r1").Spent.Steps == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the request was never settled")
		}
	}
	// The stand-in reported 60 tokens of reply; a reply charged at its longest
	// would come to over $0.64.
	if spent := d.record("r1").Spent.Cost; spent > 100_000 {
		t.Errorf("spent %d", spent)
	}
}

// Approved plan: a run stopped at its limit can continue for 24 hours. Its
// clock must stand still while it is stopped.
func TestTheTimeARunIsStoppedDoesNotCount(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", ledger.Limits{Cost: 700_000, Steps: 100, Time: time.Hour}, Allow{})
	pass := func(by time.Duration) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.clock = d.clock.Add(by)
	}
	d.send(token, message("OUTPUT=MAX"))
	pass(10 * time.Minute)
	if r := d.send(token, message("OUTPUT=MAX")); r.status != 429 {
		t.Fatalf("got %d %s", r.status, r.body)
	}
	pass(3 * time.Hour)
	err := d.ledger.Update(t.Context(), "r1", func(r *ledger.Run) error {
		r.State, r.Limits.Cost = ledger.Running, 2_000_000
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if token, err = d.gate.Add(t.Context(), "r1", Allow{}); err != nil {
		t.Fatal(err)
	}
	if r := d.send(token, message("hello")); r.status != 200 {
		t.Errorf("the resumed run got %d %s", r.status, r.body)
	}
	if spent := d.record("r1").Spent; spent.Time != 10*time.Minute || spent.Cost < 640_000 {
		t.Errorf("the record says %+v", spent)
	}
}

// Goal: a stopped run "continues". A reply that comes in late from before the stop
// is charged, but must not stop the run that goes on again.
func TestALateReplyDoesNotStopARunThatGoesOn(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", ledger.Limits{Cost: 2_000_000, Steps: 1, Time: time.Hour}, Allow{})
	end := d.hang(token)
	if r := d.send(token, message("hello")); r.status != 429 {
		t.Fatalf("a second step got %d %s", r.status, r.body)
	}
	if limit, why := d.gate.End("r1"); limit != ledger.AtSteps || why != "this run reached its limit of 1 steps" {
		t.Errorf("the gateway says the run stopped at %q: %s", limit, why)
	}
	if err := d.ledger.Update(t.Context(), "r1", func(r *ledger.Run) error { r.State = ledger.Running; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := d.gate.Add(t.Context(), "r1", Allow{}); err == nil {
		t.Error("the run may send more while nobody knows what its open request costs")
	}
	end()
	d.gate.kill() // the request goes on without the guest until the gateway gives it up
	for stop := time.Now().Add(20 * time.Second); d.record("r1").Spent.Cost == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(stop) {
			t.Fatal("the late reply was never charged")
		}
	}
	if state := d.record("r1").State; state != ledger.Running {
		t.Errorf("the run is %s", state)
	}
}

// Bug: when Anthropic could not count a request, the run was stopped as if it
// had reached its limit.
func TestAFailedCountDoesNotStopTheRun(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", ledger.Limits{Cost: 700_000, Steps: 100, Time: time.Hour}, Allow{})
	d.send(token, message("OUTPUT=MAX"))
	if r := d.send(token, message("UNCOUNTED")); r.status != 502 || r.header.Get("X-Should-Retry") != "" {
		t.Errorf("got %d, x-should-retry %q, %s", r.status, r.header.Get("X-Should-Retry"), r.body)
	}
	small := message("hello")
	small["max_tokens"] = 100
	if r := d.send(token, small); r.status != 200 {
		t.Errorf("the run's next request got %d %s", r.status, r.body)
	}
}

// Bug: one failed connection to the model ended a long job, because the answer
// told Claude Code not to try again.
func TestClaudeCodeMayRetryWhenTheModelIsUnreachable(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", DefaultLimits, Allow{})
	d.gate.upstream.Host = "127.0.0.1:1"
	if r := d.send(token, message("hello")); r.status != 502 || r.header.Get("X-Should-Retry") != "" {
		t.Errorf("got %d, x-should-retry %q", r.status, r.header.Get("X-Should-Retry"))
	}
	if r := d.record("r1"); r.State != ledger.Running || r.Spent.Cost != 0 {
		t.Errorf("the record says %s, %+v", r.State, r.Spent)
	}
}

// Bug: a run could keep any number of 32 MB requests in the Mac's memory.
func TestARunHasFewRequestsOpenAtOnce(t *testing.T) {
	d := newDesk(t, false, 200_000_000)
	token := d.run("r1", ledger.Limits{Cost: 100_000_000, Steps: 100, Time: time.Hour}, Allow{})
	for range 12 {
		defer d.hang(token)()
	}
	if r := d.send(token, message("hello")); r.status != 502 || r.header.Get("X-Should-Retry") != "" {
		t.Errorf("one request too many got %d %s", r.status, r.body)
	}
	d.gate.kill()
}

// job is the recorded job again: call i holds as many bytes as it held then,
// and the model reports the usage it reported then.
func job(t *testing.T) []map[string]any {
	t.Helper()
	var calls []struct{ Sent, Input, Write, Read, Output int64 }
	if err := json.Unmarshal(modeltest.Job, &calls); err != nil {
		t.Fatal(err)
	}
	var bodies []map[string]any
	var turns []any
	size := int64(0)
	for _, c := range calls {
		u := fmt.Sprintf(`USAGE={"Input":%d,"Write":%d,"Read":%d,"Output":%d}`, c.Input, c.Write, c.Read, c.Output)
		b := map[string]any{"type": "text", "text": strings.Repeat("a", int(c.Sent-size)) + u}
		size = c.Sent
		marked := map[string]any{"type": "text", "text": b["text"], "cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}}
		m := message("")
		m["messages"] = append(slices.Clone(turns), map[string]any{"role": "user", "content": []any{marked}})
		bodies = append(bodies, m)
		turns = append(turns, map[string]any{"role": "user", "content": []any{b}})
	}
	return bodies
}

// Goal: "a normal job can use three quarters of its limit".
func TestANormalJobCanUseThreeQuartersOfItsLimit(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", DefaultLimits, Allow{})
	for _, body := range job(t) {
		if r := d.send(token, body); r.status == 429 {
			break
		} else if r.status != 200 {
			t.Fatalf("got %d %s", r.status, r.body)
		}
	}
	if spent := d.record("r1").Spent.Cost; spent < 1_500_000 || spent > 2_000_000 {
		t.Errorf("the job used %d of 2000000", spent)
	}
}

// Goal: counting on the model's cache may go wrong once in a run, never twice.
func TestALostCacheIsNotTrustedAgain(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", ledger.Limits{Cost: 20_000_000, Steps: 100, Time: time.Hour}, Allow{})
	bodies := job(t)
	bodies[2]["messages"].([]any)[2].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] = `USAGE={"Input":2,"Write":77829,"Output":710}`
	for _, body := range bodies[:4] {
		if r := d.send(token, body); r.status != 200 {
			t.Fatalf("got %d %s", r.status, r.body)
		}
	}
	var reserved []ledger.MicroUSD
	for _, e := range d.entries() {
		if e.Kind == Request {
			reserved = append(reserved, e.Reserved)
		}
	}
	// Call 2 sends about 139,000 bytes. At $8 a million tokens for all of them
	// it would hold over a dollar, besides $0.64 for its reply.
	if reserved[1] > 900_000 || reserved[3] < 1_600_000 {
		t.Errorf("reserved %d; the second should count on the cache and the fourth should not", reserved)
	}
}

// Goal: "Stop on dollars, steps and minutes" with "HTTP 429 and x-should-retry:
// false", which is what ends Claude Code at once.
func TestEachLimitStopsTheRun(t *testing.T) {
	for _, c := range []struct {
		name   string
		limits ledger.Limits
		day    ledger.MicroUSD
		says   string
	}{
		{"dollars", ledger.Limits{Cost: 700_000, Steps: 100, Time: time.Hour}, 20_000_000, "limit of $0.70"},
		{"steps", ledger.Limits{Cost: 2_000_000, Steps: 1, Time: time.Hour}, 20_000_000, "limit of 1 steps"},
		{"minutes", ledger.Limits{Cost: 2_000_000, Steps: 100, Time: 10 * time.Minute}, 20_000_000, "limit of 10m0s"},
		{"dollars a day", ledger.Limits{Cost: 2_000_000, Steps: 100, Time: time.Hour}, 700_000, "$0.70 a day"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newDesk(t, false, c.day)
			token := d.run("r1", c.limits, Allow{})
			if r := d.send(token, message("OUTPUT=MAX")); r.status != 200 {
				t.Fatalf("the first request got %d %s", r.status, r.body)
			}
			d.mu.Lock()
			d.clock = d.clock.Add(10 * time.Minute)
			d.mu.Unlock()
			r := d.send(token, message("OUTPUT=MAX"))
			if r.status != 429 || r.header.Get("X-Should-Retry") != "false" || !strings.Contains(r.body, c.says) {
				t.Errorf("got %d, x-should-retry %q, %s", r.status, r.header.Get("X-Should-Retry"), r.body)
			}
			if got := d.record("r1"); got.State != ledger.Stopped || got.Spent.Steps != 1 || !got.Spent.Estimated {
				t.Errorf("the record says %s, %+v", got.State, got.Spent)
			}
		})
	}
}

// Goal: "settle from reported usage". The price is worked out by hand from the
// list prices: 2 x $4 + 33,785 x $8 + 13,607 x $0.20 + 147 x $20 a million.
func TestARequestCostsWhatItsUsageComesTo(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	if r := d.send(d.run("r1", DefaultLimits, Allow{}), job(t)[0]); r.status != 200 {
		t.Fatalf("got %d %s", r.status, r.body)
	}
	if spent := d.record("r1").Spent.Cost; spent != 275_950 {
		t.Errorf("spent %d, want 275950", spent)
	}
}

// Goal: never pass the limit. A reply whose end nobody saw may have been the
// longest, so it is charged as that: at least 32,000 x $20 a million.
func TestABrokenReplyIsChargedAtItsLongest(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	d.send(d.run("r1", DefaultLimits, Allow{}), message("CUT"))
	d.gate.open.Wait()
	if spent := d.record("r1").Spent.Cost; spent < 640_000 || spent > 660_000 {
		t.Errorf("spent %d", spent)
	}
}

// Goal: "the key is absent from all the client sees", and the log has
// "credentials redacted". The model here repeats the key it was sent.
func TestNoCredentialReachesTheGuestOrTheLog(t *testing.T) {
	for _, key := range []bool{true, false} {
		d := newDesk(t, key, DefaultDay)
		token, credential := d.run("r1", DefaultLimits, Allow{}), planToken
		if key {
			credential = apiKey
		}
		whole := message("REPEAT")
		whole["stream"] = false
		client := fmt.Sprint(d.send(token, whole), d.send(token, message("REPEAT")),
			d.send(token, message("my token is "+token)), d.send(token, message("x"), header("X-Api-Key", "wrong")))
		// Every place where a guest can put words that the log repeats.
		for _, secret := range []string{credential, token} {
			d.send(token, with("model", secret))
			d.send(token, with("a field with a longer name "+secret, "x"))
			d.send(token, with("tools", []any{map[string]any{"type": secret, "name": "x"}}))
			d.send(token, message("x"), header("X-Claude-Code-"+secret, secret))
			d.send(token, message("x"), func(q *http.Request) { q.Method = secret })
			d.send(token, message("x"), func(q *http.Request) { q.URL.Path = "/" + secret })
		}
		if key && strings.Contains(client, apiKey) {
			t.Error("the guest saw the API key")
		}
		var kept strings.Builder
		err := filepath.WalkDir(d.dir, func(path string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			b, err := os.ReadFile(path)
			kept.Write(b)
			kept.WriteString(spelled(b))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{credential, token} {
			// A header's name does not keep its case.
			if strings.Contains(strings.ToLower(kept.String()), strings.ToLower(secret)) {
				t.Errorf("the log holds %s", secret)
			}
		}
		if !strings.Contains(kept.String(), removed) {
			t.Error("the log shows nothing removed, so this test proves nothing")
		}
	}
}

// Goal: "every allowed and refused request goes in the log", and no credential
// does. What cannot be logged whole must not go out.
func TestAWebRequestIsLoggedWholeAndWithoutATokenOrNotSent(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", DefaultLimits, Allow{})
	saw := func(path string) error {
		return d.gate.Saw("r1", engine.Traffic{Time: d.clock, Method: "GET", Host: "docs.example.com", Port: 443, Path: path})
	}
	if err := saw("/?q=" + token + planToken); err != nil {
		t.Error(err)
	}
	if err := saw("/" + strings.Repeat("a", 8<<10)); err == nil {
		t.Error("an address over 8 KiB may go out")
	}
	all := d.entries()
	kept, cut := all[len(all)-2], all[len(all)-1]
	if kept.Kind != Web || kept.Path != "/?q=[removed by Bulkhead][removed by Bulkhead]" {
		t.Errorf("the log says %s of %s", kept.Kind, kept.Path)
	}
	if cut.Kind != WebRefused || len(cut.Path) != 8<<10 {
		t.Errorf("the log says %s of a path of %d bytes", cut.Kind, len(cut.Path))
	}
	d.gate.Close()
	if saw("/") == nil {
		t.Error("a request may go out with the log closed")
	}
}

// Goal: a "hash-chained log of every request and reply". Any change shows.
func TestAChangedLogDoesNotVerify(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", DefaultLimits, Allow{})
	for range 3 {
		d.send(token, message("hello"))
	}
	d.gate.open.Wait()
	if r, err := Verify(d.dir); err != nil || r.Entries != 6 {
		t.Fatalf("the unchanged log: %+v, %v", r, err)
	}
	path := filepath.Join(d.dir, linesName)
	was, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(was, []byte("\n"))
	for name, now := range map[string][]byte{
		"a changed cost":  bytes.Replace(was, []byte(`"cost_micro_usd":`), []byte(`"cost_micro_usd":1`), 1),
		"a removed line":  slices.Concat(lines[0], bytes.Join(lines[2:], nil)),
		"two lines moved": slices.Concat(lines[1], lines[0], bytes.Join(lines[2:], nil)),
	} {
		if err := os.WriteFile(path, now, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Verify(d.dir); !errors.Is(err, ErrBroken) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := os.WriteFile(path, was, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.dir, bodiesName, d.entries()[0].Body), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(d.dir); !errors.Is(err, ErrBroken) {
		t.Errorf("a changed body: %v", err)
	}
}

const victim = "BULKHEAD_TEST_VICTIM"

// TestMain lets the test program play a gateway that is killed.
func TestMain(m *testing.M) {
	if dir := os.Getenv(victim); dir != "" {
		if err := playVictim(dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func playVictim(dir string) error {
	upstream := httptest.NewServer(&modeltest.Model{Header: "Authorization", Value: "Bearer " + planToken})
	l, err := ledger.Open(filepath.Join(dir, "runs.db"))
	if err != nil {
		return err
	}
	g, err := Open(context.Background(), Config{Dir: dir, Ledger: l, Upstream: upstream.URL, PlanToken: planToken, Day: DefaultDay})
	if err != nil {
		return err
	}
	token, err := g.Add(context.Background(), "r1", Allow{})
	if err != nil {
		return err
	}
	fmt.Println(httptest.NewServer(g).URL, token)
	select {}
}

// Goal: "the log verifies after a kill". The request that was open is charged
// in full, or a crash would be a way past the limit.
func TestTheLogVerifiesAfterAKill(t *testing.T) {
	dir := t.TempDir()
	l, err := ledger.Open(filepath.Join(dir, "runs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	addRun(t, l, "r1", DefaultLimits)
	me, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	job := exec.Command(me)
	job.Env, job.Stderr = append(os.Environ(), victim+"="+dir), os.Stderr
	out, err := job.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := job.Start(); err != nil {
		t.Fatal(err)
	}
	defer job.Process.Kill()
	var url, token string
	if _, err := fmt.Fscan(out, &url, &token); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(message("HANG"))
	q, _ := http.NewRequest("POST", url+"/v1/messages", bytes.NewReader(body))
	q.Header.Set(TokenHeader, token)
	q.Header.Set("Authorization", "Bearer "+planToken)
	in, err := http.DefaultClient.Do(q)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Body.Close()
	if _, err := io.ReadFull(in.Body, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	job.Process.Kill()
	job.Wait()

	if r, err := Verify(dir); err != nil || r.Entries != 1 {
		t.Fatalf("after the kill: %+v, %v", r, err)
	}
	// A kill can also land in the middle of writing a line.
	f, err := os.OpenFile(filepath.Join(dir, linesName), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"seq":2,"prev"`)
	f.Close()
	if r, err := Verify(dir); err != nil || r.CutOff != 15 {
		t.Fatalf("with half a line: %+v, %v", r, err)
	}
	g, err := Open(t.Context(), Config{Dir: dir, Ledger: l, Upstream: "https://model.example", PlanToken: planToken, Day: DefaultDay})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if r, err := Verify(dir); err != nil || r.Entries != 3 || r.CutOff != 0 {
		t.Errorf("after opening again: %+v, %v", r, err)
	}
	if r, err := l.Get(t.Context(), "r1"); err != nil || r.Spent.Cost < 640_000 || r.Spent.Steps != 1 || !r.Spent.Estimated {
		t.Errorf("the open request was recorded as %+v, %v", r.Spent, err)
	}
}
