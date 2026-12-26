// Package gateway is the only address a guest can reach on its own: the proxy
// between Claude Code and the model.
//
// Bulkhead builds it on every engine. OpenShell can also inspect requests, but
// it never sees credential headers and cannot send Bulkhead's own refusal.
//
// It refuses by default, knows each run by a secret token, sets aside a
// request's highest price before forwarding it, stops a run at its limit, and
// logs every request and reply with credentials removed.
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
)

// Anthropic is the address of the real model.
const Anthropic = "https://api.anthropic.com"

// TokenHeader carries a run's token. In the guest, set
// ANTHROPIC_CUSTOM_HEADERS="x-bulkhead-run: <token>".
const TokenHeader = "X-Bulkhead-Run"

// Defaults for a run and a day. A real job made up to 18 model calls and took
// minutes, so the steps and the time only stop one that has gone wrong.
var (
	DefaultLimits = ledger.Limits{Cost: 2_000_000, Steps: 200, Time: time.Hour}
	DefaultDay    = ledger.MicroUSD(20_000_000)
)

// Config is what a gateway needs. Exactly one of Key and PlanToken is set.
type Config struct {
	// Dir holds the log.
	Dir    string
	Ledger *ledger.Ledger
	// Upstream is the model's address, normally Anthropic.
	Upstream string

	// Key is an API key. Only the gateway has it: a guest signs in with its run
	// token instead.
	Key string
	// PlanToken is a Claude plan's login token. Claude Code holds it in the
	// guest and sends it along. Dollars are estimates then: no bill confirms them.
	PlanToken string

	// Day is the most all runs together may spend in a day.
	Day ledger.MicroUSD
	// Now is the clock, time.Now unless a test sets another.
	Now func() time.Time
	// Narrow puts a run on a profile that allows less, because its guest asked.
	Narrow func(ctx context.Context, run string, to policy.Profile) error
	// Tools answers the tool calls of a run's guest. The request's context also ends
	// when the run is stopped.
	Tools func(w http.ResponseWriter, q *http.Request, run string)
}

// Gateway is the proxy. It is an http.Handler.
type Gateway struct {
	config   Config
	upstream *url.URL
	client   http.RoundTripper
	log      *stepLog
	budget   *budget

	life  context.Context // ends when the gateway must give up its requests
	kill  context.CancelFunc
	open  sync.WaitGroup
	quiet quiet
	// patience is how long a guest may take to accept a piece of a reply. One
	// that stops reading would otherwise keep its money set aside for good.
	patience time.Duration

	mu     sync.Mutex
	tokens map[[sha256.Size]byte]*run // by the token's hash
	runs   map[string]*run
	hidden []string // every secret the log must not hold
}

// denied is a refusal of whoever sends the request, not of what is in it.
type denied string

func (d denied) Error() string { return string(d) }

const (
	errToken = denied("the run token is missing or unknown")
	errEnded = denied("this run has ended")
)

// maxRefusals is how many forbidden requests a run may make before it is
// stopped. An honest run makes none after its first.
const maxRefusals = 100

// Open opens the gateway and its log. Requests that were open when the gateway
// last ended are charged in full: nobody knows what they came to.
func Open(ctx context.Context, config Config) (*Gateway, error) {
	if (config.Key == "") == (config.PlanToken == "") {
		return nil, errors.New("the gateway needs an API key or a plan token, and not both")
	}
	if strings.ContainsFunc(config.Key+config.PlanToken, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, errors.New("the credential holds a character no credential has")
	}
	if config.Day <= 0 {
		return nil, errors.New("the gateway needs a limit for the day")
	}
	upstream, err := url.Parse(config.Upstream)
	if err != nil {
		return nil, err
	}
	host := net.ParseIP(upstream.Hostname())
	if upstream.Scheme != "https" && (upstream.Scheme != "http" || host == nil || !host.IsLoopback()) {
		return nil, fmt.Errorf("the model's address %q must be https", config.Upstream)
	}
	if config.Now == nil {
		config.Now = time.Now
	}

	today := dayOf(config.Now())
	b := &budget{limit: config.Day, now: config.Now, day: today, changed: make(chan struct{})}
	waiting := map[int64]Entry{}
	used := map[string]ledger.Spent{}
	charge := func(e Entry, cost ledger.MicroUSD, steps int) {
		used[e.Run] = add(used[e.Run], ledger.Spent{Cost: cost, Steps: steps, Estimated: e.Estimated})
	}
	log, err := openLog(config.Dir, func(e Entry) {
		switch e.Kind {
		case Request:
			waiting[e.Seq] = e
			charge(e, 0, 1)
		case Reply:
			delete(waiting, e.Request)
			charge(e, e.Cost, 0)
			if dayOf(e.Time) == today {
				b.spent += e.Cost
			}
		}
	})
	if err != nil {
		return nil, err
	}
	for seq, e := range waiting {
		_, err := log.add(Entry{Time: config.Now(), Kind: Reply, Run: e.Run, Request: seq, Cost: e.Reserved,
			Estimated: e.Estimated, Reason: "the gateway ended before the reply did"})
		if err != nil {
			return nil, errors.Join(err, log.close())
		}
		charge(e, e.Reserved, 0)
		b.spent += e.Reserved
	}
	// The log is written before the run records, so after a crash it can be ahead.
	for id, spent := range used {
		r, err := config.Ledger.Get(ctx, id)
		if errors.Is(err, ledger.ErrNotFound) || err == nil && r.Spent == most(r.Spent, spent) {
			continue
		}
		if err == nil {
			err = config.Ledger.Update(ctx, id, func(r *ledger.Run) error {
				r.Spent = most(r.Spent, spent)
				return nil
			})
		}
		if err != nil {
			return nil, errors.Join(err, log.close())
		}
	}

	g := &Gateway{config: config, upstream: upstream, log: log, budget: b,
		patience: 30 * time.Second, tokens: map[[sha256.Size]byte]*run{}, runs: map[string]*run{}, hidden: []string{config.Key + config.PlanToken}}
	// No proxy from the environment: it would see the credential.
	g.client = &http.Transport{DisableCompression: true, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 8,
		TLSHandshakeTimeout: 20 * time.Second, IdleConnTimeout: 90 * time.Second}
	g.life, g.kill = context.WithCancel(context.Background())
	return g, nil
}

// Serve answers on l until ctx ends, then gives open replies a few seconds to
// finish and closes the gateway.
func (g *Gateway) Serve(ctx context.Context, l net.Listener) error {
	server := &http.Server{Handler: g, ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout: 5 * time.Minute, MaxHeaderBytes: 64 << 10}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(l) }()
	var err error
	select {
	case err = <-failed:
	case <-ctx.Done():
		grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		server.Shutdown(grace)
		cancel()
		server.Close()
	}
	return errors.Join(err, g.Close())
}

// Close gives up open requests and closes the log.
func (g *Gateway) Close() error {
	g.kill()
	g.open.Wait()
	return g.log.close()
}

// Add starts to serve a run, which must have a record that says Running, and
// returns its token. Nothing keeps the token: a gateway that is opened again
// knows no runs. Adding a run a second time, after a stop, replaces its token.
func (g *Gateway) Add(ctx context.Context, id string, allow Allow) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var used ledger.Spent
	if old := g.runs[id]; old != nil {
		g.budget.end(old, errEnded)
		var held ledger.MicroUSD
		if used, held = g.budget.used(old); held > 0 {
			return "", fmt.Errorf("the model still answers the last request of run %s; try again in a minute", id)
		}
	}
	record, err := g.config.Ledger.Get(ctx, id)
	if err != nil {
		return "", err
	}
	// The last request of the old token may not have reached the record yet.
	spent := most(record.Spent, used)
	if record.State != ledger.Running {
		return "", fmt.Errorf("run %s is %s, not %s", id, record.State, ledger.Running)
	}
	token := "bhr_" + rand.Text() + rand.Text()
	over, stop := context.WithCancel(g.life)
	r := &run{over: over, stop: stop, id: id, allow: allow, limits: record.Limits, estimated: g.config.PlanToken != "",
		started: g.budget.now(), before: spent.Time, spent: spent.Cost, steps: spent.Steps}
	g.runs[id] = r
	g.tokens[sha256.Sum256([]byte(token))] = r
	g.hidden = append(g.hidden, token)
	return token, nil
}

// End makes a run's token worthless and saves what the run has used. If a limit
// had stopped the run, End says which and why. Replies already on their way go
// on, and are still charged.
func (g *Gateway) End(id string) (limit ledger.Stop, why string) {
	g.mu.Lock()
	r := g.runs[id]
	g.mu.Unlock()
	if r == nil {
		return "", ""
	}
	g.budget.end(r, errEnded)
	r.saving.Lock()
	r.ending = true
	r.saving.Unlock()
	g.save(r)
	var reached limitError
	_, stopped := g.budget.spentBy(r)
	errors.As(stopped, &reached)
	return reached.limit, reached.text
}

// Worked is how long a run's guest has been at work, without the time it waited for
// the owner. It goes on after a limit stopped the run, because a guest that ignores
// the refusal does too.
func (g *Gateway) Worked(id string) time.Duration {
	g.mu.Lock()
	r := g.runs[id]
	g.mu.Unlock()
	if r == nil {
		return 0
	}
	g.budget.mu.Lock()
	defer g.budget.mu.Unlock()
	return r.worked(g.budget.now())
}

// Pause has a run's clock stand still, because its guest waits for the owner, until
// resume is called. Its other limits hold on. Do not pause a run twice at once.
func (g *Gateway) Pause(id string) (resume func()) {
	g.mu.Lock()
	r := g.runs[id]
	g.mu.Unlock()
	if r == nil {
		return func() {}
	}
	g.budget.pause(r)
	return func() { g.budget.resume(r) }
}

// Day is the money of all runs together on this day.
type Day struct {
	Spent ledger.MicroUSD `json:"spent_micro_usd"`
	// Held is set aside for requests the model still answers.
	Held  ledger.MicroUSD `json:"held_micro_usd"`
	Limit ledger.MicroUSD `json:"limit_micro_usd"`
	// Live is what each run that may send requests has used up to now. Its record
	// only follows when a request ends.
	Live map[string]ledger.Spent `json:"live,omitempty"`
}

// Today is what all runs have used of the day's limit.
func (g *Gateway) Today() Day {
	day := g.budget.today()
	day.Live = map[string]ledger.Spent{}
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, r := range g.runs {
		if spent, stopped := g.budget.spentBy(r); stopped == nil {
			day.Live[id] = spent
		}
	}
	return day
}

// sender finds the run a request belongs to.
func (g *Gateway) sender(h http.Header) (*run, string) {
	values := h.Values(TokenHeader)
	if len(values) != 1 {
		return nil, ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tokens[sha256.Sum256([]byte(values[0]))], values[0]
}

// credential refuses any credential but the registered one. Someone else's key
// would turn the model into a way to carry data out of the guest.
func (g *Gateway) credential(h http.Header, token string) error {
	want := g.config.PlanToken
	if want == "" {
		// Claude Code insists on sending some key, so it sends the run's token.
		want = token
	}
	seen := 0
	// Nothing equals the last two: no credential holds a zero byte.
	for name, prefix := range map[string]string{
		"Authorization": "Bearer ", "X-Api-Key": "", "Proxy-Authorization": "\x00", "Cookie": "\x00"} {
		for _, v := range h.Values(name) {
			seen++
			plan := g.config.PlanToken != "" && name != "Authorization"
			if plan || subtle.ConstantTimeCompare([]byte(v), []byte(prefix+want)) != 1 {
				return refuse("the credential in %s is not the one registered for this run", strings.ToLower(name))
			}
		}
	}
	if g.config.PlanToken != "" && seen != 1 {
		return refuse("the request must carry the registered credential once")
	}
	return nil
}

var (
	// passed are the request headers the model gets to see.
	passed = regexp.MustCompile(`^(Content-Type|Accept|User-Agent|X-App|Anthropic-Version|Anthropic-Beta|Anthropic-Dangerous-Direct-Browser-Access|X-Stainless-.*|X-Claude-Code-.*)$`)
	// returned are the reply headers the guest gets to see.
	returned = regexp.MustCompile(`^(Content-Type|Request-Id|Retry-After|X-Should-Retry|Anthropic-Ratelimit-.*)$`)
	betas    = regexp.MustCompile(`^[A-Za-z0-9,._ -]*$`)
)

func (g *Gateway) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	g.open.Add(1)
	defer g.open.Done()
	r, token := g.sender(q.Header)
	if r == nil {
		g.refuse(w, q, nil, errToken, nil)
		return
	}
	if err := g.budget.enter(r); err != nil {
		g.refuse(w, q, r, err, nil)
		return
	}
	defer g.budget.leave(r)
	if q.Method == http.MethodPost && q.URL.Path == ProfilePath && g.config.Narrow != nil {
		g.narrow(w, q, r)
		return
	}
	if q.URL.Path == ToolsPath && g.config.Tools != nil {
		ctx, cancel := context.WithCancel(q.Context())
		defer cancel()
		defer context.AfterFunc(r.over, cancel)()
		g.config.Tools(w, q.WithContext(ctx), r.id)
		return
	}
	if q.Method != http.MethodPost || q.URL.Path != "/v1/messages" || q.URL.RawQuery != "" && q.URL.RawQuery != "beta=true" {
		g.refuse(w, q, r, refuse("only POST /v1/messages is allowed"), nil)
		return
	}
	if err := g.credential(q.Header, token); err != nil {
		g.refuse(w, q, r, err, nil)
		return
	}
	beta := strings.Join(q.Header.Values("Anthropic-Beta"), ",")
	if q.Header.Get("Content-Encoding") != "" || !betas.MatchString(beta) {
		g.refuse(w, q, r, refuse("the request has a header the gateway cannot check"), nil)
		return
	}
	// Only the body gets a deadline. One for the whole request would also end the
	// wait for a reply.
	conn := http.NewResponseController(w)
	conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
	body, err := io.ReadAll(http.MaxBytesReader(w, q.Body, maxBody))
	conn.SetReadDeadline(time.Time{})
	if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
		g.refuse(w, q, r, refuse("the request is larger than %d bytes", tooLarge.Limit), nil)
		return
	} else if err != nil {
		g.refuse(w, q, r, errGone, nil)
		return
	}
	arrived := time.Now()
	c, err := check(body, beta, r.allow)
	if err != nil {
		g.refuse(w, q, r, err, body)
		return
	}
	header := http.Header{}
	for name, values := range q.Header {
		if passed.MatchString(name) {
			header[name] = values
		}
	}
	// Compressed, the usage in a reply could not be read on its way.
	header.Set("Accept-Encoding", "identity")
	if g.config.Key != "" {
		header.Set("X-Api-Key", g.config.Key)
	} else {
		header.Set("Authorization", "Bearer "+g.config.PlanToken)
	}
	h, err := g.budget.take(q.Context(), r, c, func(ctx context.Context) (int64, error) { return g.count(ctx, header, c) })
	if err != nil {
		g.refuse(w, q, r, err, body)
		return
	}
	g.forward(w, q, r, c, h, header, body, arrived)
}

const (
	// ProfilePath is where a guest posts profile=sealed to give up reach.
	ProfilePath = "/bulkhead/profile"
	// ToolsPath is where a guest finds the tools of package broker.
	ToolsPath = "/bulkhead/tools"
)

func (g *Gateway) narrow(w http.ResponseWriter, q *http.Request, r *run) {
	q.Body = http.MaxBytesReader(w, q.Body, 1000)
	to := q.PostFormValue("profile")
	if err := g.config.Narrow(q.Context(), r.id, policy.Profile(to)); err != nil {
		g.refuse(w, q, r, err, nil)
		return
	}
	fmt.Fprintf(w, "Bulkhead: this run is now on the profile %s\n", to)
}

// Changed logs what a run may reach from now on, and who asked for it.
func (g *Gateway) Changed(run string, rules policy.Rules, reason string) error {
	_, err := g.write(Entry{Time: g.budget.now(), Kind: Profile, Run: run, Rules: &rules, Reason: reason})
	return err
}

// Asked logs what a run's guest wants, as Bulkhead understood it, with the guest's
// own words. What cannot be logged must not be done.
func (g *Gateway) Asked(run, what, words string) error {
	return g.note(Entry{Kind: Asked, Run: run, Reason: what}, words)
}

// Decided logs what became of something a run's guest wanted, with the owner's words
// if there are any.
func (g *Gateway) Decided(run, what, words string) error {
	return g.note(Entry{Kind: Decided, Run: run, Reason: what}, words)
}

func (g *Gateway) note(e Entry, words string) (err error) {
	e.Time, e.Size = g.budget.now(), len(words)
	if e.Body, err = g.log.keep([]byte(g.hide(words))); err != nil {
		return err
	}
	_, err = g.write(e)
	return err
}

// maxAddress is longer than any address a website takes.
const maxAddress = 8 << 10

// Saw logs what a run's guest did on the network past this gateway. A request
// that may go out must not do so if Saw fails.
func (g *Gateway) Saw(run string, t engine.Traffic) error {
	e := Entry{Time: t.Time, Kind: Web, Run: run, Method: t.Method, Host: t.Host, Port: t.Port, Path: t.Path, Reason: t.Refused}
	long := len(t.Path) > maxAddress
	if long {
		e.Path, e.Reason = strings.ToValidUTF8(t.Path[:maxAddress], ""), "the address is too long to log"
	}
	if e.Reason != "" {
		e.Kind = WebRefused
	}
	_, err := g.write(e)
	if err == nil && long {
		err = errors.New(e.Reason)
	}
	return err
}

// Ended logs that a run was stopped for a reason that is not one of its limits.
func (g *Gateway) Ended(run, reason string) {
	g.write(Entry{Time: g.budget.now(), Kind: Stopped, Run: run, Reason: reason})
}

// forward sends an accepted request to the model, and settles what it held on
// every way out.
func (g *Gateway) forward(w http.ResponseWriter, q *http.Request, r *run, c *call, h hold, header http.Header, body []byte, arrived time.Time) {
	var added time.Duration
	cost := ledger.MicroUSD(0)
	defer func() {
		g.budget.settle(r, h, cost)
		g.save(r)
	}()
	var err error
	if h.maxTokens != c.maxTokens {
		if body, err = withMaxTokens(body, h.maxTokens); err != nil {
			g.refuse(w, q, r, refuse("max_tokens could not be shortened: %v", err), body)
			return
		}
	}
	entry, kept := g.entry(q, r, Request, body)
	entry.Model, entry.MaxTokens, entry.Reserved = c.modelName, h.maxTokens, h.amount
	seq := int64(0)
	if kept == nil {
		seq, err = g.write(entry)
	}
	if err := errors.Join(kept, err); err != nil {
		// What cannot be logged must not be sent.
		g.answer(w, http.StatusServiceUnavailable, "api_error", "the gateway cannot write its log")
		return
	}
	done := Entry{Kind: Reply, Run: r.id, Request: seq, Estimated: r.estimated}
	defer func() {
		done.Time, done.Cost = g.budget.now(), cost
		done.AddedMS = float64(added.Microseconds()) / 1000
		g.write(done) // on failure the log takes nothing more, and add refuses the next request
	}()

	// The guest hanging up must not end the request: it is billed all the same,
	// and only its end says how much.
	ctx, cancel := context.WithTimeout(g.life, 20*time.Minute)
	defer cancel()
	var sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }})
	out, err := g.request(ctx, "/v1/messages", q.URL.RawQuery, header, body)
	if err != nil {
		done.Reason = err.Error()
		g.answer(w, http.StatusBadGateway, "api_error", "the gateway could not make the request")
		return
	}
	left := g.budget.now()
	added = time.Since(arrived)
	in, err := g.client.RoundTrip(out)
	if err != nil {
		if sent.Load() {
			cost = h.amount
		}
		done.Reason = "no reply: " + err.Error()
		g.answer(w, http.StatusBadGateway, "api_error", "the model could not be reached")
		return
	}
	defer in.Body.Close()
	began := time.Now()
	for name, values := range in.Header {
		if returned.MatchString(name) {
			w.Header()[name] = values
		}
	}
	w.WriteHeader(in.StatusCode)
	added += time.Since(began)
	got := relay(w, in, c.stream, g.patience, func(b []byte) []byte {
		if g.config.Key == "" {
			return b
		}
		return bytes.ReplaceAll(b, []byte(g.config.Key), []byte(removed))
	})
	added += got.added

	done.Status = in.StatusCode
	if in.StatusCode == http.StatusOK {
		usage := got.usage
		if !got.whole {
			done.Reason = "the reply broke off, so it is charged at its longest"
			usage.Output = h.maxTokens
			if usage.Input+usage.Write+usage.Read == 0 {
				cost = h.amount
			}
		}
		done.Usage = &usage
		cost = max(cost, c.model.cost(usage))
		g.budget.learn(r, c.prefix, h, usage, left)
	}
	if got.err != nil {
		done.Reason = "the reply broke off: " + got.err.Error()
	}
	done.Size = len(got.raw)
	if done.Body, err = g.log.keep([]byte(g.hideReply(got.raw))); err != nil {
		done.Reason = "the reply could not be kept: " + err.Error()
		g.budget.end(r, refuse("the gateway cannot write its log"))
	}
}

func (g *Gateway) request(ctx context.Context, path, query string, header http.Header, body []byte) (*http.Request, error) {
	to := g.upstream.JoinPath(path)
	to.RawQuery = query
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, to.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	out.Header = header
	return out, nil
}

// count asks Anthropic's free counter how many tokens a prompt has.
func (g *Gateway) count(ctx context.Context, header http.Header, c *call) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := g.request(ctx, "/v1/messages/count_tokens", "beta=true", header.Clone(), c.countBody())
	if err != nil {
		return 0, err
	}
	in, err := g.client.RoundTrip(out)
	if err != nil {
		return 0, errors.New("the counter could not be reached")
	}
	defer in.Body.Close()
	var answer struct {
		Tokens int64 `json:"input_tokens"`
	}
	err = json.NewDecoder(io.LimitReader(in.Body, 1<<20)).Decode(&answer)
	if in.StatusCode != http.StatusOK || err != nil || answer.Tokens <= 0 {
		return 0, fmt.Errorf("the counter answered with status %d", in.StatusCode)
	}
	return answer.Tokens, nil
}

// save writes what a run has used to its record.
func (g *Gateway) save(r *run) {
	r.saving.Lock()
	defer r.saving.Unlock()
	spent, stopped := g.budget.spentBy(r)
	var limit limitError
	err := g.config.Ledger.Update(context.Background(), r.id, func(record *ledger.Run) error {
		record.Spent = most(record.Spent, spent)
		if errors.As(stopped, &limit) && !r.ending && (record.State == ledger.Running || record.State == ledger.Waiting) {
			record.State = ledger.Stopped
		}
		return nil
	})
	if err != nil {
		g.budget.end(r, refuse("the run's record could not be written"))
		g.write(Entry{Time: g.budget.now(), Kind: Stopped, Run: r.id, Reason: err.Error()})
	}
}

func add(a, b ledger.Spent) ledger.Spent {
	return ledger.Spent{Cost: a.Cost + b.Cost, Estimated: a.Estimated || b.Estimated,
		Steps: a.Steps + b.Steps, Time: a.Time + b.Time}
}

// most joins two counts of what a run used. Neither goes down, so the higher of
// each is the later one.
func most(a, b ledger.Spent) ledger.Spent {
	return ledger.Spent{Cost: max(a.Cost, b.Cost), Estimated: a.Estimated || b.Estimated,
		Steps: max(a.Steps, b.Steps), Time: max(a.Time, b.Time)}
}

// refuse answers a request that the model will not see, and logs it.
func (g *Gateway) refuse(w http.ResponseWriter, q *http.Request, r *run, why error, body []byte) {
	var limit limitError
	var who denied
	var later trouble
	status, kind := http.StatusForbidden, "permission_error"
	switch {
	case errors.As(why, &limit):
		// 429 with x-should-retry: false ends Claude Code at once. After a plain
		// 429 it tries again for minutes.
		status, kind = http.StatusTooManyRequests, "rate_limit_error"
	case errors.As(why, &who):
		status, kind = http.StatusUnauthorized, "authentication_error"
	case errors.As(why, &later):
		status, kind = http.StatusBadGateway, "api_error"
	}
	live := false
	if r != nil && later == "" {
		var last bool
		live, last = g.budget.refused(r)
		if last {
			g.budget.end(r, limitError{ledger.AtRefusals, fmt.Sprintf("this run was stopped after %d refused requests", maxRefusals)})
		}
		if limit.limit != "" || last {
			g.announce(r)
		}
	}
	// A guest must not be able to fill the Mac's disk with requests that were not
	// sent. Only refusals of a live run are few, because too many stop it.
	if unlogged, log := g.quiet.log(live, g.budget.now()); log {
		if !live {
			body = nil
		}
		entry, _ := g.entry(q, r, Refused, body) // a refusal is logged even without its body
		entry.Reason, entry.Status, entry.Unlogged = why.Error(), status, unlogged
		g.write(entry)
	}
	// A client that is cut off while it still sends a long request sees a broken
	// connection, not the answer, and Claude Code would then try again.
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(g.patience))
	io.Copy(io.Discard, http.MaxBytesReader(w, q.Body, maxBody))
	http.NewResponseController(w).SetReadDeadline(time.Time{})
	g.answer(w, status, kind, why.Error())
}

// announce logs once that a run reached a limit, and saves it as stopped.
func (g *Gateway) announce(r *run) {
	r.saving.Lock()
	first := !r.announced
	r.announced = true
	r.saving.Unlock()
	if !first {
		return
	}
	_, why := g.budget.spentBy(r)
	g.write(Entry{Time: g.budget.now(), Kind: Stopped, Run: r.id, Reason: why.Error()})
	g.save(r)
}

// answer sends an error of the gateway's own in the form the Messages API uses.
func (g *Gateway) answer(w http.ResponseWriter, status int, kind, message string) {
	body, err := json.Marshal(map[string]any{"type": "error",
		"error": map[string]string{"type": kind, "message": "Bulkhead: " + g.shown(message)}})
	if err != nil {
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	// Asking again helps only when something failed on the way to the model.
	if status != http.StatusBadGateway {
		w.Header().Set("X-Should-Retry", "false")
	}
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(g.patience))
	w.WriteHeader(status)
	w.Write(body)
}

// entry starts a log entry about a request and keeps its body. The entry is
// good even if the body could not be kept.
func (g *Gateway) entry(q *http.Request, r *run, kind Kind, body []byte) (Entry, error) {
	e := Entry{Time: g.budget.now(), Kind: kind, Method: q.Method, Path: q.URL.RequestURI(), Header: map[string]string{}, Size: len(body)}
	if r != nil {
		e.Run, e.Estimated = r.id, r.estimated
	}
	for name, values := range q.Header {
		switch name {
		case TokenHeader, "Authorization", "X-Api-Key", "Proxy-Authorization", "Cookie":
			e.Header[strings.ToLower(name)] = removed
		default:
			if passed.MatchString(name) {
				e.Header[strings.ToLower(name)] = strings.Join(values, ", ")
			}
		}
	}
	var err error
	e.Body, err = g.log.keep([]byte(g.hide(string(body))))
	return e, err
}

// write logs an entry. Everything in it that the guest could have chosen is
// cleared of secrets here and nowhere else, so that no field is forgotten.
func (g *Gateway) write(e Entry) (int64, error) {
	e.Reason, e.Method, e.Host, e.Path = g.shown(e.Reason), g.shown(e.Method), g.shown(e.Host), g.hide(e.Path)
	header := map[string]string{}
	for name, value := range e.Header {
		// A header's name does not arrive in the case it was sent in.
		for _, secret := range g.secrets() {
			name = strings.ReplaceAll(name, strings.ToLower(secret), removed)
		}
		header[name] = g.hide(value)
	}
	e.Header = header
	return g.log.add(e)
}

// shown makes a text that may quote the guest fit to be read.
func (g *Gateway) shown(s string) string {
	const most = 300
	if s = g.hide(s); len(s) > most {
		s = strings.ToValidUTF8(s[:most], "") + "..."
	}
	return s
}

const removed = "[removed by Bulkhead]"

func (g *Gateway) secrets() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hidden
}

// hide removes every credential and run token.
func (g *Gateway) hide(s string) string {
	for _, secret := range g.secrets() {
		s = strings.ReplaceAll(s, secret, removed)
	}
	return s
}

func (g *Gateway) hideReply(raw []byte) string {
	if text := spelled(raw); g.hide(text) != text {
		return "[the model repeated a credential in this reply, so Bulkhead did not keep it]"
	}
	return g.hide(string(raw))
}

// quiet lets through one entry a second about senders that have no live run,
// and counts the others.
type quiet struct {
	mu       sync.Mutex
	last     time.Time
	unlogged int64
}

func (q *quiet) log(live bool, now time.Time) (unlogged int64, log bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !live && now.Sub(q.last) < time.Second {
		q.unlogged++
		return 0, false
	}
	if !live {
		q.last = now
	}
	unlogged, q.unlogged = q.unlogged, 0
	return unlogged, true
}
