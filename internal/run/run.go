// Package run takes one goal through one guest: it makes the guest, checks its
// wall, brings the project and its tools in, runs Claude Code, brings the patch
// out and deletes the guest, whatever happened in between. Only the guest of a run
// that was stopped stays for a while, shut down, so that the run can go on.
package run

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
	"github.com/vinhyard/bulkhead/internal/tools"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

// Where things are in a guest.
const (
	projectFolder = "/sandbox/project"
	toolsFolder   = "/sandbox/tools"
)

// The size of a guest. Two of them at once do not fit a 16 GB Mac.
const (
	cpus      = 2
	memoryMiB = 2048
)

// Kept is how long the guest of a stopped run stays.
const Kept = 24 * time.Hour

// Taking is how long it may take to bring a patch out of its guest and to check it.
const Taking = 5 * time.Minute

// Runner runs goals, one at a time.
type Runner struct {
	Engine engine.Engine
	// Name is the engine's name in the run records.
	Name    string
	Records *ledger.Ledger
	Gateway *gateway.Gateway
	// Port is where Gateway listens.
	Port int
	// PlanToken is a Claude plan's login token. It enters each guest for its run.
	// It is empty if the gateway pays with an API key, which enters none.
	PlanToken string
	// State is the daemon's folder.
	State string
	// Keep is how long the guest of a stopped run stays, and how long a guest at work
	// waits for the owner.
	Keep time.Duration
	// Taking is how long a patch may take. After that the run has none.
	Taking time.Duration
	// Tools are what guests may call, and Desk holds what they ask of the owner.
	Tools *broker.Tools
	Desk  broker.Desk
	// Image returns the image for guests, and makes it first if needed.
	Image func(context.Context) (string, error)
	// Forwarding reports whether the Mac passes traffic between its networks.
	Forwarding func() (bool, error)

	one      sync.Mutex
	changing sync.Mutex // held while a live run's rules change, and guards job.rules
	mu       sync.Mutex // guards now and live, and how much live did
	now      *going     // nil while no run is going on
	live     *job       // the run whose guest may do something
}

// Request is one goal for one project.
type Request struct {
	// Project is a folder in the project on the Mac.
	Project string
	// Commit is where the guest starts: anything Git takes for a commit.
	Commit string
	Goal   string
	// Details, Require and Fixes are as in ledger.Run.
	Details string
	Require []ledger.ProofKind
	Fixes   string
	Model   string
	Limits  ledger.Limits
	Rules   policy.Rules
}

func (r Request) check() error {
	switch {
	case !filepath.IsAbs(r.Project):
		return fmt.Errorf("the project %q must be an absolute path", r.Project)
	case strings.TrimSpace(r.Goal) == "":
		return errors.New("a run needs a goal")
	case len(r.Goal)+len(r.Details) > 1<<20:
		return errors.New("the goal is over 1 MiB")
	case !gateway.Offers(r.Model):
		return fmt.Errorf("the gateway lets no model %q through", r.Model)
	case r.Limits.Cost <= 0 || r.Limits.Steps <= 0 || r.Limits.Time <= 0:
		return errors.New("a run needs a limit on dollars, steps and time, each above zero")
	}
	for _, kind := range r.Require {
		if !slices.Contains(ledger.ProofKinds, kind) {
			return fmt.Errorf("there is no proof %q", kind)
		}
	}
	return nil
}

// Resume asks for a stopped run to go on.
type Resume struct {
	Run string
	// Limits replace the run's own, which count from its first start. Zero leaves
	// one as it is.
	Limits ledger.Limits
}

// going is a run on its way. Its owner can stop it from another program.
type going struct {
	id   string
	done chan struct{} // closed once the record says how it ended

	mu    sync.Mutex
	stop  context.CancelCauseFunc // ends what the run is doing; nil once it is over anyway
	asked bool
}

// ask has the run stop, unless it is coming to its end already.
func (g *going) ask() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = true
	if g.stop != nil {
		g.stop(errOwner)
	}
}

// now sets what ask ends from here on. It returns false if ask came first.
func (g *going) now(stop context.CancelCauseFunc) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stop = stop
	return !g.asked
}

// cut is why a run was stopped from the outside.
type cut struct {
	stop ledger.Stop
	why  string
}

func (c cut) Error() string { return c.why }

var (
	errOwner = cut{ledger.ByOwner, "its owner stopped this run"}
	errDied  = errors.New("the daemon ended during the run")
	errOne   = errors.New("another run is going on, and this Mac holds one guest at a time")
)

// begin makes a run the one that is going on. owner ends when the program that
// asked for the run goes away, which stops the run. end must be called.
func (r *Runner) begin(ctx, owner context.Context, id string) (_ context.Context, g *going, cancel context.CancelCauseFunc, end func()) {
	ctx, cancel = context.WithCancelCause(ctx)
	g = &going{id: id, done: make(chan struct{}), stop: cancel}
	r.mu.Lock()
	r.now = g
	r.mu.Unlock()
	ignore := context.AfterFunc(owner, g.ask)
	return ctx, g, cancel, func() {
		ignore()
		r.mu.Lock()
		r.now = nil
		r.mu.Unlock()
		close(g.done)
		cancel(nil)
	}
}

// Run does one goal and returns the run's record as it ended: Done, or Stopped
// with its guest kept. say gets a line for the owner whenever there is news, safe
// to show in a terminal. An error means that the run was interrupted, or never
// began and has no record.
//
// The run is interrupted if ctx ends, and stopped if owner does.
func (r *Runner) Run(ctx, owner context.Context, q Request, say func(string)) (ledger.Run, error) {
	if err := q.check(); err != nil {
		return ledger.Run{}, err
	}
	if !r.one.TryLock() {
		return ledger.Run{}, errOne
	}
	defer r.one.Unlock()
	if err := r.mayStart(); err != nil {
		return ledger.Run{}, err
	}
	allowed, err := r.allowlist(q.Rules)
	if err != nil {
		return ledger.Run{}, err
	}
	limits, err := r.network(q.Rules, allowed)
	if err != nil {
		return ledger.Run{}, err
	}
	id := strings.ToLower(rand.Text()[:10])
	daemon := ctx
	ctx, g, cancel, end := r.begin(ctx, owner, id)
	defer end()
	project, err := workspace.Open(ctx, q.Project)
	if err != nil {
		return ledger.Run{}, err
	}
	commit, err := project.Commit(ctx, q.Commit)
	if err != nil {
		return ledger.Run{}, err
	}
	// The tools of the commit, like the rest of the project: an uncommitted list
	// stays on the Mac.
	list, err := project.File(ctx, commit, tools.File)
	if err != nil {
		return ledger.Run{}, err
	}
	var needed []tools.Tool
	if list != nil {
		if needed, err = tools.Parse(list); err != nil {
			return ledger.Run{}, err
		}
	}
	say("getting the guest image and the project's tools")
	image, err := r.Image(ctx)
	if err != nil {
		return ledger.Run{}, err
	}
	if err := tools.Fetch(ctx, needed, r.cache()); err != nil {
		return ledger.Run{}, err
	}

	record := ledger.Run{ID: id, Project: project.GitDir, Commit: commit, Goal: q.Goal, Details: q.Details, Model: q.Model,
		Profile: string(q.Rules.Profile), Approved: q.Rules.Approved, NoList: q.Rules.NoList, Engine: r.Name, Guest: "run-" + id, State: ledger.Running, Created: time.Now(), Limits: q.Limits,
		Require: q.Require, Fixes: q.Fixes}
	if err := r.Records.Add(ctx, record); err != nil {
		return ledger.Run{}, err
	}
	j := job{Runner: r, record: record, project: project, needed: needed, image: image, daemon: daemon, going: g, cancel: cancel,
		rules: q.Rules, list: allowed, limits: limits, enough: func(error) {}}
	defer j.keepNews(say)()
	j.say("run " + id)
	r.setLive(&j)
	// Until the guest is put away, the engine still tells what it did.
	defer r.setLive(nil)
	err = r.Gateway.Changed(id, q.Rules, "the run starts")
	if err == nil && q.Fixes != "" {
		err = r.Records.Update(ctx, q.Fixes, func(failed *ledger.Run) error {
			failed.FixedBy = id
			return nil
		})
	}
	var ended ending
	if err == nil {
		ended, err = j.do(ctx, j.prepare)
	}
	if err == errOwner {
		ended, err = ending{problem: errOwner.why + " before Claude Code started"}, nil
	}
	return j.settle(ctx, ended, err)
}

// Resume has a stopped run go on in the guest it had, and returns like Run. If it
// fails before Claude Code starts, the run is Stopped as before.
func (r *Runner) Resume(ctx, owner context.Context, q Resume, say func(string)) (ledger.Run, error) {
	if !r.one.TryLock() {
		return ledger.Run{}, errOne
	}
	defer r.one.Unlock()
	if err := r.mayStart(); err != nil {
		return ledger.Run{}, err
	}
	before, err := r.Records.Get(ctx, q.Run)
	if err != nil {
		return ledger.Run{}, err
	}
	// Only its owner resumes a run, so it goes by the allowlist as it is now.
	rules := policy.Rules{Profile: policy.Profile(before.Profile), Approved: before.Approved, NoList: before.NoList}
	allowed, err := r.allowlist(rules)
	if err != nil {
		return ledger.Run{}, err
	}
	limits, err := r.network(rules, allowed)
	if err != nil {
		return ledger.Run{}, err
	}
	project, err := workspace.Open(ctx, before.Project)
	if err != nil {
		return ledger.Run{}, err
	}
	daemon := ctx
	ctx, g, cancel, end := r.begin(ctx, owner, q.Run)
	defer end()
	record := before
	// Running before anything happens to the guest: if the daemon dies from here
	// on, nobody knows what state the guest is in.
	err = r.Records.Update(ctx, q.Run, func(run *ledger.Run) error {
		if err := r.mayResume(*run, time.Now()); err != nil {
			return err
		}
		before = *run
		if err := raise(run, q.Limits); err != nil {
			return err
		}
		run.State, run.Kept, run.Stop, run.Problem = ledger.Running, time.Time{}, "", ""
		record = *run
		return nil
	})
	if err != nil {
		return ledger.Run{}, err
	}
	j := job{Runner: r, record: record, project: project, daemon: daemon, going: g, cancel: cancel,
		rules: rules, list: allowed, limits: limits, denied: record.Denied, enough: func(error) {}}
	defer j.keepNews(say)()
	j.say("run " + record.ID + " goes on")
	r.setLive(&j)
	defer r.setLive(nil)
	var ended ending
	if err = r.Gateway.Changed(record.ID, rules, "the run goes on"); err == nil {
		ended, err = j.do(ctx, j.wake)
	}
	if err != nil && !j.started {
		return j.putBack(ctx, before, err)
	}
	return j.settle(ctx, ended, err)
}

func (r *Runner) mayResume(run ledger.Run, now time.Time) error {
	switch {
	case run.State != ledger.Stopped:
		return fmt.Errorf("run %s is %s, and only a run that is %s can go on", run.ID, run.State, ledger.Stopped)
	case run.Engine != r.Name:
		return fmt.Errorf("the guest of run %s is one of the engine %s", run.ID, run.Engine)
	case unsettled(run):
		return stays(run.ID)
	case !now.Before(run.Kept):
		return fmt.Errorf("run %s was stopped too long ago, and its guest is gone", run.ID)
	}
	return nil
}

// raise sets a run's new limits. It refuses if the run would only stop again.
func raise(run *ledger.Run, to ledger.Limits) error {
	old := run.Limits
	if to.Cost != 0 {
		run.Limits.Cost = to.Cost
	}
	if to.Steps != 0 {
		run.Limits.Steps = to.Steps
	}
	if to.Time != 0 {
		run.Limits.Time = to.Time
	}
	// A run stops at its dollars before it has spent them all, once the next
	// request could cost more than is left.
	switch {
	case run.Limits.Cost <= run.Spent.Cost || run.Stop == ledger.AtCost && run.Limits.Cost <= old.Cost:
		return fmt.Errorf("run %s used up its $%.2f; raise the limit with -dollars", run.ID, float64(old.Cost)/1e6)
	case run.Limits.Steps <= run.Spent.Steps:
		return fmt.Errorf("run %s used up its %d steps; raise the limit with -steps", run.ID, old.Steps)
	case run.Limits.Time <= run.Spent.Time:
		return fmt.Errorf("run %s used up its %s; raise the limit with -minutes", run.ID, old.Time)
	}
	return nil
}

// Kill stops a run for its owner and returns its record once it has stopped. The
// guest of a run at work is kept as after a limit. A run that had stopped already
// is ended for good, and its guest deleted.
func (r *Runner) Kill(ctx context.Context, id string) (ledger.Run, error) {
	r.mu.Lock()
	g := r.now
	r.mu.Unlock()
	if g != nil && g.id == id {
		g.ask()
		select {
		case <-g.done:
		case <-ctx.Done():
			return ledger.Run{}, ctx.Err()
		}
		run, err := r.Records.Get(ctx, id)
		if err == nil && unsettled(run) {
			err = stays(id)
		}
		return run, err
	}
	err := r.Records.Update(ctx, id, func(run *ledger.Run) error {
		if unsettled(*run) {
			return stays(id)
		}
		if run.State != ledger.Stopped {
			return fmt.Errorf("run %s is %s, so there is nothing to stop", id, run.State)
		}
		// Its time is over. If the daemon dies before the guest is deleted, the
		// next one sees that too.
		if now := time.Now(); now.Before(run.Kept) {
			run.Kept = now
		}
		return nil
	})
	if err != nil {
		return ledger.Run{}, err
	}
	return r.expire(ctx, id)
}

// unsettled reports whether a run's record lacks its end. Such a run is either at
// work, or its guest could not be put away and waits for the next daemon.
func unsettled(run ledger.Run) bool {
	return run.State == ledger.Running || run.State == ledger.Waiting || run.State == ledger.Stopped && run.Kept.IsZero()
}

func stays(id string) error {
	return fmt.Errorf("the guest of run %s is still there, and is deleted when the daemon starts again", id)
}

// expire deletes the guest of a stopped run whose time is over. Its patch stays.
func (r *Runner) expire(ctx context.Context, id string) (ledger.Run, error) {
	run, err := r.Records.Get(ctx, id)
	if err != nil || run.Engine != r.Name || run.State != ledger.Stopped || run.Kept.IsZero() || time.Now().Before(run.Kept) {
		return run, err
	}
	// Nobody resumes it meanwhile: its time is over.
	if err := r.Engine.Delete(ctx, run.Guest); err != nil {
		return run, fmt.Errorf("delete the guest of run %s: %w", id, err)
	}
	return r.write(ctx, id, func(run *ledger.Run) {
		run.State, run.Ended, run.Kept = ledger.Done, time.Now(), time.Time{}
	})
}

// Tidy deletes the guests of stopped runs whose time is over.
func (r *Runner) Tidy(ctx context.Context) error {
	runs, err := r.Records.All(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, run := range runs {
		if run.State == ledger.Stopped {
			_, err := r.expire(ctx, run.ID)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) cache() string { return filepath.Join(r.State, "cache") }

// ending is how a run came to its end.
type ending struct {
	result, problem string
	// stop is what stopped it, and empty if Claude Code ended by itself.
	stop ledger.Stop
	// proof is what the patch needs, and nil if there is no patch.
	proof []ledger.Proof
}

// settle ends a run. If it was stopped, its guest is shut down and kept; in every
// other case the guest is deleted.
func (j *job) settle(ctx context.Context, ended ending, failed error) (ledger.Run, error) {
	r, id, guest := j.Runner, j.record.ID, j.record.Guest
	// From here on nothing must be left behind, whoever has gone away.
	ctx = context.WithoutCancel(ctx)
	if failed == nil && ended.stop != "" {
		failed = r.Engine.Stop(ctx, guest)
		if failed == nil {
			return r.write(ctx, id, func(run *ledger.Run) {
				run.State, run.Stop, run.Kept = ledger.Stopped, ended.stop, time.Now().Add(r.Keep)
				run.Result, run.Problem, run.Proof = ended.result, ended.problem, ended.proof
			})
		}
	}
	if left := r.Engine.Delete(ctx, guest); left != nil {
		// The record still says the run is going on, so the next daemon's Recover
		// finds the guest.
		return j.record, errors.Join(failed, fmt.Errorf("the guest is still there, and is deleted when the daemon starts again: %w", left))
	}
	return r.finish(ctx, id, ended, failed)
}

// putBack makes a run that could not go on Stopped again, as it was before.
func (j *job) putBack(ctx context.Context, before ledger.Run, failed error) (ledger.Run, error) {
	ctx = context.WithoutCancel(ctx)
	if err := j.Engine.Stop(ctx, before.Guest); err != nil {
		return j.settle(ctx, ending{}, errors.Join(failed, err))
	}
	run, err := j.write(ctx, before.ID, func(run *ledger.Run) {
		run.State, run.Kept, run.Stop, run.Problem, run.Limits = ledger.Stopped, before.Kept, before.Stop, before.Problem, before.Limits
	})
	return run, errors.Join(fmt.Errorf("run %s could not go on, and is stopped as before: %w", before.ID, failed), err)
}

// finish writes the end of a run into its record.
func (r *Runner) finish(ctx context.Context, id string, ended ending, failed error) (ledger.Run, error) {
	run, err := r.write(ctx, id, func(run *ledger.Run) {
		run.State, run.Ended, run.Kept = ledger.Done, time.Now(), time.Time{}
		run.Result, run.Problem, run.Proof = ended.result, ended.problem, ended.proof
		if failed != nil {
			run.State, run.Problem = ledger.Interrupted, failed.Error()
		}
	})
	return run, errors.Join(failed, err)
}

// write changes a run's record and returns it as it is then.
func (r *Runner) write(ctx context.Context, id string, change func(*ledger.Run)) (ledger.Run, error) {
	err := r.Records.Update(ctx, id, func(run *ledger.Run) error {
		change(run)
		return nil
	})
	run, got := r.Records.Get(ctx, id)
	return run, errors.Join(err, got)
}

// Recover ends the runs that were going on when an earlier daemon died, and
// deletes their guests. A run that had stopped by then lost nothing, and keeps
// its guest until its time is over. Call it before the first Run.
func (r *Runner) Recover(ctx context.Context) error {
	records, err := r.Records.All(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, record := range records {
		if record.Engine != r.Name || !unsettled(record) {
			continue
		}
		if err := r.Engine.Delete(ctx, record.Guest); err != nil {
			errs = append(errs, fmt.Errorf("delete the guest of run %s: %w", record.ID, err))
			continue
		}
		_, err := r.write(ctx, record.ID, func(run *ledger.Run) {
			run.State, run.Ended, run.Problem = ledger.Interrupted, time.Now(), errDied.Error()
		})
		errs = append(errs, err)
	}
	return errors.Join(append(errs, r.Tidy(ctx))...)
}
