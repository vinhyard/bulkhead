package run

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
)

// maxTraffic is how many web requests and refused connections a run may make.
// Installing a large project's packages takes a few thousand. A guest must not be
// able to fill the Mac's disk: each is a line in the log, and for each connection to
// an allowed site OpenShell 0.1.12 writes 300 KB, which stay until the guest is
// deleted.
const maxTraffic = 10_000

var errTraffic = cut{ledger.AtTraffic, fmt.Sprintf("this run was stopped after %d web requests and refused connections", maxTraffic)}

// network returns the limits that rules stand for, on this engine.
func (r *Runner) network(rules policy.Rules) (engine.Network, error) {
	list, err := policy.Allowlist(r.State)
	if err != nil {
		return engine.Network{}, err
	}
	limits, err := rules.Network(list, r.Port)
	if err != nil {
		return engine.Network{}, err
	}
	return limits, limits.Validate(r.Engine.HostName())
}

// Watch logs what the live run's guest does on the network. It is for
// engine.Options.Watch.
func (r *Runner) Watch(t engine.Traffic) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.live
	if j == nil || j.record.Guest != t.Guest {
		return fmt.Errorf("no run has the guest %s", t.Guest)
	}
	j.traffic++
	if j.traffic > maxTraffic {
		if j.traffic == maxTraffic+1 {
			r.Gateway.Ended(j.record.ID, errTraffic.Error())
			j.enough(errTraffic)
		}
		return errTraffic
	}
	return r.Gateway.Saw(j.record.ID, t)
}

// Change puts the live run on other rules, wider ones too. It is the owner's: no
// request of a guest may lead here.
func (r *Runner) Change(ctx context.Context, id string, rules policy.Rules) error {
	return r.change(ctx, id, "the owner asked for it", func(policy.Rules) (policy.Rules, error) { return rules, nil })
}

// Narrow puts the live run on a profile that allows no more than its own. Its
// guest may ask for that.
func (r *Runner) Narrow(ctx context.Context, id string, to policy.Profile) error {
	return r.change(ctx, id, "the guest asked for it", func(now policy.Rules) (policy.Rules, error) { return now.Narrow(to) })
}

func (r *Runner) change(ctx context.Context, id, reason string, to func(policy.Rules) (policy.Rules, error)) error {
	r.changing.Lock()
	defer r.changing.Unlock()
	r.mu.Lock()
	j := r.live
	r.mu.Unlock()
	if j == nil || j.record.ID != id {
		return fmt.Errorf("run %s is not going on", id)
	}
	rules, err := to(j.rules)
	if err != nil {
		return err
	}
	limits, err := r.network(rules)
	if err != nil {
		return err
	}
	if err := r.Gateway.Changed(id, rules, reason); err != nil {
		return err
	}
	// Whoever asked may go away, but not leave a change half done.
	ctx = context.WithoutCancel(ctx)
	if err := r.Engine.SetNetwork(ctx, j.record.Guest, limits); err != nil {
		// Before there is a guest, nothing has changed. After that nobody knows, and
		// a run that may reach more than the log says must not go on.
		if !errors.Is(err, engine.ErrNotFound) {
			if back := r.Engine.SetNetwork(ctx, j.record.Guest, j.limits); back != nil {
				err = errors.Join(err, r.Engine.Stop(ctx, j.record.Guest))
			}
		}
		return errors.Join(err, r.Gateway.Changed(id, j.rules, "the change failed"))
	}
	j.rules, j.limits = rules, limits
	return r.Records.Update(ctx, id, func(record *ledger.Run) error {
		record.Profile, record.Approved = string(rules.Profile), rules.Approved
		return nil
	})
}

// allowed returns what the run may reach at this moment.
func (j *job) allowed() (policy.Rules, engine.Network) {
	j.changing.Lock()
	defer j.changing.Unlock()
	return j.rules, j.limits
}

// setLive says which run is the live one, or nil.
func (r *Runner) setLive(j *job) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.live = j
}

// onTraffic says what ends the work of a run that made too much traffic.
func (j *job) onTraffic(enough func(error)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.enough = enough
}

// reach describes the limits in a few words, for the owner and for the agent.
func reach(n engine.Network) string {
	if len(n.Allow) == 0 {
		return "no website"
	}
	var hosts, acts []string
	for _, site := range n.Allow {
		hosts = append(hosts, site.Host)
		for _, a := range site.Actions {
			acts = append(acts, a.Method+" https://"+site.Host+a.Path)
		}
	}
	text := "only these websites, over HTTPS, with GET and HEAD requests: " + strings.Join(hosts, ", ")
	if len(acts) > 0 {
		text += "; and these requests: " + strings.Join(acts, ", ")
	}
	return text
}

// giveUp tells the agent how to narrow its run.
func giveUp(rules policy.Rules) string {
	if rules.Profile == policy.Sealed {
		return ""
	}
	return ` When you need no website any more, you may give up that reach for good: curl -sS -H "$ANTHROPIC_CUSTOM_HEADERS" -d profile=sealed "$ANTHROPIC_BASE_URL` + gateway.ProfilePath + `".`
}
