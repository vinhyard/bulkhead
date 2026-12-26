// Package run takes one goal through one guest: it makes the guest, checks its
// wall, brings the project and its tools in, runs Claude Code, brings the patch
// out and deletes the guest, whatever happened in between.
package run

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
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
	// Image returns the image for guests, and makes it first if needed.
	Image func(context.Context) (string, error)
	// Forwarding reports whether the Mac passes traffic between its networks.
	Forwarding func() (bool, error)

	one sync.Mutex
}

// Request is one goal for one project.
type Request struct {
	// Project is a folder in the project on the Mac.
	Project string
	// Commit is where the guest starts: anything Git takes for a commit.
	Commit string
	Goal   string
	Model  string
	Limits ledger.Limits
}

func (r Request) check() error {
	switch {
	case !filepath.IsAbs(r.Project):
		return fmt.Errorf("the project %q must be an absolute path", r.Project)
	case strings.TrimSpace(r.Goal) == "":
		return errors.New("a run needs a goal")
	case len(r.Goal) > 1<<20:
		return errors.New("the goal is over 1 MiB")
	case !gateway.Offers(r.Model):
		return fmt.Errorf("the gateway lets no model %q through", r.Model)
	case r.Limits.Cost <= 0 || r.Limits.Steps <= 0 || r.Limits.Time <= 0:
		return errors.New("a run needs a limit on dollars, steps and time, each above zero")
	}
	return nil
}

// Run does one goal and returns the run's record as it ended. say gets a line
// for the owner whenever there is news, safe to show in a terminal. An error
// means that the run was interrupted, or never began and has no record.
func (r *Runner) Run(ctx context.Context, q Request, say func(string)) (ledger.Run, error) {
	if err := q.check(); err != nil {
		return ledger.Run{}, err
	}
	if !r.one.TryLock() {
		return ledger.Run{}, errors.New("another run is going on, and this Mac holds one guest at a time")
	}
	defer r.one.Unlock()
	if err := r.mayStart(); err != nil {
		return ledger.Run{}, err
	}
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

	id := strings.ToLower(rand.Text()[:10])
	record := ledger.Run{ID: id, Project: project.GitDir, Commit: commit, Goal: q.Goal, Profile: "sealed",
		Engine: r.Name, Guest: "run-" + id, State: ledger.Running, Created: time.Now(), Limits: q.Limits}
	if err := r.Records.Add(ctx, record); err != nil {
		return ledger.Run{}, err
	}
	say("run " + id)
	token, err := r.Gateway.Add(ctx, id, gateway.Allow{})
	var ended ending
	if err == nil {
		j := job{Runner: r, record: record, project: project, needed: needed, image: image, model: q.Model, token: token, say: say}
		ended, err = j.do(ctx)
	}
	// From here on the owner's interrupt must not leave anything behind.
	ctx = context.WithoutCancel(ctx)
	r.Gateway.End(id)
	if left := r.Engine.Delete(ctx, record.Guest); left != nil {
		// The record still says the run is going on, so the next daemon's Recover
		// finds the guest.
		return record, errors.Join(err, fmt.Errorf("the guest is still there, and is deleted when the daemon starts again: %w", left))
	}
	return r.finish(ctx, id, ended, err)
}

func (r *Runner) cache() string { return filepath.Join(r.State, "cache") }

// ending is how a run came to its end.
type ending struct{ result, problem string }

// finish writes the end of a run into its record.
func (r *Runner) finish(ctx context.Context, id string, ended ending, failed error) (ledger.Run, error) {
	err := r.Records.Update(ctx, id, func(record *ledger.Run) error {
		record.State, record.Ended = ledger.Done, time.Now()
		record.Result, record.Problem = ended.result, ended.problem
		if failed != nil {
			record.State, record.Problem = ledger.Interrupted, failed.Error()
		}
		return nil
	})
	record, got := r.Records.Get(ctx, id)
	return record, errors.Join(failed, err, got)
}

// Recover ends the runs that were going on when an earlier daemon died, and
// deletes their guests. Call it before the first Run.
func (r *Runner) Recover(ctx context.Context) error {
	records, err := r.Records.All(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, record := range records {
		if record.Engine != r.Name || record.State != ledger.Running && record.State != ledger.Waiting && record.State != ledger.Stopped {
			continue
		}
		if err := r.Engine.Delete(ctx, record.Guest); err != nil {
			errs = append(errs, fmt.Errorf("delete the guest of run %s: %w", record.ID, err))
			continue
		}
		_, err := r.finish(ctx, record.ID, ending{}, errDied)
		if err = errors.Join(err); !errors.Is(err, errDied) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

var errDied = errors.New("the daemon ended during the run")
