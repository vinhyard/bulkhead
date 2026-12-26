package run

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
	"github.com/vinhyard/bulkhead/internal/tools"
	"github.com/vinhyard/bulkhead/internal/workspace"
)

//go:embed launch.sh
var launch string

// job is one run on its way.
type job struct {
	*Runner
	record  ledger.Run
	project *workspace.Project
	needed  []tools.Tool
	image   string
	token   string // the run's own, for the gateway; empty until Claude Code starts
	say     func(string)
	// daemon ends when the daemon does, which interrupts the run.
	daemon context.Context
	going  *going
	cancel context.CancelCauseFunc // ends the run's own context
	// started is true once Claude Code may have changed something in the guest.
	started bool

	rules   policy.Rules   // guarded by Runner.changing, as the next three are
	list    []string       // the allowlist as it was when the owner set the rules
	limits  engine.Network // what the rules stand for
	denied  []string       // what the owner refused this run
	traffic int            // guarded by Runner.mu, as the next is
	enough  func(error)

	calls calls
}

// do gets a running guest from ready and has Claude Code work in it. The caller
// puts the guest away. It fails with errOwner if the owner stopped the run before
// Claude Code started; after that, a stop is an ending.
func (j *job) do(ctx context.Context, ready func(context.Context) error) (ending, error) {
	if j.Engine.HasInterface() {
		go j.watchForwarding(ctx, j.cancel)
	}
	for _, q := range j.Tools.Changed() {
		j.say(q.Headline() + "; see: bulkhead asks")
	}
	err := ready(ctx)
	var ended ending
	if err == nil {
		ended, err = j.finishGoal(ctx)
	}
	switch {
	case err == nil:
	case j.daemon.Err() != nil:
		err = errDied
	case ctx.Err() != nil:
		err = context.Cause(ctx)
	}
	return ended, err
}

// prepare makes the guest, with the project and its tools in it.
func (j *job) prepare(ctx context.Context) error {
	guest := j.record.Guest
	j.say("starting a guest")
	_, limits := j.allowed()
	err := j.Engine.Create(ctx, engine.Spec{Name: guest, Image: j.image, Main: []string{"sleep", "infinity"},
		CPUs: cpus, MemoryMiB: memoryMiB, Network: limits})
	if err != nil {
		return err
	}
	if err := checkWall(ctx, j.Engine, guest, j.Port); err != nil {
		return err
	}
	j.say("the guest reaches the model and " + reach(limits) + "; copying the project in")
	if _, err := j.project.CopyIn(ctx, j.Engine, guest, projectFolder, j.record.Commit); err != nil {
		return err
	}
	return tools.Install(ctx, j.Engine, guest, j.needed, j.cache(), toolsFolder)
}

// wake starts the guest of a stopped run again.
func (j *job) wake(ctx context.Context) error {
	guest := j.record.Guest
	j.say("starting the run's guest again")
	// Before it runs: this daemon's gateway may be on another port, and the Mac on
	// another network. The owner must not change the limits in between.
	j.changing.Lock()
	err := j.Engine.SetNetwork(ctx, guest, j.limits)
	j.changing.Unlock()
	if err != nil {
		return err
	}
	if err := j.Engine.Start(ctx, guest); err != nil {
		return err
	}
	return checkWall(ctx, j.Engine, guest, j.Port)
}

// finishGoal has Claude Code work, and brings the patch out.
func (j *job) finishGoal(ctx context.Context) (ending, error) {
	j.say("Claude Code is working")
	ended, err := j.work(ctx)
	if err != nil {
		return ending{}, err
	}
	if ended.stop != "" {
		j.say(ended.problem)
	}
	j.say("checking the patch")
	// The guest's Git may never return, and the owner's stop no longer counts here.
	taking, end := context.WithTimeout(ctx, j.Taking)
	defer end()
	// What the guest left running, or a filter its Git starts, can go on making
	// requests.
	taking, enough := context.WithCancelCause(taking)
	defer enough(nil)
	j.onTraffic(enough)
	size, err := workspace.Collect(taking, j.Engine, j.State, j.record, projectFolder, j.secrets()...)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, engine.ErrNotRunning) {
			return ending{}, err
		}
		// The rest can hold the guest's words, and so stands below in marked lines.
		why := "\n" + broker.Quote(first(j.clean(err.Error()), shown))
		if context.Cause(taking) == errTraffic {
			why = fmt.Sprintf(" the guest went on after %d web requests and refused connections", maxTraffic)
		} else if taking.Err() != nil {
			why = fmt.Sprintf(" it took over %s to take out", j.Taking)
		}
		ended.proof = nil
		ended.problem = strings.TrimPrefix(ended.problem+"; there is no patch:"+why, "; ")
		return ended, nil
	}
	j.say(patchIs(size))
	return ended, nil
}

// secrets are what the guest holds and nobody may see.
func (j *job) secrets() []string {
	var held []string
	for _, secret := range []string{j.token, j.PlanToken} {
		if secret != "" {
			held = append(held, secret)
		}
	}
	return held
}

// clean makes text from the guest safe to keep and to show. Cut text only
// afterwards: it does not know half a secret.
func (j *job) clean(text string) string {
	for _, secret := range j.secrets() {
		text = strings.ReplaceAll(text, secret, "[removed]")
	}
	return workspace.Printable([]byte(text))
}

// work runs Claude Code until it ends or is stopped. The guest runs afterwards.
func (j *job) work(ctx context.Context) (ending, error) {
	id, guest := j.record.ID, j.record.Guest
	token, err := j.Gateway.Add(ctx, id, gateway.Allow{})
	if err != nil {
		return ending{}, err
	}
	j.token = token
	variable, login := "CLAUDE_CODE_OAUTH_TOKEN", j.PlanToken
	if login == "" {
		// Claude Code wants a key, so it gets the run's token. The gateway puts
		// the real one in its place.
		variable, login = "ANTHROPIC_API_KEY", j.token
	}
	rules, limits := j.allowed()
	args := []string{"/bin/sh", "-c", launch, "launch.sh", projectFolder, toolsFolder,
		fmt.Sprintf("http://%s:%d", j.Engine.HostName(), j.Port), j.record.Model, variable, session(id), reach(limits) + "." + giveUp(rules)}
	goal := j.record.Goal
	if j.record.Details != "" {
		goal += "\n\n" + j.record.Details
	}
	news := &reader{clean: j.clean, say: j.say}
	var said tail
	working, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	if !j.going.now(stop) {
		j.Gateway.End(id)
		return ending{}, errOwner
	}
	j.started = true
	j.onTraffic(stop)
	go j.limitTime(working, stop)
	endCalls := j.takeCalls(working)
	status, err := j.Engine.Exec(working, guest, engine.Command{Args: args,
		Stdin: strings.NewReader(login + "\n" + j.token + "\n" + goal), Stdout: news, Stderr: &said})
	j.going.now(nil)
	endCalls()
	limit, why := j.Gateway.End(id)
	ended := j.resultOf(news.last)
	if err != nil {
		var by cut
		// Only a stop leaves the guest whole, and only if nothing else came first.
		// A call that was broken off may have stopped it before the command could.
		stopped := errors.Is(err, working.Err()) || j.calls.cutOff && errors.Is(err, engine.ErrNotRunning)
		if j.daemon.Err() != nil || ctx.Err() != nil || !errors.As(context.Cause(working), &by) || !stopped {
			return ending{}, err
		}
		ended.stop, ended.problem = by.stop, by.why
	}
	if err != nil || j.calls.cutOff {
		// The guest was stopped with what it did, and its patch is still in it.
		if err := j.Engine.Start(ctx, guest); err != nil {
			return ending{}, err
		}
	}
	switch {
	case limit != "":
		ended.stop, ended.problem = limit, why
	case ended.stop != "":
	case news.last.Type == "":
		ended.problem = fmt.Sprintf("Claude Code ended with status %d and no result:\n%s", status, broker.Quote(last(j.clean(string(said)), shown)))
	case status != 0 || news.last.IsError:
		ended.problem = fmt.Sprintf("Claude Code failed with status %d", status)
	}
	return ended, nil
}

// limitTime stops a run once its time is used up, also one that the gateway refuses
// already. The gateway stops a run only when a request comes, and a command that never
// ends makes none. The time a guest waits for the owner does not count.
func (j *job) limitTime(ctx context.Context, stop context.CancelCauseFunc) {
	for {
		left := j.record.Limits.Time - j.Gateway.Worked(j.record.ID)
		if left <= 0 {
			stop(cut{ledger.AtTime, fmt.Sprintf("this run reached its limit of %s", j.record.Limits.Time)})
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(left, 100*time.Millisecond)):
		}
	}
}

// maxResult is how many bytes of a result are kept.
const maxResult = 64 << 10

// resultOf is what the guest handed in, or else what Claude Code said last.
func (j *job) resultOf(last message) ending {
	if h := j.calls.handed; h != nil {
		return ending{result: h.summary, proof: needs(j.record.Require, h.proof)}
	}
	result := j.clean(last.Result)
	return ending{result: first(result, maxResult), proof: needs(j.record.Require, says(result))}
}

// session is the ID of a run's conversation with Claude Code, which takes only a
// UUID. It follows from the run's own, so a resumed run finds its transcript.
func session(run string) string {
	b := sha256.Sum256([]byte("bulkhead run " + run))
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80 // the marks of a random UUID
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

var stated = regexp.MustCompile(`(?im)^[\s*_>#-]*proof needed[\s*_]*:(.*)$`)

// says is the proof that Claude Code said last a patch needs. If it did not say,
// that is the project's own checks.
func says(result string) []ledger.ProofKind {
	found := stated.FindAllStringSubmatch(result, -1)
	if found == nil {
		return []ledger.ProofKind{ledger.CI}
	}
	var kinds []ledger.ProofKind
	none := false
	for _, word := range strings.FieldsFunc(strings.ToLower(found[len(found)-1][1]), func(r rune) bool { return !unicode.IsLetter(r) }) {
		if kind := ledger.ProofKind(word); slices.Contains(ledger.ProofKinds, kind) {
			kinds = append(kinds, kind)
		}
		none = none || word == "none"
	}
	if kinds == nil && !none {
		return []ledger.ProofKind{ledger.CI}
	}
	return kinds
}

// needs is the proof a patch needs: what the owner asked for and what the guest said.
func needs(asked, said []ledger.ProofKind) []ledger.Proof {
	needed := []ledger.Proof{}
	for _, kind := range ledger.ProofKinds {
		if slices.Contains(asked, kind) || slices.Contains(said, kind) {
			needed = append(needed, ledger.Proof{Kind: kind})
		}
	}
	return needed
}

// message is one line of Claude Code's output, as far as Bulkhead reads it.
type message struct {
	Type    string
	Result  string
	IsError bool `json:"is_error"`
	Message struct {
		Content []struct {
			Type, Text, Name string
			Input            struct {
				Command  string
				FilePath string `json:"file_path"`
			}
		}
	}
}

// reader turns Claude Code's output into news for the owner, line by line. The
// guest writes it, so nothing in it is trusted.
type reader struct {
	clean func(string) string
	say   func(string)
	last  message // the final result
	line  []byte
	skip  bool // the rest of this line is thrown away
}

// maxLine is more than Claude Code writes on a line. A guest that never ends a
// line must not fill the Mac's memory.
const maxLine = 16 << 20

func (r *reader) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, ended := bytes.Cut(p, []byte("\n"))
		p = rest
		if len(r.line)+len(part) > maxLine {
			r.line, r.skip = nil, true
		}
		if !r.skip {
			r.line = append(r.line, part...)
		}
		if ended {
			r.read(r.line)
			r.line, r.skip = r.line[:0], false
		}
	}
	return n, nil
}

func (r *reader) read(line []byte) {
	var m message
	if json.Unmarshal(line, &m) != nil {
		return
	}
	switch m.Type {
	case "result":
		r.last = m
	case "assistant":
		for _, c := range m.Message.Content {
			switch c.Type {
			case "text":
				r.tell(c.Text)
			case "tool_use":
				r.tell("> " + strings.TrimSpace(c.Name+" "+c.Input.Command+c.Input.FilePath))
			}
		}
	}
}

// tell passes on the first line of what Claude Code said, marked as the guest's.
func (r *reader) tell(text string) {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if line != "" {
		r.say(broker.Quote(first(r.clean(line), 300)))
	}
}

// shown is how much of a complaint from the guest the owner sees.
const shown = 2000

// tail keeps the last bytes written to it: far more than is shown, so that a
// secret cut in half at their start is never shown.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	all := append(*t, p...)
	*t = append(tail(nil), all[max(0, len(all)-64<<10):]...)
	return len(p), nil
}

// first and last cut text without leaving half a character.
func first(text string, most int) string {
	return strings.ToValidUTF8(text[:min(len(text), most)], "")
}

func last(text string, most int) string {
	return strings.ToValidUTF8(text[max(0, len(text)-most):], "")
}

// errForwarding says why no guest with a network interface may run.
var errForwarding = errors.New("the Mac forwards traffic between its networks (sysctl net.inet.ip.forwarding or net.inet6.ip6.forwarding is 1), so a guest could get around its limits; internet sharing and some VPN programs turn this on")

// mayStart refuses a run whose guest could get out through the Mac.
func (r *Runner) mayStart() error {
	if !r.Engine.HasInterface() {
		return nil
	}
	on, err := r.Forwarding()
	if err == nil && on {
		err = errForwarding
	}
	return err
}

// watchForwarding ends the run, and with it the only guest, once the Mac
// forwards traffic or nobody can tell whether it does.
func (j *job) watchForwarding(ctx context.Context, cancel context.CancelCauseFunc) {
	for {
		if err := j.mayStart(); err != nil {
			cancel(err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
