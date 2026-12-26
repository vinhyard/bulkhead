package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
)

// Verdict is what the owner says to one request.
type Verdict struct {
	Request string
	Does    Does
	// Answer is for a question.
	Answer string
}

// Does is one of the things an owner can do with a request.
type Does string

const (
	Approve Does = "approve"
	Deny    Does = "deny"
	Reply   Does = "answer"
)

// Asks lists what waits for the owner.
func (r *Runner) Asks() []broker.Request { return append(r.Tools.Changed(), r.Desk.Open()...) }

// Decide carries out the owner's verdict on one request and says what came of it. It
// is the owner's: no request of a guest may lead here.
func (r *Runner) Decide(ctx context.Context, v Verdict) (said string, err error) {
	if !slices.Contains([]Does{Approve, Deny, Reply}, v.Does) {
		return "", fmt.Errorf("nobody can %q a request", v.Does)
	}
	for _, q := range r.Tools.Changed() {
		if q.ID != v.Request {
			continue
		}
		if v.Does != Approve {
			return fmt.Sprintf("the tool %s stays closed until you approve it", q.Tool), nil
		}
		return fmt.Sprintf("runs that start from now on can use the tool %s as it is now", q.Tool), r.Tools.Approve(q.ID)
	}
	err = r.Desk.Decide(v.Request, func(q broker.Request) (made broker.Decision, err error) {
		said, made, err = r.decide(ctx, q, v)
		return made, err
	})
	return said, err
}

// decide carries out a verdict on what a guest asked. The guest hears of it only if
// that worked.
func (r *Runner) decide(ctx context.Context, q broker.Request, v Verdict) (said string, made broker.Decision, err error) {
	switch {
	case q.Kind == broker.Question && v.Does == Approve:
		return "", made, fmt.Errorf("request %s is a question; answer it with: bulkhead answer %s \"TEXT\"", q.ID, q.ID)
	case q.Kind == broker.Question && v.Does == Reply:
		if made.Answer = strings.TrimSpace(v.Answer); made.Answer == "" {
			return "", made, errors.New("the answer is empty")
		}
		made.Approved, said = true, fmt.Sprintf("run %s gets the answer", q.Run)
	case q.Kind == broker.Question:
		said = fmt.Sprintf("run %s goes on without an answer", q.Run)
	case v.Does == Reply:
		return "", made, fmt.Errorf("request %s asks for a website; decide it with: bulkhead approve %s, or: bulkhead deny %s", q.ID, q.ID, q.ID)
	case v.Does == Approve:
		made.Approved, said = true, fmt.Sprintf("run %s may do this until it is over: %s", q.Run, strings.Join(q.Opens, "; "))
	default:
		said = fmt.Sprintf("run %s does without %s, and cannot ask for it again", q.Run, q.Access)
	}
	if err := r.Gateway.Decided(q.Run, "the owner decided: "+said, made.Answer); err != nil {
		return "", made, err
	}
	if q.Kind == broker.Access && made.Approved {
		err = r.change(ctx, q.Run, "the owner approved what the guest asked for", func(j *job) (policy.Rules, []string, error) {
			return j.rules.Grant(q.Access), j.list, nil
		})
	} else if q.Kind == broker.Access {
		err = r.deny(ctx, q.Run, q.Access)
	}
	if err != nil {
		return "", made, err
	}
	if j, err := r.at(q.Run); err == nil {
		news := "the owner decided: " + said
		if made.Answer != "" {
			news += "\n" + broker.Quote(made.Answer)
		}
		j.say(news)
	}
	return said, made, nil
}

// deny keeps a run from asking for something again.
func (r *Runner) deny(ctx context.Context, id, access string) error {
	r.changing.Lock()
	defer r.changing.Unlock()
	j, err := r.at(id)
	if err != nil {
		return err
	}
	j.denied = append(slices.Clone(j.denied), access)
	return r.Records.Update(context.WithoutCancel(ctx), id, func(run *ledger.Run) error {
		run.Denied = j.denied
		return nil
	})
}

// at returns the live run with this ID.
func (r *Runner) at(id string) (*job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live == nil || r.live.record.ID != id {
		return nil, fmt.Errorf("run %s is not going on", id)
	}
	return r.live, nil
}
