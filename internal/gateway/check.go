package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Allow lists what a run's network profile opens beyond plain Messages calls.
// Each lets the model's side reach another place, or read what the gateway
// never saw, so the zero value allows none.
//
// It also costs the promise of a hard limit: nobody can know beforehand what a
// fetched page or a search adds to the price. Such a request reserves all the
// run has left, and can still pass it.
type Allow struct {
	ServerTools bool // tools that run on Anthropic's side, such as web search
	MCPServers  bool
	URLSources  bool // images and documents named by address
	FileIDs     bool // files uploaded to Anthropic earlier
}

// Largest things the gateway takes.
const (
	maxReply = 32_000   // tokens; CLAUDE_CODE_MAX_OUTPUT_TOKENS in the guest
	maxBody  = 32 << 20 // bytes; the Messages API's own limit
)

// The most tokens things can add that their bytes do not show.
const (
	imageTokens = 5_000 // an image is scaled down to at most 4,784
	fixedTokens = 1_000 // Anthropic's own instructions for using tools
)

// call is a Messages request that passed the checks.
type call struct {
	top       map[string]jsontext.Value
	model     model
	modelName string
	maxTokens int64
	budget    int64 // tokens promised to thinking; maxTokens must stay above
	stream    bool

	estimate estimate
	mustAsk  bool // holds a PDF, whose tokens only Anthropic's counter knows
	open     bool // uses something from Allow, so its price has no upper end
	prefix   prefix
}

// refusal is a reason a request is not let through. Its text goes to the guest
// and the log, and may hold any words of the guest's: Gateway.refuse removes
// secrets from it and then shortens it, because a secret cut short is not found.
type refusal string

func (r refusal) Error() string { return string(r) }

func refuse(format string, args ...any) error { return refusal(fmt.Sprintf(format, args...)) }

// object is a JSON object whose values are still the bytes the guest sent.
type object = map[string]jsontext.Value

// check reads a request body and refuses it unless every part of it is known
// to be harmless. beta is the anthropic-beta header, which can change what the
// model's cache holds.
//
// It reads the bytes strictly: a name given twice, or text that is not UTF-8,
// is an error. Otherwise Anthropic could read another request than was checked.
func check(body []byte, beta string, allow Allow) (*call, error) {
	c := &checker{allow: allow, call: &call{}}
	if err := json.Unmarshal(body, &c.top); err != nil || c.top == nil {
		return nil, refuse("the request is not a JSON object the gateway can read")
	}
	if err := c.request(beta); err != nil {
		return nil, err
	}
	return c.call, nil
}

type checker struct {
	*call
	allow Allow
	media int // bytes of images, counted by imageTokens instead
	pics  int64
}

// request checks the parts of a request. A field it does not know is refused
// even if it looks harmless, because it could change the price.
func (c *checker) request(beta string) error {
	for name := range c.top {
		if !slices.Contains(topFields, name) {
			if name == "mcp_servers" && c.allow.MCPServers {
				c.open = true
				continue
			}
			return refuse("the field %q is not allowed", name)
		}
	}
	if err := json.Unmarshal(c.top["model"], &c.modelName); err != nil {
		return refuse("the request names no model")
	}
	var known bool
	if c.model, known = models[c.modelName]; !known {
		return refuse("the model %q is not allowed", c.modelName)
	}
	if v := c.top["max_tokens"]; isNull(v) || json.Unmarshal(v, &c.maxTokens) != nil || c.maxTokens < 0 {
		return refuse("the request sets no max_tokens")
	}
	if c.maxTokens > maxReply {
		return refuse("max_tokens is %d, over the largest reply of %d; set CLAUDE_CODE_MAX_OUTPUT_TOKENS=%[2]d",
			c.maxTokens, maxReply)
	}
	if v, ok := c.top["stream"]; ok {
		if err := json.Unmarshal(v, &c.stream); err != nil {
			return refuse("stream must be true or false")
		}
	}
	if err := c.settings(); err != nil {
		return err
	}
	if err := c.tools(); err != nil {
		return err
	}
	if err := c.content("system", c.top["system"], nil); err != nil {
		return err
	}
	return c.messages(beta)
}

// topFields are the fields of a request that Claude Code uses, none of which
// changes the price of a token or reaches another place by itself.
var topFields = []string{
	"model", "max_tokens", "messages", "system", "tools", "tool_choice", "stream", "metadata", "thinking",
	"output_config", "context_management", "cache_control", "stop_sequences", "temperature", "top_p", "top_k",
	"diagnostics",
}

func (c *checker) settings() error {
	for _, name := range []string{"tool_choice", "temperature", "top_p", "top_k", "diagnostics"} {
		if err := inert(name, c.top[name]); err != nil {
			return err
		}
	}
	if err := fields("metadata", c.top["metadata"], "user_id"); err != nil {
		return err
	}
	if err := fields("thinking", c.top["thinking"], "type", "display", "budget_tokens"); err != nil {
		return err
	}
	var thinking struct {
		Budget int64 `json:"budget_tokens"`
	}
	if v, ok := c.top["thinking"]; ok {
		if err := json.Unmarshal(v, &thinking); err != nil {
			return refuse("thinking has a value the gateway cannot read")
		}
		c.budget = thinking.Budget
	}
	if err := c.cacheControl(c.top["cache_control"]); err != nil {
		return err
	}
	if v, ok := c.top["output_config"]; ok {
		var config object
		if err := json.Unmarshal(v, &config); err != nil {
			return refuse("output_config must be an object")
		}
		for name, v := range config {
			if name == "format" {
				if err := schema(v); err != nil {
					return err
				}
			} else if err := inert("output_config."+name, v); err != nil {
				return err
			}
		}
	}
	if v, ok := c.top["context_management"]; ok {
		var management object
		if err := json.Unmarshal(v, &management); err != nil {
			return refuse("context_management must be an object")
		}
		for name := range management {
			if name != "edits" {
				return refuse("the field %q is not allowed", "context_management."+name)
			}
		}
		var edits []object
		if v := management["edits"]; !isNull(v) && json.Unmarshal(v, &edits) != nil {
			return refuse("context_management must hold a list of edits")
		}
		for _, edit := range edits {
			// Compaction would run the model once more, at a price of its own.
			if kind := text(edit["type"]); !strings.HasPrefix(kind, "clear_") {
				return refuse("the context edit %q is not allowed", kind)
			}
			if err := inert("context_management", encode(edit)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *checker) tools() error {
	var tools []object
	if v, ok := c.top["tools"]; ok {
		if err := json.Unmarshal(v, &tools); err != nil {
			return refuse("tools must be a list of objects")
		}
	}
	for _, tool := range tools {
		kind := text(tool["type"])
		switch {
		case kind == "" && isNull(tool["type"]) || kind == "custom":
		case kind == "mcp_toolset" && c.allow.MCPServers, kind != "mcp_toolset" && c.allow.ServerTools:
			c.open = true
			continue
		default:
			// Every tool with a type of its own is defined by Anthropic, and most
			// of them run there. Claude Code defines its own tools itself.
			return refuse("the tool type %q is not allowed", kind)
		}
		for name, v := range tool {
			var err error
			switch name {
			case "type", "name", "description", "input_examples":
			case "input_schema":
				err = schema(v)
			case "cache_control":
				err = c.cacheControl(v)
			case "allowed_callers":
				// Any other caller is code that runs on Anthropic's side.
				if !bytes.Equal(compact(v), []byte(`["direct"]`)) {
					err = refuse("a tool that is not called directly is not allowed")
				}
			default:
				err = inert("tools."+name, v)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *checker) messages(beta string) error {
	var messages []object
	if err := json.Unmarshal(c.top["messages"], &messages); err != nil {
		return refuse("messages must be a list of objects")
	}
	c.prefix.start(c.top, beta)
	for _, m := range messages {
		role := text(m["role"])
		if !slices.Contains([]string{"user", "assistant", "system"}, role) {
			return refuse("the message role %q is not allowed", role)
		}
		for name, v := range m {
			if name == "role" || name == "content" {
				continue
			}
			if err := inert("messages."+name, v); err != nil {
				return err
			}
			c.prefix.add(name, object{name: v}, nil, int64(len(v)))
		}
		if err := c.content("messages", m["content"], func(b object, tokens int64) {
			c.prefix.add(role, b, b["cache_control"], tokens)
		}); err != nil {
			return err
		}
	}
	if !isNull(c.top["cache_control"]) {
		c.prefix.mark(c.top["cache_control"])
	}
	size := 0
	for _, v := range c.top {
		size += len(v)
	}
	c.estimate.fresh = c.tokens(size) + fixedTokens
	return nil
}

// tokens is the most tokens that size bytes of the request read so far can
// make: one for each byte, but an image counts by its picture.
func (c *checker) tokens(size int) int64 { return int64(size-c.media) + c.pics*imageTokens }

// content checks a text or a list of blocks, and passes each block to seen
// with the most tokens it can make.
func (c *checker) content(where string, v jsontext.Value, seen func(b object, tokens int64)) error {
	if isNull(v) {
		return nil
	}
	if v.Kind() == '"' {
		if seen != nil {
			seen(object{"type": jsontext.Value(`"text"`), "text": v}, int64(len(v)))
		}
		return nil
	}
	var blocks []object
	if err := json.Unmarshal(v, &blocks); err != nil {
		return refuse("%s holds something that is not text or a block", where)
	}
	for _, b := range blocks {
		before := c.tokens(0)
		if err := c.block(b); err != nil {
			return err
		}
		if seen != nil {
			size := 0
			for _, v := range b {
				size += len(v)
			}
			seen(b, c.tokens(size)-before)
		}
	}
	return nil
}

// blockFields are the blocks Claude Code sends and those of their fields that
// hold plain text, where an address is only words.
var blockFields = map[string][]string{
	"text":              {"text"},
	"image":             {},
	"document":          {"title", "context"},
	"thinking":          {"thinking", "signature"},
	"redacted_thinking": {"data"},
	"tool_use":          {"id", "name", "input"},
	"tool_result":       {"tool_use_id"},
	"tool_reference":    {"tool_name"},
}

func (c *checker) block(b object) error {
	kind := text(b["type"])
	plain, known := blockFields[kind]
	if !known {
		switch {
		case c.allow.MCPServers && strings.HasPrefix(kind, "mcp_tool_"),
			c.allow.ServerTools && (kind == "server_tool_use" || strings.HasSuffix(kind, "_tool_result")),
			c.allow.FileIDs && kind == "container_upload":
			c.open = true
			return nil
		}
		return refuse("a block of type %q is not allowed", kind)
	}
	for name, v := range b {
		var err error
		switch {
		case name == "type" || slices.Contains(plain, name):
		case name == "cache_control":
			err = c.cacheControl(v)
		case name == "source" && (kind == "image" || kind == "document"):
			err = c.source(kind, v)
		case name == "content" && kind == "tool_result":
			err = c.content("a tool result", v, nil)
		case name == "citations" && c.allow.ServerTools:
		default:
			err = inert(kind+"."+name, v)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *checker) source(block string, v jsontext.Value) error {
	var source object
	if err := json.Unmarshal(v, &source); err != nil {
		return refuse("a %s has a source that is not an object", block)
	}
	kind := text(source["type"])
	names := []string{"type", "media_type", "data"}
	switch {
	case kind == "base64" && block == "image":
		c.media += len(source["data"])
		c.pics++
	case kind == "base64":
		c.media += len(source["data"])
		c.mustAsk = true
	case kind == "text":
	case kind == "content":
		names = []string{"type", "content"}
		if err := c.content("a document", source["content"], nil); err != nil {
			return err
		}
	case kind == "url" && c.allow.URLSources, kind == "file" && c.allow.FileIDs:
		c.open = true
		return nil
	default:
		return refuse("the %s source type %q is not allowed", block, kind)
	}
	return fields(block+".source", v, names...)
}

func (c *checker) cacheControl(v jsontext.Value) error {
	if isNull(v) {
		return nil
	}
	if text(mustObject(v)["ttl"]) == "1h" {
		c.estimate.hour = true
	}
	return inert("cache_control", v)
}

// fields refuses names other than those listed, if what they hold could name
// a place. The values of the listed ones are not looked at.
func fields(where string, v jsontext.Value, known ...string) error {
	if isNull(v) {
		return nil
	}
	var o object
	if err := json.Unmarshal(v, &o); err != nil {
		return refuse("%s must be an object", where)
	}
	for name, v := range o {
		if slices.Contains(known, name) {
			continue
		}
		if err := inert(where+"."+name, v); err != nil {
			return err
		}
	}
	return nil
}

var (
	// word is text too plain to be an address: it has no dot, colon or slash.
	word = regexp.MustCompile(`^[A-Za-z0-9_ -]{0,128}$`)
	// reference is the name of a field that points at something elsewhere.
	reference = regexp.MustCompile(`(?i)(^|_)(urls?|uris?|href|hosts?|endpoint|(file|container|skill|server|vault)s?(_ids?)?)$`)
)

// inert refuses a value that carries an address, or a name that points at
// something kept elsewhere. It is for every part of a request the gateway does
// not know in detail, so a new harmless field does not stop Claude Code.
func inert(where string, v jsontext.Value) error {
	if isNull(v) {
		return nil
	}
	if name := where[strings.LastIndexByte(where, '.')+1:]; reference.MatchString(name) {
		return refuse("the field %q is not allowed", where)
	}
	switch v.Kind() {
	case '"':
		if !word.MatchString(text(v)) {
			return refuse("the field %q carries what could be an address", where)
		}
	case '{':
		for name, v := range mustObject(v) {
			if !word.MatchString(name) {
				return refuse("the field %q carries what could be an address", where)
			}
			if err := inert(where+"."+name, v); err != nil {
				return err
			}
		}
	case '[':
		var list []jsontext.Value
		if err := json.Unmarshal(v, &list); err != nil {
			return refuse("the field %q cannot be read", where)
		}
		for _, v := range list {
			if err := inert(where, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// schema refuses a JSON schema that takes part of itself from an address.
// Anything else in a schema is words for the model.
func schema(v jsontext.Value) error {
	switch v.Kind() {
	case '{':
		for name, v := range mustObject(v) {
			if strings.HasPrefix(name, "$") && strings.HasSuffix(strings.ToLower(name), "ref") && v.Kind() == '"' && !strings.HasPrefix(text(v), "#") {
				return refuse("a schema that refers to another place is not allowed")
			}
			if err := schema(v); err != nil {
				return err
			}
		}
	case '[':
		var list []jsontext.Value
		if err := json.Unmarshal(v, &list); err != nil {
			return refuse("a schema cannot be read")
		}
		for _, v := range list {
			if err := schema(v); err != nil {
				return err
			}
		}
	}
	return nil
}

func isNull(v jsontext.Value) bool { return len(v) == 0 || v.Kind() == 'n' }

// text returns a JSON string's text, or nothing for any other value.
func text(v jsontext.Value) string {
	var s string
	if len(v) == 0 || json.Unmarshal(v, &s) != nil {
		return ""
	}
	return s
}

// mustObject returns an object that is part of a body already read once, or
// nil for any other value.
func mustObject(v jsontext.Value) object {
	var o object
	if json.Unmarshal(v, &o) != nil {
		return nil
	}
	return o
}

func compact(v jsontext.Value) jsontext.Value {
	v = slices.Clone(v)
	if v.Compact() != nil {
		return nil
	}
	return v
}

func canonical(v jsontext.Value) jsontext.Value {
	v = slices.Clone(v)
	if v.Canonicalize() != nil {
		return nil
	}
	return v
}

func encode(o object) jsontext.Value {
	b, err := json.Marshal(o)
	if err != nil {
		return nil
	}
	return b
}

var errNoField = errors.New("no such field")

// withMaxTokens returns body with another max_tokens and not one other byte
// changed, because the model's cache and its thinking are tied to the rest.
func withMaxTokens(body []byte, maxTokens int64) ([]byte, error) {
	d := jsontext.NewDecoder(bytes.NewReader(body))
	if _, err := d.ReadToken(); err != nil {
		return nil, err
	}
	for d.PeekKind() == '"' {
		name, err := d.ReadToken()
		if err != nil {
			return nil, err
		}
		found := name.String() == "max_tokens"
		value, err := d.ReadValue()
		if err != nil {
			return nil, err
		}
		if found {
			end := d.InputOffset()
			start := end - int64(len(value))
			return slices.Concat(body[:start], fmt.Append(nil, maxTokens), body[end:]), nil
		}
	}
	return nil, errNoField
}

// countBody is the request to Anthropic's free token counter for c.
func (c *call) countBody() jsontext.Value {
	o := object{}
	for _, name := range []string{"model", "messages", "system", "tools", "tool_choice", "thinking", "output_config"} {
		if v, ok := c.top[name]; ok {
			o[name] = v
		}
	}
	return encode(o)
}

// prefix follows a conversation block by block, so that the next request can be
// recognized as the same one grown longer.
type prefix struct {
	sum    [sha256.Size]byte
	places []place
	unsure bool // the request edits its own context, which can undo the cache
}

// place is a position after one block.
type place struct {
	sum    [sha256.Size]byte
	marked bool  // the request asks to cache up to here
	hour   bool  // for an hour, not five minutes
	tokens int64 // the most the block can make
}

func (p *prefix) start(top object, beta string) {
	h := sha256.New()
	fmt.Fprintf(h, "%q", beta)
	for _, name := range []string{"model", "tools", "system", "tool_choice", "thinking", "output_config", "context_management"} {
		fmt.Fprintf(h, "%s %d ", name, len(top[name]))
		h.Write(top[name])
	}
	h.Sum(p.sum[:0])
	management := top["context_management"]
	p.unsure = !isNull(management) && !bytes.Equal(canonical(management), []byte(keepsAll))
}

// keepsAll is the one context edit that removes nothing, in canonical form: a
// client may send the names in any order.
const keepsAll = `{"edits":[{"keep":"all","type":"clear_thinking_20251015"}]}`

func (p *prefix) add(role string, b object, mark jsontext.Value, tokens int64) {
	h := sha256.New()
	h.Write(p.sum[:])
	fmt.Fprintf(h, "%q", role)
	for _, name := range slices.Sorted(maps.Keys(b)) {
		// The mark moves on with each request while the block stays the same.
		if name == "cache_control" {
			continue
		}
		fmt.Fprintf(h, "%q %d ", name, len(b[name]))
		h.Write(b[name])
	}
	h.Sum(p.sum[:0])
	p.places = append(p.places, place{sum: p.sum, tokens: tokens})
	if !isNull(mark) {
		p.mark(mark)
	}
}

func (p *prefix) mark(control jsontext.Value) {
	if len(p.places) == 0 {
		return
	}
	last := &p.places[len(p.places)-1]
	last.marked = true
	last.hour = text(mustObject(control)["ttl"]) == "1h"
}
