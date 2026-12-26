package gateway

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/vinhyard/bulkhead/internal/ledger"
)

// minReply is the shortest reply worth paying for. Near a limit the gateway
// shortens the largest reply down to this before it stops the run.
const minReply = 4_096

// limitError is a refusal because a limit is reached. It stops the run.
type limitError struct {
	limit ledger.Stop
	text  string
}

func (e limitError) Error() string { return e.text }

// run is a run the gateway serves.
type run struct {
	id        string
	allow     Allow
	limits    ledger.Limits
	estimated bool
	started   time.Time     // when this gateway began to serve it
	before    time.Duration // the time it had used by then
	over      context.Context
	stop      context.CancelFunc // ends over, once the run takes no more requests

	// Guarded by budget.mu.
	paused   time.Time // since when its clock stands still; zero while it runs
	spent    ledger.MicroUSD
	held     ledger.MicroUSD
	steps    int
	stopped  error         // why it takes no more requests
	took     time.Duration // the time it had used when it stopped, which counts
	refusals int
	open     int // requests being read, waiting or at the model

	cache cache
	// us is true once a reply was priced for the US. The guest cannot ask for
	// that, but an account can be set to it, and only a reply tells.
	us bool

	// saving keeps the run record's writes in order, and guards the two below.
	saving    sync.Mutex
	announced bool
	// ending is true once End was called. The record's state is the caller's from
	// then on: a late reply must not stop a run that already goes on again.
	ending bool
}

func (r *run) time(now time.Time) time.Duration {
	if r.stopped != nil {
		return r.took
	}
	return r.worked(now)
}

// worked is the run's time as its guest sees it, which may go on after the run was
// stopped.
func (r *run) worked(now time.Time) time.Duration {
	if !r.paused.IsZero() {
		now = r.paused
	}
	return r.before + now.Sub(r.started)
}

func (b *budget) pause(r *run) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r.paused = b.now()
}

func (b *budget) resume(r *run) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r.started = r.started.Add(b.now().Sub(r.paused))
	r.paused = time.Time{}
}

// trouble is why a request was not sent although nothing is wrong with it. The
// run goes on, and Claude Code may try again.
type trouble string

func (t trouble) Error() string { return string(t) }

const errGone = trouble("the guest hung up before the request was sent")

// maxOpen is how many requests a run may have open. Claude Code sends about ten
// at most. Each can hold 32 MB several times over in this Mac's memory.
const maxOpen = 12

// enter counts a request in before its body is read, and leave counts it out.
func (b *budget) enter(r *run) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.stopped != nil {
		return r.stopped
	}
	if r.open >= maxOpen {
		return trouble(fmt.Sprintf("this run already has %d requests open", maxOpen))
	}
	r.open++
	return nil
}

func (b *budget) leave(r *run) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r.open--
}

// budget is the money of all runs together.
type budget struct {
	limit ledger.MicroUSD // for one day, by this Mac's calendar
	now   func() time.Time

	mu      sync.Mutex
	day     string
	spent   ledger.MicroUSD
	held    ledger.MicroUSD // also what yesterday's open requests hold
	changed chan struct{}   // closed and replaced whenever money comes back
}

func dayOf(t time.Time) string { return t.Local().Format(time.DateOnly) }

// hold is money set aside for one request.
type hold struct {
	amount    ledger.MicroUSD
	maxTokens int64
	cached    int64 // tokens expected to come from the cache
	step      int
}

// take sets aside the highest price a request can come to. When it would fit if
// others gave back what they hold, it waits for them, because they rarely use
// all of it. ask gets the request's exact size and is only called when the quick
// estimate can never fit, or when there is none because the request holds a PDF.
// When the exact size cannot fit either, the run is stopped at once.
func (b *budget) take(ctx context.Context, r *run, c *call, ask func(context.Context) (int64, error)) (hold, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	asked := false
	total := c.estimate.fresh
	for {
		if r.stopped != nil {
			return hold{}, r.stopped
		}
		now := b.now()
		switch {
		case r.time(now) >= r.limits.Time:
			return hold{}, b.stop(r, ledger.AtTime, "this run reached its limit of %s", r.limits.Time)
		case r.steps >= r.limits.Steps:
			return hold{}, b.stop(r, ledger.AtSteps, "this run reached its limit of %d steps", r.limits.Steps)
		}
		if today := dayOf(now); today != b.day {
			b.day, b.spent = today, 0
		}
		left := min(r.limits.Cost-r.spent-r.held, b.limit-b.spent-b.held)
		most := min(r.limits.Cost-r.spent, b.limit-b.spent) // once nobody holds any

		e := c.priced(r, total, asked, now, r.cache.lent)
		h := hold{amount: c.model.highest(e, c.maxTokens), maxTokens: c.maxTokens, cached: e.cached}
		if c.open {
			h.amount = max(h.amount, left)
		}
		if h.amount > left {
			h.maxTokens = c.shorten(e, left)
			h.amount = c.model.highest(e, h.maxTokens)
		}
		// Another request of this run may have the cache on loan. The price once
		// it is back decides whether waiting can help.
		later := c.priced(r, total, asked, now, false)
		whole := c.model.highest(later, c.maxTokens)
		switch {
		case !asked && (c.mustAsk || whole > most):
			b.mu.Unlock()
			exact, err := ask(ctx)
			b.mu.Lock()
			if ctx.Err() != nil {
				return hold{}, errGone
			}
			if err != nil {
				return hold{}, trouble(fmt.Sprintf("the size of the request could not be counted: %v", err))
			}
			// Anthropic calls its count an estimate that can be off by a little.
			asked, total = true, exact+exact/50+fixedTokens
		case h.maxTokens == c.maxTokens && h.amount <= left, whole > most && h.maxTokens > 0:
			r.steps++
			h.step = r.steps
			r.held += h.amount
			b.held += h.amount
			r.cache.lend(h.cached > 0)
			return h, nil
		case whole <= most || c.shorten(later, most) > 0:
			if err := b.wait(ctx, r.limits.Time-r.time(now)); err != nil {
				return hold{}, err
			}
		case r.limits.Cost-r.spent <= b.limit-b.spent:
			return hold{}, b.stop(r, ledger.AtCost, "this run reached its limit of $%.2f", dollars(r.limits.Cost))
		default:
			return hold{}, b.stop(r, ledger.AtDay, "all runs together reached the limit of $%.2f a day", dollars(b.limit))
		}
	}
}

// wait returns once money came back or a run's time is up. b.mu must be held.
func (b *budget) wait(ctx context.Context, most time.Duration) error {
	changed := b.changed
	b.mu.Unlock()
	defer b.mu.Lock()
	timer := time.NewTimer(most)
	defer timer.Stop()
	select {
	case <-changed:
	case <-timer.C:
	case <-ctx.Done():
		return errGone
	}
	return nil
}

// priced is what the model may charge c for, given the most tokens it has.
func (c *call) priced(r *run, total int64, exact bool, now time.Time, lent bool) estimate {
	e := c.estimate
	e.fresh, e.us = total, r.us
	if lent {
		return e
	}
	if cached, fresh := r.cache.expect(c.prefix, now); cached > 0 {
		e.cached, e.fresh = cached, max(total-cached, 0)
		if !exact {
			e.fresh = min(fresh+fixedTokens, e.fresh)
		}
	}
	return e
}

// shorten returns the longest reply that money pays for, or 0 if that is too
// short to be worth it or the request does not let itself be shortened.
func (c *call) shorten(e estimate, money ledger.MicroUSD) int64 {
	// The price of a token of reply does not depend on how many there are.
	perReply := c.model.at(e.cached + e.fresh).output
	if e.us {
		perReply = inUS(perReply)
	}
	spare := int64(money - c.model.highest(e, 0) - 1)
	short := min(spare*perMillion/perReply, c.maxTokens)
	if c.budget > 0 || short < minReply || c.model.highest(e, short) > money {
		return 0
	}
	return short
}

// settle replaces what a request held with what it cost.
func (b *budget) settle(r *run, h hold, cost ledger.MicroUSD) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r.held -= h.amount
	b.held -= h.amount
	r.spent += cost
	if today := dayOf(b.now()); today != b.day {
		b.day, b.spent = today, 0
	}
	b.spent += cost
	r.cache.back(h.cached > 0)
	b.wake()
}

func (b *budget) wake() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// stop ends a run at a limit. b.mu must be held.
func (b *budget) stop(r *run, limit ledger.Stop, format string, args ...any) error {
	r.took, r.stopped = r.worked(b.now()), limitError{limit, fmt.Sprintf(format, args...)}
	r.stop()
	b.wake()
	return r.stopped
}

// end makes a run take no more requests. A run that had already stopped keeps
// its reason.
func (b *budget) end(r *run, why error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.stopped == nil {
		r.took, r.stopped = r.worked(b.now()), why
		r.stop()
	}
	b.wake()
}

// refused counts a refusal. live is false if the run had already stopped, and
// last is true if this refusal is one too many.
func (b *budget) refused(r *run) (live, last bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r.refusals++
	return r.stopped == nil, r.stopped == nil && r.refusals >= maxRefusals
}

// spentBy is what a run has used up to now.
func (b *budget) spentBy(r *run) (ledger.Spent, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return ledger.Spent{Cost: r.spent, Estimated: r.estimated, Steps: r.steps, Time: r.time(b.now())}, r.stopped
}

// used is what a run has used, and what its open requests hold.
func (b *budget) used(r *run) (ledger.Spent, ledger.MicroUSD) {
	spent, _ := b.spentBy(r)
	b.mu.Lock()
	defer b.mu.Unlock()
	return spent, r.held
}

// today is what all runs have used of the day's limit.
func (b *budget) today() Day {
	b.mu.Lock()
	defer b.mu.Unlock()
	if today := dayOf(b.now()); today != b.day {
		b.day, b.spent = today, 0
	}
	return Day{Spent: b.spent, Held: b.held, Limit: b.limit}
}

func dollars(m ledger.MicroUSD) float64 { return float64(m) / perMillion }

// cache remembers what a run has just put in the model's cache, which costs a
// fraction of the full price to read again. Guarded by budget.mu.
type cache struct {
	known map[[32]byte]stored
	// lent is true while a request counts on the cache. Only one may at a time:
	// if the cache were lost, many together would pass the limit by far.
	lent bool
	// lost is true once a reply showed that the cache was gone. The run is
	// priced as if there were none from then on.
	lost bool
}

type stored struct {
	tokens int64
	until  time.Time
}

// reach is how many blocks before a mark the model looks for its cache.
const reach = 20

// expect returns how many of a request's tokens are surely cached, and the
// most tokens the rest can make. It does not look at lent.
func (c *cache) expect(p prefix, now time.Time) (cached, fresh int64) {
	if c.lost || p.unsure {
		return 0, 0
	}
	mark := -1
	for i := len(p.places) - 1; i >= 0; i-- {
		at := p.places[i]
		if at.marked {
			mark = i
		}
		if s, ok := c.known[at.sum]; ok && mark >= 0 && mark-i < reach && now.Before(s.until) {
			return s.tokens, fresh
		}
		fresh += at.tokens
	}
	return 0, 0
}

func (c *cache) lend(used bool) { c.lent = c.lent || used }
func (c *cache) back(used bool) { c.lent = c.lent && !used }

// learn notes what a reply says about the cache. sent is when its request went
// out, h what the request had counted on.
func (b *budget) learn(r *run, p prefix, h hold, u Usage, sent time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r.us = r.us || u.Geo == "us"
	if u.Read < h.cached {
		r.cache.lost = true
	}
	for i := len(p.places) - 1; i >= 0; i-- {
		at := p.places[i]
		if !at.marked {
			continue
		}
		if tokens := u.Read + u.Write; tokens > 0 && !p.unsure {
			// A little less than the model promises, so the last moment is not used.
			life := 4 * time.Minute
			if at.hour {
				life = 55 * time.Minute
			}
			if r.cache.known == nil {
				r.cache.known = map[[32]byte]stored{}
			}
			r.cache.known[at.sum] = stored{tokens, sent.Add(life)}
		}
		return
	}
}
