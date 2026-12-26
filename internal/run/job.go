package run

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/ledger"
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
	model   string
	token   string // the run's own, for the gateway
	say     func(string)
}

// do makes the guest and works in it. The caller deletes the guest.
func (j *job) do(ctx context.Context) (ending, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if j.Engine.HasInterface() {
		go j.watchForwarding(ctx, cancel)
	}
	ended, err := j.steps(ctx)
	if err != nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	return ended, err
}

func (j *job) steps(ctx context.Context) (ending, error) {
	guest := j.record.Guest
	j.say("starting a guest")
	err := j.Engine.Create(ctx, engine.Spec{Name: guest, Image: j.image, Main: []string{"sleep", "infinity"},
		CPUs: cpus, MemoryMiB: memoryMiB, Network: engine.Network{GatewayPort: j.Port}})
	if err != nil {
		return ending{}, err
	}
	if err := checkWall(ctx, j.Engine, guest, j.Port); err != nil {
		return ending{}, err
	}
	j.say("the guest reaches the model and nothing else; copying the project in")
	if _, err := j.project.CopyIn(ctx, j.Engine, guest, projectFolder, j.record.Commit); err != nil {
		return ending{}, err
	}
	if err := tools.Install(ctx, j.Engine, guest, j.needed, j.cache(), toolsFolder); err != nil {
		return ending{}, err
	}
	j.say("Claude Code is working")
	ended, err := j.work(ctx)
	if err != nil {
		return ending{}, err
	}
	j.say("checking the patch")
	if err := workspace.Collect(ctx, j.Engine, j.State, j.record, projectFolder, j.secrets()...); err != nil {
		if ctx.Err() != nil || errors.Is(err, engine.ErrNotRunning) {
			return ending{}, err
		}
		ended.problem = strings.TrimPrefix(ended.problem+"; there is no patch: "+first(j.clean(err.Error()), shown), "; ")
	}
	return ended, nil
}

// secrets are what the guest holds and nobody may see.
func (j *job) secrets() []string {
	if j.PlanToken == "" {
		return []string{j.token}
	}
	return []string{j.token, j.PlanToken}
}

// clean makes text from the guest safe to keep and to show. Cut text only
// afterwards: it does not know half a secret.
func (j *job) clean(text string) string {
	for _, secret := range j.secrets() {
		text = strings.ReplaceAll(text, secret, "[removed]")
	}
	return workspace.Printable([]byte(text))
}

// work runs Claude Code until it ends.
func (j *job) work(ctx context.Context) (ending, error) {
	variable, login := "CLAUDE_CODE_OAUTH_TOKEN", j.PlanToken
	if login == "" {
		// Claude Code wants a key, so it gets the run's token. The gateway puts
		// the real one in its place.
		variable, login = "ANTHROPIC_API_KEY", j.token
	}
	args := []string{"/bin/sh", "-c", launch, "launch.sh", projectFolder, toolsFolder,
		fmt.Sprintf("http://%s:%d", j.Engine.HostName(), j.Port), j.model, variable}
	news := &reader{clean: j.clean, say: j.say}
	var said tail
	// The gateway stops a run at its minutes only when a request comes, and a
	// command that never ends makes none.
	working, end := context.WithTimeout(ctx, j.record.Limits.Time)
	defer end()
	status, err := j.Engine.Exec(working, j.record.Guest, engine.Command{Args: args,
		Stdin: strings.NewReader(login + "\n" + j.token + "\n" + j.record.Goal), Stdout: news, Stderr: &said})
	ended := ending{result: first(j.clean(news.last.Result), 64<<10)}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		ended.problem = fmt.Sprintf("it was stopped at its %s", j.record.Limits.Time)
		// The guest was stopped with the command, and its patch is still in it.
		return ended, j.Engine.Start(ctx, j.record.Guest)
	}
	if err != nil {
		return ending{}, err
	}
	record, err := j.Records.Get(ctx, j.record.ID)
	if err != nil {
		return ending{}, err
	}
	switch {
	case record.State == ledger.Stopped:
		ended.problem = "it was stopped at a limit"
	case news.last.Type == "":
		ended.problem = fmt.Sprintf("Claude Code ended with status %d and no result: %s", status, last(j.clean(string(said)), shown))
	case status != 0 || news.last.IsError:
		ended.problem = fmt.Sprintf("Claude Code failed with status %d", status)
	}
	return ended, nil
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

// tell passes on the first line of what Claude Code said.
func (r *reader) tell(text string) {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if line != "" {
		r.say(first(r.clean(line), 300))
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
