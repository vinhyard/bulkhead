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

// limitError is a refusal because a limit is reached. It ends the run.
type limitError string

func (e limitError) Error() string { return string(e) }

// run is a run the gateway serves.
type run struct {
	id        string
	allow     Allow
	limits    ledger.Limits
	estimated bool
	started   time.Time     // when this gateway began to serve it
	before    time.Duration // the time it had used by then

	// Guarded by budget.mu.
	spent    ledger.MicroUSD
	held     ledger.MicroUSD
	steps    int
	stopped  error // why it takes no more requests
	refusals int

	cache cache
	// us is true once a reply was priced for the US. The guest cannot ask for
	// that, but an account can be set to it, and only a reply tells.
	us bool

	// saving keeps the run record's writes in order, and guards announced.
	saving    sync.Mutex
	announced bool
}

func (r *run) time(now time.Time) time.Duration { return r.before + now.Sub(r.started) }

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

// take sets aside the highest price a request can come to. When others hold
// the money it needs, it waits for them, because they rarely use all of it.
// ask gets the request's exact size and is only called when the quick estimate
// does not fit. When nothing fits, the run is stopped.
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
			return hold{}, b.stop(r, "this run reached its limit of %s", r.limits.Time)
		case r.steps >= r.limits.Steps:
			return hold{}, b.stop(r, "this run reached its limit of %d steps", r.limits.Steps)
		}
		if today := dayOf(now); today != b.day {
			b.day, b.spent = today, 0
		}
		left := min(r.limits.Cost-r.spent-r.held, b.limit-b.spent-b.held)
		alone := r.held == 0 && b.held == 0

		e := c.estimate
		e.fresh, e.us = total, r.us
		if cached, fresh := r.cache.expect(c.prefix, now); cached > 0 {
			e.cached = cached
			e.fresh = min(fresh+fixedTokens, max(total-cached, 0))
			if asked {
				e.fresh = max(total-cached, 0)
			}
		}
		h := hold{amount: c.model.highest(e, c.maxTokens), maxTokens: c.maxTokens, cached: e.cached}
		if c.open {
			h.amount = max(h.amount, left)
		}
		fits := h.amount <= left && left > 0 && (!c.mustAsk || asked)
		if !fits && !alone {
			changed := b.changed
			b.mu.Unlock()
			var err error
			select {
			case <-changed:
			case <-ctx.Done():
				err = ctx.Err()
			}
			b.mu.Lock()
			if err != nil {
				return hold{}, err
			}
			continue
		}
		if !fits && !asked {
			b.mu.Unlock()
			exact, err := ask(ctx)
			b.mu.Lock()
			if err != nil && c.mustAsk {
				return hold{}, refuse("the size of a PDF could not be found: %v", err)
			}
			if err == nil {
				// Anthropic calls its count an estimate that can be off by a little.
				total = exact + exact/50 + fixedTokens
			}
			asked = true
			continue
		}
		if !fits && c.budget == 0 {
			// The price of a token of reply does not depend on how many there are.
			perReply := c.model.at(e.cached + e.fresh).output
			if e.us {
				perReply = inUS(perReply)
			}
			spare := int64(left - c.model.highest(e, 0) - 1)
			if short := spare * perMillion / perReply; spare > 0 && short >= minReply && short < c.maxTokens {
				h.maxTokens = short
				h.amount = c.model.highest(e, short)
				fits = h.amount <= left
			}
		}
		if !fits {
			if r.limits.Cost-r.spent <= b.limit-b.spent {
				return hold{}, b.stop(r, "this run reached its limit of $%.2f", dollars(r.limits.Cost))
			}
			return hold{}, b.stop(r, "all runs together reached the limit of $%.2f a day", dollars(b.limit))
		}
		r.steps++
		h.step = r.steps
		r.held += h.amount
		b.held += h.amount
		r.cache.lend(h.cached > 0)
		return h, nil
	}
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
func (b *budget) stop(r *run, format string, args ...any) error {
	r.stopped = limitError(fmt.Sprintf(format, args...))
	b.wake()
	return r.stopped
}

// end makes a run take no more requests. A run that had already stopped keeps
// its reason.
func (b *budget) end(r *run, why error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.stopped == nil {
		r.stopped = why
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
// most tokens the rest can make.
func (c *cache) expect(p prefix, now time.Time) (cached, fresh int64) {
	if c.lost || c.lent || p.unsure {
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
