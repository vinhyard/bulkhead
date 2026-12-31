package ledger

import (
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func openTemp(t *testing.T) (*Ledger, string) {
	t.Helper()
	// The owner's Mac keeps such files in a folder with a space in its name.
	path := filepath.Join(t.TempDir(), "Application Support?.db")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, path
}

func newRun() Run {
	return Run{
		ID: "r1", Project: "game", Commit: "c17e3725df704f22488df857d09639a6ecf3c6bf", Goal: "Fix the star over the shop",
		Profile: "sealed", Engine: "stand-in", Guest: "bh-r1", State: Running,
		Created: time.Date(2026, 12, 24, 22, 26, 39, 0, time.UTC),
		Limits:  Limits{Cost: 2_000_000, Steps: 200, Time: 45 * time.Minute},
		Spent:   Spent{Cost: 820_013, Estimated: true, Steps: 31, Time: 98 * time.Second},
		Require: []ProofKind{App},
		Proof:   []Proof{{Kind: CI, Passed: true}, {Kind: App}},
	}
}

func setState(s State) func(*Run) error {
	return func(r *Run) error { r.State = s; return nil }
}

// Goal: the run record types. A record must read back whole after the daemon
// restarts.
func TestARunSurvivesReopening(t *testing.T) {
	l, path := openTemp(t)
	if err := l.Add(t.Context(), newRun()); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	got, err := again.Get(t.Context(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, newRun()) {
		t.Errorf("got  %+v\nwant %+v", got, newRun())
	}
}

// Approved plan: a crashed run is started again, never resumed, and a run is
// not landed until its stated proof passes. Goal: "a run stopped at its limit"
// goes on "when the owner raises the limit".
func TestARunCannotSkipARuleOfItsLife(t *testing.T) {
	l, _ := openTemp(t)
	if err := l.Add(t.Context(), newRun()); err != nil {
		t.Fatal(err)
	}
	crashed := newRun()
	crashed.ID = "r2"
	if err := l.Add(t.Context(), crashed); err != nil {
		t.Fatal(err)
	}
	stopped := newRun()
	stopped.ID = "r3"
	if err := l.Add(t.Context(), stopped); err != nil {
		t.Fatal(err)
	}
	passApp := func(r *Run) error { r.Proof[1].Passed = true; return nil }

	for _, step := range []struct {
		what    string
		id      string
		change  func(*Run) error
		refused bool
		after   State
	}{
		{"land while running", "r1", setState(Landed), true, Running},
		{"finish", "r1", setState(Done), false, Done},
		{"land without the app proof", "r1", setState(Landed), true, Done},
		{"pass the app proof", "r1", passApp, false, Done},
		{"land", "r1", setState(Landed), false, Landed},
		{"crash", "r2", setState(Interrupted), false, Interrupted},
		{"resume after a crash", "r2", setState(Running), true, Interrupted},
		{"reach a limit", "r3", setState(Stopped), false, Stopped},
		{"go on", "r3", setState(Running), false, Running},
		{"reach a limit again", "r3", setState(Stopped), false, Stopped},
		{"land while stopped", "r3", setState(Landed), true, Stopped},
		{"finish after a limit", "r3", setState(Done), false, Done},
	} {
		err := l.Update(t.Context(), step.id, step.change)
		if step.refused != errors.Is(err, ErrRefused) || !step.refused && err != nil {
			t.Errorf("%s: refused should be %t, got error %v", step.what, step.refused, err)
		}
		if got, err := l.Get(t.Context(), step.id); err != nil || got.State != step.after {
			t.Errorf("%s: state is %s (error %v), want %s", step.what, got.State, err, step.after)
		}
	}
}

// Asked for with the new name of the proof "studio", which is "app": a run saved
// under the old name can still be read, and lands once that proof has passed.
func TestARunSavedWithTheOldProofNameCanLand(t *testing.T) {
	l, _ := openTemp(t)
	const saved = `{"id": "r1", "state": "done", "require": ["studio"], "proof": [{"kind": "ci", "passed": true}, {"kind": "studio", "passed": false}]}`
	if _, err := l.db.ExecContext(t.Context(), `INSERT INTO runs (id, record) VALUES (?, ?)`, "r1", saved); err != nil {
		t.Fatal(err)
	}
	require, proof := []ProofKind{App}, []Proof{{Kind: CI, Passed: true}, {Kind: App}}
	got, err := l.Get(t.Context(), "r1")
	if err != nil || !reflect.DeepEqual(got.Require, require) || !reflect.DeepEqual(got.Proof, proof) {
		t.Errorf("Get: requires %v and needs %+v (error %v), want %v and %+v", got.Require, got.Proof, err, require, proof)
	}
	all, err := l.All(t.Context())
	if err != nil || len(all) != 1 || !reflect.DeepEqual(all[0], got) {
		t.Errorf("All: got %+v (error %v), want only %+v", all, err, got)
	}

	if err := l.Update(t.Context(), "r1", setState(Landed)); !errors.Is(err, ErrRefused) {
		t.Errorf("landing without the app proof: got error %v, want %v", err, ErrRefused)
	}
	pass := func(r *Run) error {
		for i := range r.Proof {
			if r.Proof[i].Kind == App {
				r.Proof[i].Passed = true
			}
		}
		return nil
	}
	if err := l.Update(t.Context(), "r1", pass); err != nil {
		t.Fatal(err)
	}
	if err := l.Update(t.Context(), "r1", setState(Landed)); err != nil {
		t.Errorf("landing with the app proof: %v", err)
	}
}

// Approved plan: a run's spending counts parallel requests together, so none of
// them may be lost.
func TestParallelUpdatesAllCount(t *testing.T) {
	l, path := openTemp(t)
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	run := newRun()
	run.Spent = Spent{}
	if err := l.Add(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for i := range 40 {
		group.Go(func() {
			from := []*Ledger{l, other}[i%2]
			if err := from.Update(t.Context(), "r1", func(r *Run) error { r.Spent.Cost += 7; return nil }); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	got, err := l.Get(t.Context(), "r1")
	if err != nil || got.Spent.Cost != 280 {
		t.Errorf("spent %d (error %v), want 280", got.Spent.Cost, err)
	}
}
