package run

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

// What a guest may ask of Bulkhead and its owner between a start of the run and its
// next stop. Someone who is asked all the time says yes without reading.
const (
	maxCalls   = 100 // of all tools
	maxAsks    = 20  // of those, for the owner
	maxWaiting = 4   // for the owner at once

	maxWords = 2000 // bytes of a question or a reason
	maxLines = 20
	maxSite  = 100 // letters of a website's name
	maxPath  = 200
)

// calls are what a run's guest asked of its tools since Claude Code started.
type calls struct {
	mu   sync.Mutex
	work context.Context // ends the calls with the run's work; nil while none is taken
	open sync.WaitGroup

	made, asked, waiting int
	// silent is true once the owner left a request without an answer until its time
	// was over. Another one would only keep the guest waiting again.
	silent bool
	resume func() // has the run's clock go on

	// patch is held by whoever writes one of the run's patches.
	patch  sync.Mutex
	handed *handed // guarded by patch
	// cutOff is true if taking a patch out was broken off, which stops the guest.
	cutOff bool // guarded by patch
}

// handed is the last result the guest handed in.
type handed struct {
	summary string
	proof   []ledger.ProofKind
}

// takeCalls lets the guest call its tools until end is called or ctx ends. After end
// no call is open.
func (j *job) takeCalls(ctx context.Context) (end func()) {
	work, cancel := context.WithCancel(ctx)
	set := func(ctx context.Context) {
		j.calls.mu.Lock()
		defer j.calls.mu.Unlock()
		j.calls.work = ctx
	}
	set(work)
	return func() {
		set(nil)
		cancel()
		j.calls.open.Wait()
	}
}

func no(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{policy.ErrRefused}, args...)...)
}

// Call does one tool call of a run's guest. ctx ends when the guest no longer waits
// for the answer.
func (r *Runner) Call(ctx context.Context, id string, c broker.Call) broker.Answer {
	r.mu.Lock()
	j := r.live
	r.mu.Unlock()
	if j == nil || j.record.ID != id {
		return broker.Answer{Text: "this run is not going on", Failed: true}
	}
	work, err := j.enter()
	if err != nil {
		return broker.Answer{Text: err.Error(), Failed: true}
	}
	defer j.calls.open.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(work, cancel)()

	var a broker.Answer
	if err = r.Tools.Check(c.Tool); err != nil {
		err = no("%w", err)
	} else {
		a, err = j.call(ctx, work, c)
	}
	switch {
	case err == nil:
		return a
	case ctx.Err() != nil:
		return broker.Answer{Text: "nobody waits for this answer any more", Failed: true}
	}
	why := first(j.clean(err.Error()), shown)
	refused := errors.Is(err, policy.ErrRefused) || errors.Is(err, workspace.ErrRefused) || errors.Is(err, engine.ErrInvalid)
	if !refused {
		// It can say what is where on the Mac.
		j.say("a tool call of the guest failed:\n" + broker.Quote(why))
		return broker.Answer{Text: "Bulkhead could not do this. The owner sees why on the Mac.", Failed: true}
	}
	j.say("Bulkhead refused a tool call of the guest:\n" + broker.Quote(first(why, 300)))
	if err := r.Gateway.Decided(id, "Bulkhead refused a tool call", why); err != nil {
		j.say(err.Error())
	}
	return broker.Answer{Text: why, Failed: true}
}

// enter counts a call in. The context it returns ends with the run's work.
func (j *job) enter() (context.Context, error) {
	c := &j.calls
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.work == nil {
		return nil, no("this run takes no calls any more")
	}
	if c.made == maxCalls {
		return nil, no("this run made %d calls, which is the most", maxCalls)
	}
	c.made++
	c.open.Add(1)
	return c.work, nil
}

func (j *job) call(ctx, work context.Context, c broker.Call) (broker.Answer, error) {
	switch c.Tool {
	case "ask_user":
		return j.askUser(ctx, c.Arguments)
	case "request_egress":
		return j.requestEgress(ctx, c.Arguments)
	case "submit_result":
		// Not ctx: breaking it off would stop the guest, and one that hangs up must
		// not be able to end its own run that way.
		return j.submitResult(work, c.Arguments)
	case "propose_memory":
		return j.proposeMemory(ctx, c.Arguments)
	}
	return broker.Answer{}, no("there is no such tool")
}

// arguments reads what a tool was called with. What no definition names is refused,
// since the owner would not see it.
func arguments(from json.RawMessage, into any) error {
	d := json.NewDecoder(bytes.NewReader(from))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return no("the arguments cannot be read: %v", err)
	}
	return nil
}

// words makes a guest's text for the owner safe to keep, and refuses one that is too
// long to be read.
func (j *job) words(what, text string) (string, error) {
	text = strings.TrimSpace(j.clean(text))
	switch {
	case text == "":
		return "", no("the %s is empty", what)
	case len(text) > maxWords, strings.Count(text, "\n") >= maxLines:
		return "", no("the %s is over %d bytes or %d lines", what, maxWords, maxLines)
	}
	return text, nil
}

func (j *job) askUser(ctx context.Context, from json.RawMessage) (broker.Answer, error) {
	var asked struct{ Question string }
	if err := arguments(from, &asked); err != nil {
		return broker.Answer{}, err
	}
	question, err := j.words("question", asked.Question)
	if err != nil {
		return broker.Answer{}, err
	}
	made, err := j.ask(ctx, broker.Request{Kind: broker.Question, Words: question})
	if err != nil {
		return broker.Answer{}, err
	}
	if !made.Approved {
		return broker.Answer{Text: "The owner leaves this question unanswered. Go on without an answer.", Failed: true}, nil
	}
	return broker.Answer{Text: "The owner answers: " + made.Answer}, nil
}

func (j *job) requestEgress(ctx context.Context, from json.RawMessage) (broker.Answer, error) {
	var asked struct{ Site, Action, Reason string }
	if err := arguments(from, &asked); err != nil {
		return broker.Answer{}, err
	}
	access := asked.Site
	if len(asked.Site) > maxSite || strings.ContainsAny(asked.Site, " /:") {
		return broker.Answer{}, no("the site: use the name alone, such as docs.example.com, of up to %d letters", maxSite)
	}
	if asked.Action != "" {
		method, path, _ := strings.Cut(asked.Action, " ")
		if !strings.HasPrefix(path, "/") || len(path) > maxPath {
			return broker.Answer{}, no("the action: use a method and an exact path, such as POST /v1/items, of up to %d letters", maxPath)
		}
		access = method + " " + asked.Site + path
	}
	if slices.ContainsFunc(j.secrets(), func(secret string) bool { return strings.Contains(access, secret) }) {
		return broker.Answer{}, no("the request carries a token of the guest")
	}
	reason, err := j.words("reason", asked.Reason)
	if err != nil {
		return broker.Answer{}, err
	}
	opens, err := j.opens(access)
	if err != nil {
		return broker.Answer{}, err
	}
	if len(opens) == 0 {
		return broker.Answer{Text: "This is open already."}, nil
	}
	made, err := j.ask(ctx, broker.Request{Kind: broker.Access, Access: access, Opens: opens, Words: reason})
	if err != nil {
		return broker.Answer{}, err
	}
	if !made.Approved {
		return broker.Answer{Text: "The owner refuses this for the whole run. Do without it, and do not look for a way around.", Failed: true}, nil
	}
	return broker.Answer{Text: "The owner allows this until the run is over: " + strings.Join(opens, "; ")}, nil
}

// opens lists what an approval would let out that is closed now. It fails if no
// approval could, or if the owner refused it before.
func (j *job) opens(access string) ([]string, error) {
	j.changing.Lock()
	defer j.changing.Unlock()
	wider, err := j.network(j.rules.Grant(access), j.list)
	if err != nil {
		return nil, err
	}
	_, where, acts := strings.Cut(access, " ")
	host, _, _ := strings.Cut(where, "/")
	if slices.Contains(j.denied, access) || acts && slices.Contains(j.denied, host) {
		return nil, no("the owner refused this before, for the whole run")
	}
	var opens []string
	for _, site := range wider.Allow {
		at := slices.IndexFunc(j.limits.Allow, func(old engine.Endpoint) bool { return old.Host == site.Host })
		var old engine.Endpoint
		if at >= 0 {
			old = j.limits.Allow[at]
		} else {
			opens = append(opens, "reading anything at https://"+site.Host)
		}
		for _, a := range site.Actions {
			if !slices.Contains(old.Actions, a) {
				opens = append(opens, a.Method+" requests with any content to https://"+site.Host+a.Path)
			}
		}
	}
	return opens, nil
}

// submitResult takes the patch out now, so that the guest can repair one that breaks
// a rule. The patch that counts is taken out again when the run ends.
func (j *job) submitResult(ctx context.Context, from json.RawMessage) (broker.Answer, error) {
	var asked struct {
		Summary string
		Proof   []ledger.ProofKind
	}
	if err := arguments(from, &asked); err != nil {
		return broker.Answer{}, err
	}
	summary := strings.TrimSpace(j.clean(asked.Summary))
	switch {
	case summary == "":
		return broker.Answer{}, no("the summary is empty")
	case len(summary) > maxResult:
		return broker.Answer{}, no("the summary is over %d bytes", maxResult)
	case asked.Proof == nil:
		return broker.Answer{}, no("say which proof the patch needs; the list is empty if it needs none")
	}
	for _, kind := range asked.Proof {
		if !slices.Contains(ledger.ProofKinds, kind) {
			return broker.Answer{}, no("there is no proof %q", kind)
		}
	}
	j.calls.patch.Lock()
	defer j.calls.patch.Unlock()
	if ctx.Err() != nil {
		return broker.Answer{}, ctx.Err()
	}
	size, err := workspace.Collect(ctx, j.Engine, j.State, j.record, projectFolder, j.secrets()...)
	if err != nil {
		j.calls.cutOff = j.calls.cutOff || ctx.Err() != nil
		return broker.Answer{}, err
	}
	what := patchIs(size)
	if err := j.Gateway.Asked(j.record.ID, "the guest hands in its result; "+what, summary); err != nil {
		return broker.Answer{}, err
	}
	j.calls.handed = &handed{summary, asked.Proof}
	j.say("the guest hands in its result; " + what + "\n" + broker.Quote(first(summary, maxWords)))
	return broker.Answer{Text: "Bulkhead has this result; " + what + "\nWhat you change from here on still counts. End here if you are done."}, nil
}

// patchIs says what is in a patch, a line for each of the first files.
func patchIs(size workspace.Size) string {
	const most = 10
	if len(size.Files) == 0 {
		return "the patch changes no file"
	}
	text := fmt.Sprintf("the patch has %d bytes and changes these files, %d in all:", size.Bytes, len(size.Files))
	for _, file := range size.Files[:min(most, len(size.Files))] {
		line := broker.Wrap(file, broker.Width-5)
		text += "\n  " + line[0]
		if len(line) > 1 {
			text += "..."
		}
	}
	if left := len(size.Files) - most; left > 0 {
		text += fmt.Sprintf("\n  and %d more", left)
	}
	return text
}

func (j *job) proposeMemory(ctx context.Context, from json.RawMessage) (broker.Answer, error) {
	var asked struct{ Name, Text string }
	if err := arguments(from, &asked); err != nil {
		return broker.Answer{}, err
	}
	j.calls.patch.Lock()
	defer j.calls.patch.Unlock()
	path, err := workspace.Note(ctx, j.State, j.record, asked.Name, asked.Text, j.secrets()...)
	if err != nil {
		return broker.Answer{}, err
	}
	what := fmt.Sprintf("the guest proposes the note %s, %d bytes", path, len(asked.Text))
	if err := j.Gateway.Asked(j.record.ID, what, asked.Text); err != nil {
		return broker.Answer{}, err
	}
	err = j.Records.Update(context.WithoutCancel(ctx), j.record.ID, func(run *ledger.Run) error {
		if !slices.Contains(run.Notes, path) {
			run.Notes = append(slices.Clone(run.Notes), path)
		}
		return nil
	})
	if err != nil {
		return broker.Answer{}, err
	}
	j.say(what + "; read it with: bulkhead notes " + j.record.ID)
	return broker.Answer{Text: "The owner decides whether " + path + " goes into the project."}, nil
}

// ask lays a request before the owner and waits for the decision. The run's clock
// stands still meanwhile.
func (j *job) ask(ctx context.Context, q broker.Request) (broker.Decision, error) {
	q.ID, q.Run, q.Time = strings.ToLower(rand.Text()[:8]), j.record.ID, time.Now()
	decided, leave, err := j.lay(ctx, q)
	if err != nil {
		return broker.Decision{}, err
	}
	defer leave()
	late := time.NewTimer(j.Keep)
	defer late.Stop()
	select {
	case made := <-decided:
		return made, nil
	case <-ctx.Done():
		j.say(fmt.Sprintf("the guest waits for no answer to request %s any more", q.ID))
		return broker.Decision{}, ctx.Err()
	case <-late.C:
	}
	j.calls.mu.Lock()
	j.calls.silent = true
	j.calls.mu.Unlock()
	return broker.Decision{}, no("the owner gave no answer in %s, so go on without, and ask for nothing more", j.Keep)
}

// lay puts a request on the desk, if the guest may ask for one more. leave takes it
// away again.
func (j *job) lay(ctx context.Context, q broker.Request) (decided <-chan broker.Decision, leave func(), err error) {
	c, id := &j.calls, j.record.ID
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.silent:
		return nil, nil, no("the owner gave no answer to an earlier request, so ask for nothing more")
	case c.asked == maxAsks:
		return nil, nil, no("this run asked its owner %d times, which is the most", maxAsks)
	case c.waiting == maxWaiting:
		return nil, nil, no("%d requests of this run wait for the owner already", maxWaiting)
	case q.Kind == broker.Access && slices.ContainsFunc(j.Desk.Open(), func(other broker.Request) bool { return other.Access == q.Access }):
		return nil, nil, no("this very request waits for the owner already")
	}
	// What cannot be logged is not asked.
	if err := j.Gateway.Asked(id, q.Headline(), q.Words); err != nil {
		return nil, nil, err
	}
	if c.waiting == 0 {
		if err := j.becomes(ctx, ledger.Running, ledger.Waiting); err != nil {
			return nil, nil, err
		}
		c.resume = j.Gateway.Pause(id)
	}
	c.asked++
	c.waiting++
	decided, remove := j.Desk.Put(q)
	j.say(q.Draw())
	return decided, func() {
		remove()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.waiting--; c.waiting > 0 {
			return
		}
		c.resume()
		if err := j.becomes(ctx, ledger.Waiting, ledger.Running); err != nil {
			j.say(err.Error())
		}
	}, nil
}

// becomes moves the run's record from one state to the next, whoever has gone away.
func (j *job) becomes(ctx context.Context, from, to ledger.State) error {
	return j.Records.Update(context.WithoutCancel(ctx), j.record.ID, func(run *ledger.Run) error {
		if run.State == from {
			run.State = to
		}
		return nil
	})
}
