package daemon_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vinhyard/bulkhead/internal/cli"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/workspace/workspacetest"
)

// left lists the guests that are still there.
func (s *site) left() []string {
	s.t.Helper()
	found, err := os.ReadDir(filepath.Join(s.state, "engine"))
	if err != nil {
		s.t.Fatal(err)
	}
	var names []string
	for _, entry := range found {
		names = append(names, entry.Name())
	}
	return names
}

// kept checks that a run is stopped and that its guest is the only one left, for
// 24 hours.
func (s *site) kept(id string) ledger.Run {
	s.t.Helper()
	run := s.record(id)
	if run.State != ledger.Stopped || !slices.Equal(s.left(), []string{run.Guest}) {
		s.t.Fatalf("run %s is %s (%s), and the guests left are %v", id, run.State, run.Problem, s.left())
	}
	if stays := time.Until(run.Kept); stays < 24*time.Hour-time.Minute || stays > 24*time.Hour {
		s.t.Errorf("the guest stays for %s", stays)
	}
	return run
}

func (s *site) record(id string) ledger.Run {
	s.t.Helper()
	for _, run := range s.records() {
		if run.ID == id {
			return run
		}
	}
	s.t.Fatalf("there is no run %s", id)
	return ledger.Run{}
}

// must runs a command that has to succeed.
func (s *site) must(command string, args ...string) string {
	s.t.Helper()
	status, said := s.bulkhead(s.t.Context(), command, args...)
	if status != 0 {
		s.t.Fatalf("bulkhead %s %q: status %d: %s", command, args, status, said)
	}
	return said
}

// refused runs a command that has to fail and to say why.
func (s *site) refused(says, command string, args ...string) {
	s.t.Helper()
	if status, said := s.bulkhead(s.t.Context(), command, args...); status != 1 || !strings.Contains(said, says) {
		s.t.Errorf("bulkhead %s %q: status %d, printed %q; want status 1 and %q", command, args, status, said, says)
	}
}

var named = regexp.MustCompile(`(?m)^run (\w+)$`)

// name finds the ID that a run printed when it began.
func (s *site) name(said string) string {
	s.t.Helper()
	found := named.FindStringSubmatch(said)
	if found == nil {
		s.t.Fatalf("no run began: %s", said)
	}
	return found[1]
}

// Goal: "a run stopped at its limit or by the owner keeps its guest, shut down, for
// 24 hours, and continues in it when the owner raises the limit", "with its
// transcript and bills no finished step twice".
func TestAStoppedRunGoesOnInItsGuest(t *testing.T) {
	for _, c := range []struct {
		name  string
		limit []string
		// refused is true if the guest takes a step over the limit, and waits if its
		// job then ends only when it is stopped from the outside.
		refused, waits bool
		says           string
		raise          []string
		refuse         string // what resume says without raise; empty if none is needed
	}{
		{"steps", []string{"-steps", "1"}, true, false, "this run reached its limit of 1 steps", []string{"-steps", "2"}, "raise the limit with -steps"},
		// A guest that takes no notice of the refusal may still work only as long as
		// the run may.
		{"steps, by a guest that goes on", []string{"-steps", "1", "-minutes", "0.05"}, true, true, "this run reached its limit of 1 steps",
			[]string{"-steps", "2", "-minutes", "5"}, "raise the limit with -steps"},
		// The longest reply to the first step costs $0.02. The second step asks for
		// more, and the gateway cuts no reply below 4,096 tokens, or $0.08.
		{"dollars", []string{"-dollars", "0.05"}, true, false, "this run reached its limit of $0.05", []string{"-dollars", "2"}, "raise the limit with -dollars"},
		{"minutes", []string{"-minutes", "0.02"}, false, true, "this run reached its limit of 1.2s", []string{"-minutes", "5"}, "raise the limit with -minutes"},
		{"kill", nil, false, true, "its owner stopped this run", nil, ""},
		{"an interrupt", nil, false, true, "its owner stopped this run", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSite(t)
			var sessions []string
			working := make(chan struct{})
			s.work = func(ctx context.Context, a agent) int {
				sessions = append(sessions, a.session)
				if len(sessions) == 1 {
					workspacetest.Write(t, a.folder, "half.txt", "half\n", 0o644)
					if status := a.asks(t); status != http.StatusOK {
						t.Errorf("the first step got status %d", status)
					}
					close(working)
					if c.refused {
						if status := a.asksFor(t, 32000); status != http.StatusTooManyRequests {
							t.Errorf("a step over the limit got status %d", status)
						}
					}
					if c.waits {
						<-ctx.Done()
					}
					return 1
				}
				if half, err := os.ReadFile(filepath.Join(a.folder, "half.txt")); string(half) != "half\n" {
					t.Errorf("the guest's file holds %q, error %v", half, err)
				}
				workspacetest.Write(t, a.folder, "rest.txt", "rest\n", 0o644)
				if status := a.asks(t); status != http.StatusOK {
					t.Errorf("a step after the stop got status %d", status)
				}
				return a.ends("Proof needed: none")
			}
			s.start()
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			ended := make(chan string, 1)
			go func() {
				status, said := s.bulkhead(ctx, "run", append(c.limit, s.project, "Fix it")...)
				ended <- fmt.Sprintf("status %d: %s", status, said)
			}()
			<-working
			id := s.records()[0].ID
			switch c.name {
			case "kill":
				if said := s.must("kill", id); !strings.Contains(said, "it can go on with: bulkhead resume "+id) {
					t.Errorf("kill printed %q", said)
				}
			case "an interrupt":
				interrupt()
			}
			said := <-ended
			if !strings.HasPrefix(said, "status 1: ") || c.name != "an interrupt" && !strings.Contains(said, c.says) {
				t.Errorf("the run ended with %s", said)
			}
			// After an interrupt the command is gone before the daemon is done.
			for end := time.Now().Add(20 * time.Second); s.record(id).Kept.IsZero() && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
			}
			before := s.kept(id)
			if before.Problem != c.says || before.Spent.Steps != 1 {
				t.Errorf("the run stopped after %d steps: %s", before.Spent.Steps, before.Problem)
			}
			if said := s.must("review", id); !strings.Contains(said, c.says) || !strings.Contains(said, "+half") {
				t.Errorf("review printed %q", said)
			}
			s.refused("only a run that is done can land", "land", id)

			if c.refuse != "" {
				s.refused(c.refuse, "resume", id)
				if after := s.kept(id); after.Limits != before.Limits {
					t.Errorf("a refused resume changed the limits to %+v", after.Limits)
				}
			}
			s.must("resume", append(c.raise, id)...)
			if len(sessions) != 2 || sessions[0] != sessions[1] {
				t.Errorf("the conversations were %q", sessions)
			}
			after := s.over(ledger.Done)
			if after.Problem != "" || after.Spent.Steps != 2 || after.Spent.Cost != 2*before.Spent.Cost || after.Spent.Time <= before.Spent.Time {
				t.Errorf("the run ended with the problem %q; it had used %+v, and then %+v", after.Problem, before.Spent, after.Spent)
			}
			s.must("land", id)
			if files := workspacetest.Git(t, s.project, "ls-tree", "--name-only", "bulkhead/"+id); files != "half.txt\nmain.go\nrest.txt" {
				t.Errorf("the branch holds %q", files)
			}
		})
	}
}

// Goal: a run may "widen only through host approval", and what is approved is for
// that run. So a run that goes on has what it had, and one that repairs it nothing.
func TestAResumedRunReachesWhatItDid(t *testing.T) {
	s := newSite(t)
	s.allowlist("docs.example.com\n")
	read, send, added := web{"GET", "docs.example.com", "/", false}, web{"POST", "issues.example.org", "/new", true}, web{"GET", "new.example.com", "/", false}
	expect := func(when string, a agent, reads, sends, adds bool) {
		t.Helper()
		if r, w, n := read.sent(a), send.sent(a), added.sent(a); r != reads || w != sends || n != adds {
			t.Errorf("%s: it reads %t, sends %t and reads the new site %t; want %t, %t and %t", when, r, w, n, reads, sends, adds)
		}
	}
	stops := func(a agent) int {
		a.asks(t)
		a.asks(t)
		return 1
	}
	s.work = func(_ context.Context, a agent) int {
		expect("at first", a, true, true, false)
		return stops(a)
	}
	s.start()
	_, said := s.bulkhead(t.Context(), "run", "-profile", "attended", "-allow", "POST issues.example.org/new", "-steps", "1", s.project, "Fix it")
	id := s.name(said)
	s.kept(id)

	s.allowlist("docs.example.com\nnew.example.com\n")
	s.work = func(_ context.Context, a agent) int {
		expect("after resume", a, true, true, true)
		if status := a.narrows(t, "sealed"); status != http.StatusOK {
			t.Errorf("a guest that asks for sealed gets status %d", status)
		}
		return stops(a)
	}
	s.refused("this run reached its limit of 2 steps", "resume", "-steps", "2", id)

	s.work = func(_ context.Context, a agent) int {
		expect("after it sealed itself", a, false, false, false)
		return a.ends("Proof needed: ci")
	}
	s.must("resume", "-steps", "3", id)
	said = s.must("log", id)
	for _, want := range []string{
		"may reach: attended with POST issues.example.org/new; the run starts",
		"may reach: attended with POST issues.example.org/new; the run goes on",
		"may reach: sealed; the guest asked for it",
		"  POST issues.example.org:443/new\n",
		"  GET new.example.com:443/ refused: ",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("log does not show %q:\n%s", want, said)
		}
	}

	// A repair, of a run that ended with reach.
	s.work = func(_ context.Context, a agent) int {
		workspacetest.Write(t, a.folder, "star.txt", "brokn\n", 0o644)
		return a.ends("Proof needed: ci")
	}
	failed := s.name(s.must("run", "-profile", "fetch", s.project, "Fix it"))
	s.work = func(_ context.Context, a agent) int {
		expect("in a repair", a, false, false, false)
		return a.ends("Done.")
	}
	s.input = "FAIL"
	s.must("proof", failed, "ci", "failed")
}

// stopped makes a run that stopped at its one step, with a file in its patch.
func (s *site) stopped() (id string) {
	s.t.Helper()
	s.work = func(_ context.Context, a agent) int {
		workspacetest.Write(s.t, a.folder, "half.txt", "half\n", 0o644)
		a.asks(s.t)
		a.asks(s.t)
		return 1
	}
	_, said := s.bulkhead(s.t.Context(), "run", "-steps", "1", s.project, "Fix it")
	return s.name(said)
}

// Goal: the guest stays "for 24 hours", and no longer. The owner can end it
// earlier. What the run did until then can still land.
func TestAKeptGuestGoes(t *testing.T) {
	for _, how := range []string{"after its time", "by the owner"} {
		t.Run(how, func(t *testing.T) {
			s := newSite(t)
			if how == "after its time" {
				s.keep = 50 * time.Millisecond
			}
			s.start()
			id := s.stopped()
			if how == "by the owner" {
				s.kept(id)
				if said := s.must("kill", id); !strings.Contains(said, "its guest is gone") {
					t.Errorf("kill printed %q", said)
				}
			}
			for end := time.Now().Add(20 * time.Second); s.record(id).State == ledger.Stopped && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
			}
			s.over(ledger.Done)
			s.refused("only a run that is stopped can go on", "resume", "-steps", "5", id)
			s.refused("there is nothing to stop", "kill", id)
			s.must("proof", id, "ci", "passed")
			s.must("land", id)
		})
	}
}

// Goal: a stopped run "keeps its guest". One that could not start again has lost
// nothing.
func TestARunThatCannotGoOnStaysStopped(t *testing.T) {
	s := newSite(t)
	s.start()
	id := s.stopped()
	before := s.kept(id)
	s.wall = "no gateway"
	s.work = func(context.Context, agent) int {
		t.Error("Claude Code was started behind a broken wall")
		return 1
	}
	s.refused("is stopped as before", "resume", "-steps", "5", id)
	if after := s.kept(id); !after.Kept.Equal(before.Kept) || after.Limits != before.Limits || after.Problem != before.Problem {
		t.Errorf("the record was %+v and is %+v", before, after)
	}
	s.wall = ""
	s.work = func(_ context.Context, a agent) int { return a.ends("Done.") }
	s.must("resume", "-steps", "5", id)
	s.over(ledger.Done)
}

// Bug: once Claude Code had ended, a guest whose Git never returned held the only
// place for a guest, and no kill or interrupt could end it.
func TestAPatchThatNeverComesEndsNoRunLate(t *testing.T) {
	s := newSite(t)
	s.taking = 2 * time.Second
	var asked atomic.Int32
	s.git = func(ctx context.Context, _ *standin.Guest, _ engine.Command) int {
		asked.Add(1)
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second): // so that the bug fails this test alone
		}
		return 1
	}
	s.start()
	id := s.stopped()
	if run := s.kept(id); run.Problem != "this run reached its limit of 1 steps; there is no patch: it took over 2s to take out" || len(run.Proof) > 0 {
		t.Errorf("the run stopped with the problem %q and needs %v", run.Problem, run.Proof)
	}
	// One that ended by itself has no use for its guest.
	s.work = func(_ context.Context, a agent) int { return a.ends("Done.") }
	s.refused("there is no patch: it took over 2s to take out", "resume", "-steps", "5", id)
	s.over(ledger.Done)
	if asked.Load() != 2 {
		t.Errorf("the guest's Git was asked %d times, want 2", asked.Load())
	}
}

// Bug: kill said that the guest was gone, or could go on, when it could not be put
// away.
func TestKillTellsOfAGuestThatStays(t *testing.T) {
	for _, c := range []struct {
		name  string
		steps string
	}{{"killed at work", "9"}, {"at its limit", "1"}} {
		t.Run(c.name, func(t *testing.T) {
			s := newSite(t)
			s.stuck.Store(true)
			working := make(chan struct{})
			s.work = func(ctx context.Context, a agent) int {
				a.asks(t)
				if c.steps == "1" {
					a.asks(t)
				}
				close(working)
				if c.steps != "1" {
					<-ctx.Done()
				}
				return 1
			}
			s.start()
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				s.bulkhead(t.Context(), "run", "-steps", c.steps, s.project, "Fix it")
			}()
			<-working
			id := s.records()[0].ID
			stays := "the guest of run " + id + " is still there"
			s.refused(stays, "kill", id)
			<-ended
			s.refused(stays, "kill", id)
			if c.steps == "1" {
				s.refused(stays, "resume", "-steps", "9", id)
			}
			s.stop()
			s.stuck.Store(false)
			s.start()
			s.over(ledger.Interrupted)
		})
	}
}

// TestVictim is no test: it is the daemon that TestAKilledDaemon kills.
func TestVictim(t *testing.T) {
	state, project := os.Getenv("BULKHEAD_VICTIM_STATE"), os.Getenv("BULKHEAD_VICTIM_PROJECT")
	if state == "" {
		t.Skip("started by TestAKilledDaemon")
	}
	s := &site{t: t, project: project, state: state, git: workspacetest.GuestGit, work: func(ctx context.Context, a agent) int {
		a.asks(t)
		if a.goal == "Stop" {
			a.asks(t)
			return 1
		}
		a.says("I am at work.")
		<-ctx.Done()
		return 1
	}}
	s.start()
	os.WriteFile(filepath.Join(state, "victim-ready"), nil, 0o600)
	io.Copy(io.Discard, os.Stdin) // until it is killed
}

// Goal: "kill -9 on the daemon mid-run leaves a verifiable log, marks the run
// interrupted and leaves no guest". A run that had stopped before is not mid-run,
// and keeps its guest.
func TestAKilledDaemon(t *testing.T) {
	s := newSite(t)
	victim := exec.Command(os.Args[0], "-test.run=^TestVictim$")
	victim.Env = append(os.Environ(), "BULKHEAD_VICTIM_STATE="+s.state, "BULKHEAD_VICTIM_PROJECT="+s.project)
	hold, err := victim.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	if err := victim.Start(); err != nil {
		t.Fatal(err)
	}
	defer victim.Process.Kill()
	wait := func(what string, there func() bool) {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); !there(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("the victim never %s", what)
			}
		}
	}
	wait("started", func() bool { _, err := os.Stat(filepath.Join(s.state, "victim-ready")); return err == nil })

	_, said := s.bulkhead(t.Context(), "run", "-steps", "1", s.project, "Stop")
	stopped := s.name(said)
	ended := make(chan string, 1)
	go func() {
		status, said := s.bulkhead(t.Context(), "run", s.project, "Work")
		ended <- fmt.Sprintf("status %d: %s", status, said)
	}()
	var working ledger.Run
	wait("worked", func() bool {
		for _, run := range s.records() {
			if run.ID != stopped {
				working = run
			}
		}
		return working.ID != "" && strings.Contains(s.must("log", working.ID), "I am at work.")
	})
	if err := victim.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	victim.Wait()
	said = <-ended
	if !strings.HasPrefix(said, "status 1: ") || !strings.Contains(said, "the daemon ended during the run") {
		t.Errorf("the command ended with %s", said)
	}
	if said := s.must("ps"); !strings.Contains(said, "cut off") || !strings.Contains(said, "no daemon runs") {
		t.Errorf("without a daemon, ps printed:\n%s", said)
	}
	if len(s.left()) != 2 {
		t.Errorf("the killed daemon left the guests %v, want both", s.left())
	}

	s.work = func(_ context.Context, a agent) int { return a.ends("Done.") }
	s.start()
	s.kept(stopped)
	if run := s.record(working.ID); run.State != ledger.Interrupted || run.Spent.Steps != 1 {
		t.Errorf("the run is %s after %d steps", run.State, run.Spent.Steps)
	}
	s.refused("is interrupted, and only a run that is stopped can go on", "resume", working.ID)
	if said := s.must("verify-log"); !strings.Contains(said, "unbroken") {
		t.Errorf("verify-log printed %q", said)
	}
	if said := s.must("log", working.ID); !strings.Contains(said, "step 1: asks claude-opus-5-6") || !strings.Contains(said, "I am at work.") {
		t.Errorf("log printed:\n%s", said)
	}
	s.must("resume", "-steps", "3", stopped)
	if left := s.left(); len(left) > 0 {
		t.Errorf("guests left: %v", left)
	}
}

// Goal: "each patch says what proof it still needs (CI, Studio, a real Mac)", and
// "a run is not landed until its stated proof passes".
func TestAPatchLandsWithItsProof(t *testing.T) {
	for _, c := range []struct{ name, asked, result, needs string }{
		{"stated", "", "I fixed the star.\n\n**Proof needed:** Studio, CI", "ci studio"},
		{"none", "", "Proof needed: none", ""},
		{"nothing said", "", "I fixed the star.", "ci"},
		{"something else said", "", "Proof needed: a look from you", "ci"},
		{"only the last counts", "", "Proof needed: studio\nI built it after all.\nProof needed: mac", "mac"},
		{"asked by the owner", "studio", "Proof needed: none", "studio"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSite(t)
			s.work = func(_ context.Context, a agent) int {
				workspacetest.Write(t, a.folder, "star.txt", "fixed\n", 0o644)
				return a.ends(c.result)
			}
			s.start()
			id := s.name(s.must("run", "-proof", c.asked, s.project, "Fix the star"))
			var kinds []string
			for _, proof := range s.record(id).Proof {
				kinds = append(kinds, string(proof.Kind))
			}
			if got := strings.Join(kinds, " "); got != c.needs {
				t.Fatalf("the patch needs %q, want %q", got, c.needs)
			}
			for _, kind := range kinds {
				s.refused("still needs its "+kind+" proof", "land", id)
				if said := s.must("review", id); !strings.Contains(said, "needs proof: "+kind) {
					t.Errorf("review does not say that %s is missing:\n%s", kind, said)
				}
				s.must("proof", id, kind, "passed")
			}
			s.must("proof", id)
			s.must("land", id)
			// What was checked is what landed.
			if checked, landed := workspacetest.Git(t, s.project, "rev-parse", "bulkhead-proof/"+id), workspacetest.Git(t, s.project, "rev-parse", "bulkhead/"+id); checked != landed {
				t.Errorf("commit %s was offered for the checks, and %s landed", checked, landed)
			}
		})
	}
}

// interrupts is a terminal at which somebody interrupts the command once it waits.
type interrupts struct {
	io.Reader
	interrupt func()
}

func (i interrupts) Read(p []byte) (int, error) {
	i.interrupt()
	return i.Reader.Read(p)
}

// Goal: "Failed CI goes into a new guest run". A failed check in Studio does not:
// whoever made it looks into it.
func TestAFailedCIStartsARunThatFixesIt(t *testing.T) {
	s := newSite(t)
	s.work = func(_ context.Context, a agent) int {
		workspacetest.Write(t, a.folder, "star.txt", "brokn\n", 0o644)
		return a.ends("Proof needed: ci, studio")
	}
	s.start()
	first := s.name(s.must("run", s.project, "Fix the star over the shop"))

	s.must("proof", first, "studio", "failed")
	if len(s.records()) != 1 {
		t.Error("a failed check in Studio started a run")
	}
	s.refused("the output of the failed check is missing", "proof", first, "ci", "failed")

	// Bug: without redirected input the command waited, and no interrupt ended it.
	silent, typing := io.Pipe()
	time.AfterFunc(10*time.Second, func() { typing.Close() }) // so that the bug fails this test alone
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	terminal := interrupts{silent, interrupt}
	var said bytes.Buffer
	if status := cli.Run(ctx, []string{"proof", "-state", s.state, first, "ci", "failed"}, nil, "", terminal, &said, &said); status != 1 || !strings.Contains(said.String(), "context canceled") {
		t.Errorf("an interrupted proof ended with status %d and printed %q", status, said.String())
	}

	var goals []string
	s.work = func(_ context.Context, a agent) int {
		goals = append(goals, a.goal)
		if star, err := os.ReadFile(filepath.Join(a.folder, "star.txt")); string(star) != "brokn\n" {
			t.Errorf("the new guest's file holds %q, error %v", star, err)
		}
		if len(goals) == 2 {
			workspacetest.Write(t, a.folder, "star.txt", "fixed\n", 0o644)
		} else {
			workspacetest.Write(t, a.folder, "tried.txt", "tried\n", 0o644)
		}
		return a.ends("Proof needed: none")
	}
	s.input = strings.Repeat("ok\n", 50_000) + "\x1b[31mFAIL\x1b[0m star.spec: expected fixed, got brokn\n"
	second := s.name(s.must("proof", first, "ci", "failed"))
	s.refused("run "+second+" works on that", "land", first)
	third := s.name(s.must("proof", second, "ci", "failed"))
	for _, goal := range goals {
		if !strings.Contains(goal, "\nFix the star over the shop\n") || !strings.HasSuffix(goal, "ok\nFAIL star.spec: expected fixed, got brokn") || len(goal) > 40_000 {
			t.Errorf("Claude Code got a goal of %d bytes that begins and ends with\n%.600s\n...\n%s", len(goal), goal, goal[max(0, len(goal)-100):])
		}
	}
	// It holds the first patch too, so it needs what that one needed.
	for _, kind := range []string{"ci", "studio"} {
		s.refused("still needs its "+kind+" proof", "land", third)
		s.must("proof", third, kind, "passed")
	}
	s.must("land", third)
	branch := "bulkhead/" + third
	if star, tried := workspacetest.Git(t, s.project, "show", branch+":star.txt"), workspacetest.Git(t, s.project, "show", branch+":tried.txt"); star != "fixed" || tried != "tried" {
		t.Errorf("the branch holds %q and %q", star, tried)
	}
	if commits := workspacetest.Git(t, s.project, "log", "--format=%s", branch); !strings.HasPrefix(commits, "Fix the failed CI of run "+second+": Fix the star over the shop\n") {
		t.Errorf("the branch has the commits\n%s", commits)
	}
}

// Goal: "a run table with states" and the commands ps, log and top. What a guest
// says must not reach the terminal as it is.
func TestTheOwnerSeesWhatGoesOn(t *testing.T) {
	s := newSite(t)
	s.start()
	stopped := s.stopped()
	working := make(chan struct{})
	s.work = func(ctx context.Context, a agent) int {
		a.says("I will \x1b[2J look around.")
		a.asks(t)
		close(working)
		<-ctx.Done()
		return 1
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		s.bulkhead(t.Context(), "run", s.project, "Paint the\tshop\nin red")
	}()
	<-working
	var id string
	for _, run := range s.records() {
		if run.ID != stopped {
			id = run.ID
		}
	}
	for command, wants := range map[string][]string{
		"ps": {id + `  running  about \$0\.00 of \$2\.00  1 of 200  .* of 1h0m0s  Paint the shop `,
			stopped + `  stopped  about \$0\.00 of \$2\.00  1 of 1 .* this run reached its limit of 1 steps; can go on until `},
		"top": {`all runs today: \$0\.0\d of \$20\.00`, id + `  running`, stopped + `  stopped`, `I will <U\+001B>\[2J look around\.`},
	} {
		said := s.must(command)
		for _, want := range wants {
			if !regexp.MustCompile(want).MatchString(said) {
				t.Errorf("%s does not show %s:\n%s", command, want, said)
			}
		}
	}
	s.must("kill", id)
	<-ended
	said := s.must("log", id)
	order := regexp.MustCompile(`(?s)run ` + id + ` is stopped; 1 steps.*starting a guest.*I will <U\+001B>\[2J look around\..*step 1: asks claude-opus-5-6.*step 1: \$0\.\d+ for \d+ tokens in, 0 of them cached, and 60 out.*its owner stopped this run`)
	if !order.MatchString(said) {
		t.Errorf("log printed:\n%s", said)
	}
	if strings.Contains(said, "limit of 1 steps") {
		t.Errorf("log shows another run's lines:\n%s", said)
	}
}
