// Package ledger holds Bulkhead's record of its runs.
package ledger

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// Run is the record of one run: one guest working on one goal.
type Run struct {
	ID string `json:"id"`
	// Project is the project's Git folder, which outlives a worktree.
	Project string `json:"project"`
	// Commit is the project commit the guest started from.
	Commit string `json:"commit"`
	Goal   string `json:"goal"`
	// Details is what Claude Code gets to read after the goal, such as the output
	// of a failed check.
	Details string `json:"details,omitempty"`
	Model   string `json:"model,omitempty"`
	// Profile names the network profile, and Approved are the websites and actions
	// the owner approved for this run. See policy.Rules.
	Profile  string   `json:"profile"`
	Approved []string `json:"approved,omitempty"`
	NoList   bool     `json:"no_list,omitempty"`
	// Denied are the websites and actions the owner refused this run.
	Denied []string `json:"denied,omitempty"`
	// Engine and Guest find the guest again after the daemon restarts.
	Engine string `json:"engine"`
	Guest  string `json:"guest"`

	State   State     `json:"state"`
	Created time.Time `json:"created"`
	// Ended is zero until the run is interrupted or done.
	Ended time.Time `json:"ended,omitzero"`
	// Stop says what stopped the run last, and is empty if nothing did.
	Stop Stop `json:"stop,omitempty"`
	// Kept is until when a Stopped run's guest stays, shut down, so that the run
	// can go on in it. It is zero while the guest is not safely shut down yet.
	Kept time.Time `json:"kept,omitzero"`

	Limits Limits `json:"limits"`
	Spent  Spent  `json:"spent"`
	// Result is the summary the guest handed in, or else what Claude Code said last.
	Result string `json:"result,omitempty"`
	// Problem says why the run did not end as it should, and is empty if it did.
	Problem string `json:"problem,omitempty"`
	// Require is the proof the owner asked for when the run began. A guest can add
	// to it and take nothing away.
	Require []ProofKind `json:"require,omitempty"`
	// Proof is what the patch needs before it may land.
	Proof []Proof `json:"proof,omitempty"`
	// Notes are the files of the notes this run proposes.
	Notes []string `json:"notes,omitempty"`
	// Fixes is the run whose failed CI this run works on, and FixedBy the other
	// way round.
	Fixes   string `json:"fixes,omitempty"`
	FixedBy string `json:"fixed_by,omitempty"`
}

// State is where a run is in its life.
type State string

const (
	// Running means the guest is working.
	Running State = "running"
	// Waiting means the guest waits for the owner's answer.
	Waiting State = "waiting"
	// Stopped means the run reached a limit or its owner stopped it, so the
	// gateway takes none of its requests. It can go on until Kept, and is Done
	// after that. If the daemon dies before Kept is set, it is Interrupted.
	Stopped State = "stopped"
	// Interrupted means the daemon or the guest crashed. The run cannot go on.
	Interrupted State = "interrupted"
	// Done means the run is over and its guest is gone. Problem says whether it
	// reached its goal or was cut short; a patch may be there either way.
	Done State = "done"
	// Landed means the owner applied the run's patch.
	Landed State = "landed"
)

// next lists the states each state may turn into.
var next = map[State][]State{
	Running: {Waiting, Stopped, Interrupted, Done},
	Waiting: {Running, Stopped, Interrupted},
	Stopped: {Running, Interrupted, Done},
	Done:    {Landed},
}

// Stop is what stopped a run.
type Stop string

const (
	ByOwner    Stop = "owner"
	AtCost     Stop = "dollars"
	AtSteps    Stop = "steps"
	AtTime     Stop = "minutes"
	AtDay      Stop = "day" // the limit of all runs together
	AtRefusals Stop = "refusals"
	AtTraffic  Stop = "traffic" // requests past the gateway, to websites
)

// MicroUSD is money in millionths of a US dollar, so that adding up many small
// requests never rounds.
type MicroUSD int64

// Limits stop a run. Zero allows nothing.
type Limits struct {
	Cost  MicroUSD      `json:"cost_micro_usd"`
	Steps int           `json:"steps"`
	Time  time.Duration `json:"time_ns"`
}

// Spent is what a run has used.
type Spent struct {
	Cost MicroUSD `json:"cost_micro_usd"`
	// Estimated is true under a plan login, where no bill confirms Cost.
	Estimated bool          `json:"estimated"`
	Steps     int           `json:"steps"`
	Time      time.Duration `json:"time_ns"`
}

// Proof is one check a patch needs that its guest could not run.
type Proof struct {
	Kind   ProofKind `json:"kind"`
	Passed bool      `json:"passed"`
	// Failed is true once the check ran and did not pass.
	Failed bool `json:"failed,omitempty"`
}

// ProofKind is where a proof has to be made.
type ProofKind string

const (
	// CI is the project's own hosted checks.
	CI ProofKind = "ci"
	// App is a check in an app the guest cannot run.
	App ProofKind = "app"
	// Mac is a build or a check on a real Mac.
	Mac ProofKind = "mac"
)

// ProofKinds is every kind of proof.
var ProofKinds = []ProofKind{CI, App, Mac}

// ErrRefused means a change would break a rule of the run's life.
var ErrRefused = errors.New("refused")

// check reports whether a stored run may change from old to r.
func (r Run) check(old Run) error {
	if r.ID != old.ID {
		return fmt.Errorf("%w: run %s cannot change its ID to %s", ErrRefused, old.ID, r.ID)
	}
	if r.State == old.State {
		return nil
	}
	if !slices.Contains(next[old.State], r.State) {
		return fmt.Errorf("%w: run %s cannot go from %s to %s", ErrRefused, r.ID, old.State, r.State)
	}
	if r.State == Landed {
		r.State = old.State
		return r.MayLand()
	}
	return nil
}

// MayLand reports why the run's patch may not land yet. Landing writes to the
// owner's project, so this is asked before it and not only when it is recorded.
func (r Run) MayLand() error {
	if r.State != Done {
		return fmt.Errorf("%w: run %s is %s, and only a run that is %s can land", ErrRefused, r.ID, r.State, Done)
	}
	for _, p := range r.Proof {
		switch {
		case p.Failed && r.FixedBy != "":
			return fmt.Errorf("%w: the %s proof of run %s failed, and run %s works on that", ErrRefused, p.Kind, r.ID, r.FixedBy)
		case p.Failed:
			return fmt.Errorf("%w: the %s proof of run %s failed", ErrRefused, p.Kind, r.ID)
		case !p.Passed:
			return fmt.Errorf("%w: run %s still needs its %s proof", ErrRefused, r.ID, p.Kind)
		}
	}
	return nil
}
