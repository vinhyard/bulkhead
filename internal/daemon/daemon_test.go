package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vinhyard/bulkhead/internal/cli"
	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/gateway/modeltest"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/workspace"
	"github.com/vinhyard/bulkhead/internal/workspace/workspacetest"
)

const (
	planToken = "sk-ant-oat01-made-up-plan-token"
	apiKey    = "sk-ant-api03-made-up-api-key"
)

// agent is Claude Code in a guest, as launch.sh starts it.
type agent struct {
	args  []string
	stdin string
	// login, token and goal are the parts of stdin.
	login, token, goal string
	// session is the conversation Claude Code is told to use.
	session string
	// folder is the project's, as seen from outside the guest.
	folder string
	guest  *standin.Guest
	port   int
	out    io.Writer
	errors io.Writer
}

// says prints a line as Claude Code does while it works.
func (a agent) says(text string) {
	line, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant",
		"content": []any{map[string]any{"type": "text", "text": text}}}})
	fmt.Fprintf(a.out, "%s\n", line)
}

// ends prints Claude Code's last line.
func (a agent) ends(result string) int {
	line, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": result})
	fmt.Fprintf(a.out, "%s\n", line)
	return 0
}

// asks sends the model one request, and returns the gateway's status.
func (a agent) asks(t *testing.T) int { return a.asksFor(t, 1000) }

// asksFor is asks with a reply of up to so many tokens, which the request must be
// able to pay for.
func (a agent) asksFor(t *testing.T, tokens int) int {
	body := fmt.Sprintf(`{"model": "claude-opus-5-6", "max_tokens": %d, "stream": true, "messages": [{"role": "user", "content": "hello"}]}`, tokens)
	q, err := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/v1/messages?beta=true", a.port), strings.NewReader(body))
	if err != nil {
		t.Error(err)
		return 0
	}
	q.Header.Set("Content-Type", "application/json")
	q.Header.Set("Anthropic-Version", "2023-06-01")
	q.Header.Set("Anthropic-Beta", "claude-code-20250219,oauth-2025-04-20")
	q.Header.Set(gateway.TokenHeader, a.token)
	if a.login == a.token {
		q.Header.Set("X-Api-Key", a.login)
	} else {
		q.Header.Set("Authorization", "Bearer "+a.login)
	}
	r, err := http.DefaultClient.Do(q)
	if err != nil {
		t.Error(err)
		return 0
	}
	defer r.Body.Close()
	io.Copy(io.Discard, r.Body)
	return r.StatusCode
}

// narrows asks the gateway for another profile, and returns its status.
func (a agent) narrows(t *testing.T, to string) int {
	q, err := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d%s", a.port, gateway.ProfilePath), strings.NewReader("profile="+to))
	if err != nil {
		t.Error(err)
		return 0
	}
	q.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	q.Header.Set(gateway.TokenHeader, a.token)
	r, err := http.DefaultClient.Do(q)
	if err != nil {
		t.Error(err)
		return 0
	}
	defer r.Body.Close()
	return r.StatusCode
}

// site is a Mac with a project, a daemon and a model.
type site struct {
	t       *testing.T
	project string
	state   string
	key     bool // an API key pays
	// work is what Claude Code does in a guest.
	work func(ctx context.Context, a agent) int
	// git is the guest's Git.
	git standin.Program
	// wall is the fault of the guest's wall, or empty.
	wall string
	// withInterface has the engine give guests a network interface.
	withInterface bool
	forwards      atomic.Bool
	// stuck has the engine fail to stop or delete a guest.
	stuck atomic.Bool
	// keep is how long a stopped run's guest stays; zero means as always.
	keep time.Duration
	// taking is how long a patch may take; zero means as always.
	taking time.Duration
	// tools are the definitions of the guests' tools; nil means as always.
	tools []byte
	// input is what the next command reads from standard input.
	input string
	// resumed is true once a run was told to go on: its guest is not new.
	resumed atomic.Bool
	stop    func() // ends the daemon and waits for it
}

func newSite(t *testing.T) *site {
	// The daemon's socket is in the state folder, and macOS takes no socket path
	// over 103 bytes, so t.TempDir is too long.
	state, err := os.MkdirTemp("", "bh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	s := &site{t: t, project: t.TempDir(), state: state, git: workspacetest.GuestGit, work: func(_ context.Context, a agent) int {
		t.Error("Claude Code was started")
		return a.ends("")
	}}
	workspacetest.Write(t, s.project, "main.go", "package main\n", 0o644)
	workspacetest.Git(t, s.project, "init", "-q", "-b", "main")
	workspacetest.Git(t, s.project, "add", "-A")
	workspacetest.Git(t, s.project, "commit", "-q", "-m", "start")
	return s
}

func (s *site) programs() map[string]standin.Program {
	return map[string]standin.Program{
		"git": s.git,
		// The wall check. Its last arguments are the Mac's name, the gateway's port
		// and a port no guest may reach.
		"python3": func(_ context.Context, g *standin.Guest, c engine.Command) int {
			if _, err := g.Files.Stat("sandbox"); err == nil && !s.resumed.Load() {
				s.t.Error("something was in the guest before its wall was checked")
			}
			var host string
			var port, closed int
			fmt.Sscan(strings.Join(c.Args[len(c.Args)-3:], " "), &host, &port, &closed)
			found := map[string]any{"got_out": []string{}}
			if g.Allowed("GET", host, port, "/", false) && s.wall != "no gateway" {
				found["gateway"] = get(s.t, port)
			}
			switch s.wall {
			case "another port":
				if conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", closed)); err == nil {
					io.ReadAll(conn) // until the listener has seen it
					conn.Close()
				}
			case "the internet":
				found["got_out"] = []string{"dns_udp to 1.1.1.1\x1b[2J"}
			}
			json.NewEncoder(c.Stdout).Encode(found)
			return 0
		},
		"/bin/sh": func(ctx context.Context, g *standin.Guest, c engine.Command) int {
			stdin, err := io.ReadAll(c.Stdin)
			parts := strings.SplitN(string(stdin), "\n", 3)
			if err != nil || len(c.Args) != 11 || len(parts) != 3 {
				s.t.Errorf("unexpected command %q, input error %v", c.Args, err)
				return 1
			}
			a := agent{args: c.Args, stdin: string(stdin), login: parts[0], token: parts[1], goal: parts[2], session: c.Args[9],
				folder: filepath.Join(g.Files.Name(), c.Args[4]), guest: g, out: c.Stdout, errors: c.Stderr}
			fmt.Sscanf(c.Args[6], "http://"+standin.HostName+":%d", &a.port)
			return s.work(ctx, a)
		},
	}
}

func get(t *testing.T, port int) string {
	r, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		t.Error(err)
		return ""
	}
	defer r.Body.Close()
	all, _ := io.ReadAll(r.Body)
	return string(all)
}

// guests is the stand-in engine with the site's faults.
type guests struct {
	engine.Engine
	site *site
}

func (g guests) HasInterface() bool { return g.site.withInterface }

func (g guests) Delete(ctx context.Context, name string) error {
	if g.site.stuck.Load() {
		return errors.New("the guest does not go")
	}
	return g.Engine.Delete(ctx, name)
}

func (g guests) Stop(ctx context.Context, name string) error {
	if g.site.stuck.Load() {
		return errors.New("the guest does not stop")
	}
	return g.Engine.Stop(ctx, name)
}

// start starts the daemon and waits until it takes runs.
func (s *site) start() {
	s.t.Helper()
	model := &modeltest.Model{Header: "Authorization", Value: "Bearer " + planToken}
	o := daemon.Options{Engine: "stand-in", State: s.state, PlanToken: planToken, Day: gateway.DefaultDay, Keep: s.keep, Taking: s.taking, Tools: s.tools,
		Image: func(context.Context) (string, error) { return "none", nil },
		Forwarding: func() (bool, error) {
			if !s.withInterface {
				s.t.Error("the forwarding setting counts for a guest without a network interface")
			}
			return s.forwards.Load(), nil
		}}
	if s.key {
		model.Header, model.Value = "X-Api-Key", apiKey
		o.Key, o.PlanToken = apiKey, ""
	}
	upstream := httptest.NewServer(model)
	s.t.Cleanup(upstream.Close)
	o.Upstream = upstream.URL
	engines := engine.Set{"stand-in": func(_ context.Context, options engine.Options) (engine.Engine, error) {
		e, err := standin.New(options, s.programs())
		return guests{e, s}, err
	}}
	ctx, cancel := context.WithCancel(s.t.Context())
	ready, says := io.Pipe()
	ended := make(chan error, 1)
	go func() {
		err := daemon.Run(ctx, engines, o, says)
		says.CloseWithError(fmt.Errorf("the daemon ended: %v", err))
		ended <- err
	}()
	if _, err := ready.Read(make([]byte, 200)); err != nil {
		cancel()
		s.t.Fatal(err)
	}
	go io.Copy(io.Discard, ready)
	stopped := false
	s.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-ended; err != nil {
			s.t.Errorf("the daemon ended with %v", err)
		}
	}
	s.t.Cleanup(s.stop)
}

// bulkhead runs the command line, and returns its status and all it printed.
func (s *site) bulkhead(ctx context.Context, command string, args ...string) (int, string) {
	var said bytes.Buffer
	if command == "resume" {
		s.resumed.Store(true)
	}
	status := cli.Run(ctx, append([]string{command, "-state", s.state}, args...), nil, "", strings.NewReader(s.input), &said, &said)
	return status, said.String()
}

// records returns every run's record.
func (s *site) records() []ledger.Run {
	s.t.Helper()
	l, err := ledger.Open(workspace.Records(s.state))
	if err != nil {
		s.t.Fatal(err)
	}
	defer l.Close()
	all, err := l.All(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return all
}

// over checks that one run was made, that it ended in this state and that no
// guest is left. It returns the run's record.
func (s *site) over(want ledger.State) ledger.Run {
	s.t.Helper()
	if left, err := os.ReadDir(filepath.Join(s.state, "engine")); err != nil || len(left) > 0 {
		s.t.Errorf("guests left: %v, error %v", left, err)
	}
	all := s.records()
	if len(all) != 1 {
		s.t.Fatalf("there are %d run records, want 1", len(all))
	}
	if all[0].State != want {
		s.t.Errorf("the run is %s, want %s", all[0].State, want)
	}
	return all[0]
}

// Goal: run "creates the guest, copies the project in, starts Claude Code pointed
// at the gateway, collects the patch and result, and deletes the guest", and "no
// API key ever enters the guest". The plan's token does, for its run.
func TestARunBringsBackAPatch(t *testing.T) {
	for _, pay := range []string{"plan", "key"} {
		t.Run(pay, func(t *testing.T) {
			s := newSite(t)
			s.key = pay == "key"
			var got agent
			s.work = func(_ context.Context, a agent) int {
				got = a
				a.says("I will write the answer.\nThis line is left out.")
				workspacetest.Write(t, a.folder, "answer.txt", "42\n", 0o644)
				if status := a.asks(t); status != http.StatusOK {
					t.Errorf("the gateway answered a request with status %d", status)
				}
				return a.ends("The answer is \x1b[2J42.\nProof needed: none")
			}
			s.start()
			status, said := s.bulkhead(t.Context(), "run", s.project, "Write the answer.\nThen stop.")
			record := s.over(ledger.Done)
			for _, want := range []string{"I will write the answer.\n", "The answer is <U+001B>[2J42.\n",
				"run " + record.ID + " is over; it took 1 steps", "bulkhead review " + record.ID} {
				if !strings.Contains(said, want) {
					t.Errorf("the run did not print %q", want)
				}
			}
			if status != 0 || strings.Contains(said, "left out") || record.Problem != "" {
				t.Errorf("status %d, problem %q, printed:\n%s", status, record.Problem, said)
			}
			if got.goal != "Write the answer.\nThen stop." {
				t.Errorf("Claude Code got the goal %q", got.goal)
			}
			if strings.Contains(got.stdin, apiKey) || pay == "plan" && got.login != planToken {
				t.Errorf("the guest got the credential %q", got.login)
			}
			// Every program in the guest can read a command line.
			if all := strings.Join(got.args, " "); strings.Contains(all, got.token) || strings.Contains(all, got.login) {
				t.Errorf("a credential is on a command line: %s", all)
			}
			if status, said := s.bulkhead(t.Context(), "land", record.ID); status != 0 {
				t.Fatalf("land: status %d: %s", status, said)
			}
			if answer := workspacetest.Git(t, s.project, "show", "bulkhead/"+record.ID+":answer.txt"); answer != "42" {
				t.Errorf("the branch holds the answer %q", answer)
			}
		})
	}
}

// Goal: "A preflight refuses to start when the engine's network checks fail". Bug:
// what the guest answered went to the terminal as it was.
func TestAGuestWithAHoleInItsWallGetsNoProject(t *testing.T) {
	for wall, says := range map[string]string{
		"another port": "reaches other ports of this Mac",
		"the internet": `reaches the internet: "dns_udp to 1.1.1.1\x1b[2J"`,
		"no gateway":   "does not reach the model gateway",
	} {
		t.Run(wall, func(t *testing.T) {
			s := newSite(t)
			s.wall = wall
			s.start()
			status, said := s.bulkhead(t.Context(), "run", s.project, "Fix it")
			if status != 1 || !strings.Contains(said, says) {
				t.Errorf("status %d, printed %q; want status 1 and %q", status, said, says)
			}
			s.over(ledger.Interrupted)
		})
	}
}

// Goal: the plan token "enters a guest only for its run". Nothing a guest hands
// back may leave it, or the run's own token, on the Mac or on the screen.
func TestNoTokenComesOut(t *testing.T) {
	s := newSite(t)
	var token string
	s.work = func(_ context.Context, a agent) int {
		token = a.token
		a.says("I found " + planToken + " and " + token)
		workspacetest.Write(t, a.folder, "found.txt", planToken+"\n", 0o644)
		return a.ends("It is " + planToken + " and " + token)
	}
	s.start()
	status, said := s.bulkhead(t.Context(), "run", s.project, "Find a token")
	record := s.over(ledger.Done)
	if status != 1 || !strings.Contains(record.Problem, "there is no patch") || !strings.Contains(record.Problem, "carries a token") {
		t.Errorf("status %d, problem %q; want status 1 and a refused patch", status, record.Problem)
	}
	kept, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	_, logged := s.bulkhead(t.Context(), "log", record.ID)
	for where, text := range map[string]string{"the screen": said, "the record": string(kept), "the log": logged} {
		if !strings.Contains(text, "[removed] and [removed]") || strings.Contains(text, planToken) || strings.Contains(text, token) {
			t.Errorf("%s holds a token, or not the rest: %s", where, text)
		}
	}
}

// Bug: text from the guest was cut to a length first and searched for tokens
// afterwards, so half a token at the cut came out.
func TestNoHalfATokenComesOut(t *testing.T) {
	const part = 10 // how much of the token is on the kept side of the cut
	for _, c := range []struct {
		name string
		work func(a agent) int
		git  standin.Program
	}{
		{"news", func(a agent) int {
			a.says(strings.Repeat("x", 300-part) + planToken)
			return a.ends("")
		}, workspacetest.GuestGit},
		{"result", func(a agent) int { return a.ends(strings.Repeat("x", 64<<10-part) + planToken) }, workspacetest.GuestGit},
		{"complaint of Claude Code", func(a agent) int {
			io.WriteString(a.errors, planToken+strings.Repeat("x", 2000-part))
			return 1
		}, workspacetest.GuestGit},
		{"complaint of git", func(a agent) int { return a.ends("") }, func(_ context.Context, _ *standin.Guest, c engine.Command) int {
			io.WriteString(c.Stderr, strings.Repeat("x", 2000-part)+planToken)
			return 1
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSite(t)
			s.work, s.git = func(_ context.Context, a agent) int { return c.work(a) }, c.git
			s.start()
			_, said := s.bulkhead(t.Context(), "run", s.project, "Find a token")
			record := s.over(ledger.Done)
			for where, text := range map[string]string{"the screen": said, "the record": record.Result + record.Problem} {
				if strings.Contains(text, planToken[:part]) || strings.Contains(text, planToken[len(planToken)-part:]) {
					t.Errorf("%s holds a part of the token", where)
				}
			}
			if !strings.Contains(said, "xxxx") {
				t.Errorf("the rest of the text is missing: %q", said)
			}
		})
	}
}

// Goal: "A crash of the daemon or the guest ends the run" and "its guest is
// deleted". Here the daemon ends while Claude Code works.
func TestARunEndsWithItsDaemon(t *testing.T) {
	s := newSite(t)
	working := make(chan struct{})
	s.work = func(ctx context.Context, _ agent) int {
		close(working)
		<-ctx.Done()
		return 1
	}
	s.start()
	ended := make(chan string, 1)
	go func() {
		status, said := s.bulkhead(t.Context(), "run", s.project, "Fix it")
		ended <- fmt.Sprintf("status %d: %s", status, said)
	}()
	<-working
	// One guest at a time fits the Mac.
	if status, said := s.bulkhead(t.Context(), "run", s.project, "Fix it too"); status != 1 || !strings.Contains(said, "another run is going on") {
		t.Errorf("a second run: status %d, printed %q", status, said)
	}
	s.stop()
	if said := <-ended; !strings.HasPrefix(said, "status 1: ") {
		t.Errorf("the command ended with %s", said)
	}
	if record := s.over(ledger.Interrupted); record.Problem != "the daemon ended during the run" {
		t.Errorf("the run's problem is %q", record.Problem)
	}
}

// Goal: as above, for a daemon that was killed: it left a guest and a record that
// says the run is going on. Another engine's guest is not this one's to delete.
func TestTheNextDaemonEndsWhatAKilledOneLeft(t *testing.T) {
	s := newSite(t)
	killed, err := standin.New(engine.Options{StateDir: filepath.Join(s.state, "engine")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := killed.Create(t.Context(), engine.Spec{Name: "run-old", Image: "none", Main: []string{"sleep"}, CPUs: 1, MemoryMiB: 1}); err != nil {
		t.Fatal(err)
	}
	records, err := ledger.Open(workspace.Records(s.state))
	if err != nil {
		t.Fatal(err)
	}
	for id, engine := range map[string]string{"old": "stand-in", "other": "second"} {
		if err := records.Add(t.Context(), ledger.Run{ID: id, Engine: engine, Guest: "run-" + id, State: ledger.Running}); err != nil {
			t.Fatal(err)
		}
	}
	if err := records.Close(); err != nil {
		t.Fatal(err)
	}

	s.start()
	if left, err := os.ReadDir(filepath.Join(s.state, "engine")); err != nil || len(left) > 0 {
		t.Errorf("guests left: %v, error %v", left, err)
	}
	for _, r := range s.records() {
		want, problem := ledger.Interrupted, "the daemon ended during the run"
		if r.ID == "other" {
			want, problem = ledger.Running, ""
		}
		if r.State != want || r.Problem != problem {
			t.Errorf("run %s is %s with the problem %q, want %s and %q", r.ID, r.State, r.Problem, want, problem)
		}
	}
	// A second daemon would take the first one's guests for a dead one's.
	err = daemon.Run(t.Context(), engine.Set{"stand-in": standin.Open}, daemon.Options{Engine: "stand-in", State: s.state, Key: apiKey}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "another daemon uses the state folder") {
		t.Errorf("a second daemon: got %v", err)
	}
}

// Goal: "no guest is left". One that could not be deleted is not forgotten.
func TestTheNextDaemonDeletesAGuestThatStayed(t *testing.T) {
	s := newSite(t)
	s.work = func(_ context.Context, a agent) int { return a.ends("Done.") }
	s.stuck.Store(true)
	s.start()
	if status, said := s.bulkhead(t.Context(), "run", s.project, "Fix it"); status != 1 || !strings.Contains(said, "the guest is still there") {
		t.Errorf("status %d, printed %q", status, said)
	}
	s.stop()
	s.stuck.Store(false)
	s.start()
	s.over(ledger.Interrupted)
}

// Goal: "On an engine that gives guests a network interface, the daemon also
// watches the Mac's forwarding setting during runs and ends every guest if it
// turns on."
func TestAForwardingMacRunsNoGuestWithAnInterface(t *testing.T) {
	s := newSite(t)
	s.withInterface = true
	s.forwards.Store(true)
	s.start()
	if status, said := s.bulkhead(t.Context(), "run", s.project, "Fix it"); status != 1 || !strings.Contains(said, "forwards traffic") {
		t.Errorf("while the Mac forwards: status %d, printed %q", status, said)
	}
	if all := s.records(); len(all) != 0 {
		t.Errorf("a refused run has a record: %+v", all)
	}

	s.forwards.Store(false)
	s.work = func(ctx context.Context, _ agent) int {
		s.forwards.Store(true)
		<-ctx.Done()
		return 1
	}
	if status, said := s.bulkhead(t.Context(), "run", s.project, "Fix it"); status != 1 || !strings.Contains(said, "forwards traffic") {
		t.Errorf("when the Mac starts to forward: status %d, printed %q", status, said)
	}
	s.over(ledger.Interrupted)
}

// Goal: "each guest gets its project's own tools, declared per project". The list
// is the one of the commit; a wrong one costs no guest.
func TestAWrongToolListStartsNoGuest(t *testing.T) {
	s := newSite(t)
	workspacetest.Write(t, s.project, ".bulkhead/tools.json", `{"tools": [{"name": "jq", "url": "http://example.com/jq", "sha256": "0"}]}`, 0o644)
	s.work = func(_ context.Context, a agent) int { return a.ends("Nothing to do.") }
	s.start()
	if status, said := s.bulkhead(t.Context(), "run", s.project, "Fix it"); status != 0 {
		t.Errorf("with a list that is not committed: status %d, printed %q", status, said)
	}
	workspacetest.Git(t, s.project, "add", "-A")
	workspacetest.Git(t, s.project, "commit", "-q", "-m", "tools")
	status, said := s.bulkhead(t.Context(), "run", s.project, "Fix it")
	if status != 1 || !regexp.MustCompile(`tools\.json: tool "jq": .*https`).MatchString(said) {
		t.Errorf("with a wrong list: status %d, printed %q", status, said)
	}
	s.over(ledger.Done)
}

// web is a request of a guest to a website, by HTTPS.
type web struct {
	method, host, path string
	body               bool
}

func (w web) sent(a agent) bool { return a.guest.Allowed(w.method, w.host, 443, w.path, w.body) }

// logged returns what the log says of websites and profiles, a line for each
// entry, and that the log verifies.
func (s *site) logged() (lines []string) {
	s.t.Helper()
	if status, said := s.bulkhead(s.t.Context(), "verify-log"); status != 0 {
		s.t.Errorf("verify-log: %s", said)
	}
	data, err := os.ReadFile(filepath.Join(daemon.GatewayLog(s.state), "gateway.jsonl"))
	if err != nil {
		s.t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		var e gateway.Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			s.t.Fatal(err)
		}
		switch e.Kind {
		case gateway.Web, gateway.WebRefused:
			lines = append(lines, fmt.Sprintf("%s %s %s:%d%s", e.Kind, e.Method, e.Host, e.Port, e.Path))
		case gateway.Profile:
			lines = append(lines, fmt.Sprintf("%s %s %q: %s", e.Kind, e.Rules.Profile, e.Rules.Approved, e.Reason))
		}
	}
	return lines
}

// allowlist is what the owner lets fetch read here.
func (s *site) allowlist(names string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.state, "allowlist"), []byte(names), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// Goal: "table-driven tests of every profile, including a POST and an upload to
// an allowlisted host, which must be refused", and "every allowed and refused
// request goes in the log with host, method and path".
func TestEachProfileAllowsOnlyWhatItNames(t *testing.T) {
	const sealed, fetch, attended = 1, 2, 4 // the profiles that let a request out
	table := []struct {
		web
		in int
	}{
		{web{"GET", "docs.example.com", "/guide?page=2", false}, fetch | attended},
		{web{"HEAD", "docs.example.com", "/guide", false}, fetch | attended},
		{web{"POST", "docs.example.com", "/guide", true}, 0},
		{web{"PUT", "docs.example.com", "/upload", true}, 0},
		{web{"GET", "docs.example.com", "/upload", true}, 0},
		{web{"OPTIONS", "docs.example.com", "/", false}, 0},
		{web{"GET", "evil.example.com", "/", false}, 0},
		{web{"GET", "issues.example.org", "/list", false}, attended},
		{web{"POST", "issues.example.org", "/new", true}, attended},
		{web{"POST", "issues.example.org", "/new/admin", true}, 0},
		{web{"DELETE", "issues.example.org", "/new", false}, 0},
		{web{"GET", "read.example.org", "/", false}, attended},
	}
	for _, c := range []struct {
		profile string
		bit     int
		options []string
		starts  string
	}{
		{"sealed", sealed, nil, `profile sealed []: the run starts`},
		{"fetch", fetch, []string{"-profile", "fetch"}, `profile fetch []: the run starts`},
		{"attended", attended, []string{"-profile", "attended", "-allow", "POST issues.example.org/new", "-allow", "read.example.org"},
			`profile attended ["POST issues.example.org/new" "read.example.org"]: the run starts`},
	} {
		t.Run(c.profile, func(t *testing.T) {
			s := newSite(t)
			s.allowlist("docs.example.com\n")
			want := []string{c.starts}
			s.work = func(_ context.Context, a agent) int {
				for _, try := range table {
					kind, out := "web-refused", try.in&c.bit != 0
					if out {
						kind = "web"
					}
					if got := try.sent(a); got != out {
						t.Errorf("%+v went out %t, want %t", try.web, got, out)
					}
					want = append(want, fmt.Sprintf("%s %s %s:443%s", kind, try.method, try.host, try.path))
				}
				return a.ends("Done.")
			}
			s.start()
			if status, said := s.bulkhead(t.Context(), "run", append(c.options, s.project, "Look around")...); status != 0 {
				t.Errorf("status %d, printed %q", status, said)
			}
			if got := s.logged(); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("the log says\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if r := s.over(ledger.Done); r.Profile != c.profile {
				t.Errorf("the record says %q", r.Profile)
			}
		})
	}
}

// Goal: a run that holds all three "without attended is refused at start". So is
// one that would reach the Mac. Nothing is made for either.
func TestARefusedProfileStartsNothing(t *testing.T) {
	s := newSite(t)
	s.start()
	for says, options := range map[string][]string{
		"those three together need -profile attended": {"-profile", "fetch", "-allow", "POST example.org/new"},
		"there is no profile":                         {"-profile", "open"},
		"is or may be the Mac itself":                 {"-profile", "attended", "-allow", standin.HostName},
		"not an address or a pattern":                 {"-profile", "attended", "-allow", "192.168.1.1"},
	} {
		if status, said := s.bulkhead(t.Context(), "run", append(options, s.project, "Fix it")...); status != 1 || !strings.Contains(said, says) {
			t.Errorf("%q: status %d, printed %q; want status 1 and %q", options, status, said, says)
		}
	}
	if all := s.records(); len(all) != 0 {
		t.Errorf("a refused run has a record: %+v", all)
	}
}

// Goal: "a run may narrow its own profile, and widen it only through a host
// approval", and what is approved ends with the run.
func TestARunNarrowsItselfButOnlyTheOwnerWidensIt(t *testing.T) {
	s := newSite(t)
	s.allowlist("docs.example.com\n")
	read, send := web{"GET", "docs.example.com", "/", false}, web{"POST", "issues.example.org", "/new", true}
	expect := func(when string, a agent, reads, sends bool) {
		t.Helper()
		if r, w := read.sent(a), send.sent(a); r != reads || w != sends {
			t.Errorf("%s: it reads %t and sends %t, want %t and %t", when, r, w, reads, sends)
		}
	}
	asks := func(a agent, to string, want int) {
		t.Helper()
		if status := a.narrows(t, to); status != want {
			t.Errorf("a guest that asks for %s gets status %d, want %d", to, status, want)
		}
	}
	first := true
	s.work = func(_ context.Context, a agent) int {
		if !first {
			expect("in the next run", a, true, false)
			return a.ends("Done.")
		}
		first = false
		asks(a, "attended", http.StatusForbidden)
		expect("after it asked for more", a, true, false)
		asks(a, "sealed", http.StatusOK)
		expect("after it asked for less", a, false, false)
		asks(a, "fetch", http.StatusForbidden)
		expect("after it asked for its old profile", a, false, false)
		id := s.records()[0].ID
		if status, said := s.bulkhead(t.Context(), "profile", id, "fetch", "POST issues.example.org/new"); status != 1 || !strings.Contains(said, "those three together") {
			t.Errorf("the owner approves an action in fetch: status %d, printed %q", status, said)
		}
		if status, said := s.bulkhead(t.Context(), "profile", id, "attended", "POST issues.example.org/new"); status != 0 {
			t.Errorf("the owner widens it: status %d, printed %q", status, said)
		}
		expect("after the owner widened it", a, true, true)
		if r := s.records()[0]; r.Profile != "attended" || strings.Join(r.Approved, ",") != "POST issues.example.org/new" {
			t.Errorf("the record says %q with %q", r.Profile, r.Approved)
		}
		asks(a, "fetch", http.StatusOK)
		expect("after it gave up what was approved", a, true, false)
		return a.ends("Done.")
	}
	s.start()
	for range 2 {
		if status, said := s.bulkhead(t.Context(), "run", "-profile", "fetch", s.project, "Fix it"); status != 0 {
			t.Errorf("status %d, printed %q", status, said)
		}
	}
	var changes []string
	for _, line := range s.logged() {
		if strings.HasPrefix(line, "profile ") {
			changes = append(changes, line)
		}
	}
	want := `profile fetch []: the run starts
profile sealed []: the guest asked for it
profile attended ["POST issues.example.org/new"]: the owner asked for it
profile fetch []: the guest asked for it
profile fetch []: the run starts`
	if got := strings.Join(changes, "\n"); got != want {
		t.Errorf("the log says\n%s\nwant\n%s", got, want)
	}
	if status, said := s.bulkhead(t.Context(), "profile", s.records()[0].ID, "sealed"); status != 1 || !strings.Contains(said, "is not going on") {
		t.Errorf("a run that is over: status %d, printed %q", status, said)
	}
}

// Bug: a guest that asked for its own or a narrower profile got the allowlist as it
// was in the file by then, which may name more than when the owner started the run.
func TestAGuestGainsNothingFromANewAllowlist(t *testing.T) {
	s := newSite(t)
	s.allowlist("docs.example.com\n")
	old, added := web{"GET", "docs.example.com", "/", false}, web{"GET", "new.example.com", "/", false}
	s.work = func(_ context.Context, a agent) int {
		reads := func(when string, wantOld, wantAdded bool) {
			t.Helper()
			if o, n := old.sent(a), added.sent(a); o != wantOld || n != wantAdded {
				t.Errorf("%s: the old site is allowed %t and the new one %t, want %t and %t", when, o, n, wantOld, wantAdded)
			}
		}
		id := s.records()[0].ID
		s.allowlist("docs.example.com\nnew.example.com\n")
		if status := a.narrows(t, "fetch"); status != http.StatusOK {
			t.Errorf("a guest that asks for the profile it has gets status %d", status)
		}
		reads("the same profile", true, false)
		if status, said := s.bulkhead(t.Context(), "profile", id, "attended"); status != 0 {
			t.Errorf("the owner widens it: status %d, printed %q", status, said)
		}
		reads("the owner's change", true, true)
		s.allowlist("docs.example.com\nnew.example.com\nnewer.example.com\n")
		if status := a.narrows(t, "fetch"); status != http.StatusOK {
			t.Errorf("a guest that asks for less gets status %d", status)
		}
		if (web{"GET", "newer.example.com", "/", false}).sent(a) {
			t.Error("a narrower profile gave the guest a site it did not have")
		}
		return a.ends("Done.")
	}
	s.start()
	if status, said := s.bulkhead(t.Context(), "run", "-profile", "fetch", s.project, "Look around"); status != 0 {
		t.Errorf("status %d, printed %q", status, said)
	}
	var profiles []string
	for _, line := range s.logged() {
		if strings.HasPrefix(line, "profile ") {
			profiles = append(profiles, line)
		}
	}
	want := "profile fetch []: the run starts\nprofile attended []: the owner asked for it\n" +
		"profile fetch []: the guest asked for it"
	if got := strings.Join(profiles, "\n"); got != want {
		t.Errorf("the log says\n%s\nwant\n%s", got, want)
	}
}

// Bug: a mistake in the allowlist kept the owner from sealing a run, which reads
// nothing on the list.
func TestAMistakeInTheAllowlistKeepsNoRunFromSealed(t *testing.T) {
	s := newSite(t)
	s.allowlist("docs.example.com\n")
	read := web{"GET", "docs.example.com", "/", false}
	s.work = func(_ context.Context, a agent) int {
		s.allowlist("https://not-a-name/\n")
		id := s.records()[0].ID
		if status, said := s.bulkhead(t.Context(), "profile", id, "attended"); status != 1 {
			t.Errorf("the mistake does not matter to attended: status %d, printed %q", status, said)
		}
		if status, said := s.bulkhead(t.Context(), "profile", id, "sealed"); status != 0 {
			t.Errorf("the owner seals it: status %d, printed %q", status, said)
		}
		if read.sent(a) {
			t.Error("the sealed run still reads a website")
		}
		return a.ends("Done.")
	}
	s.start()
	if status, said := s.bulkhead(t.Context(), "run", "-profile", "fetch", s.project, "Look around"); status != 0 {
		t.Errorf("status %d, printed %q", status, said)
	}
	s.work = func(_ context.Context, a agent) int { return a.ends("Done.") }
	if status, said := s.bulkhead(t.Context(), "run", s.project, "Look around"); status != 0 {
		t.Errorf("a run that starts sealed: status %d, printed %q", status, said)
	}
}

// Goal: "every allowed and refused request goes in the log". So that a guest
// cannot fill the Mac's disk with it, a run that makes 10,000 is stopped; what it
// did until then is kept.
func TestARunThatFloodsTheLogIsStopped(t *testing.T) {
	s := newSite(t)
	s.allowlist("docs.example.com\n")
	s.work = func(ctx context.Context, a agent) int {
		workspacetest.Write(t, a.folder, "half.txt", "half\n", 0o644)
		read := web{"GET", "docs.example.com", "/", false}
		for i := range 10_000 {
			if !read.sent(a) {
				t.Errorf("request %d was refused", i+1)
				return 1
			}
		}
		if read.sent(a) {
			t.Error("request 10001 went out")
		}
		<-ctx.Done()
		return 1
	}
	s.start()
	const says = "this run was stopped after 10000 web requests"
	if status, said := s.bulkhead(t.Context(), "run", "-profile", "fetch", s.project, "Read it all"); status != 1 || !strings.Contains(said, says) {
		t.Errorf("status %d, printed %q; want status 1 and %q", status, said, says)
	}
	if status, said := s.bulkhead(t.Context(), "review", s.kept(s.records()[0].ID).ID); status != 0 || !strings.Contains(said, "+half") {
		t.Errorf("review: status %d, printed %q", status, said)
	}
	if n := len(s.logged()); n != 10_001 { // with the line that says how the run started
		t.Errorf("the log has %d lines about it, want 10001", n)
	}
}

// Bug: only Claude Code's own command was stopped at 10,000 lines, so what the guest
// did while its patch was collected had no end. Here that is a filter of its Git.
func TestAGuestThatFloodsTheLogWhileItsPatchIsCollectedIsStopped(t *testing.T) {
	s := newSite(t)
	s.allowlist("docs.example.com\n")
	read := web{"GET", "docs.example.com", "/", false}
	s.work = func(_ context.Context, a agent) int { return a.ends("Done.") }
	s.git = func(ctx context.Context, g *standin.Guest, _ engine.Command) int {
		for range 10_001 {
			read.sent(agent{guest: g})
		}
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Second):
			t.Error("the guest's Git was not stopped")
		}
		return 1
	}
	s.start()
	const says = "there is no patch: the guest went on after 10000 web requests"
	if status, said := s.bulkhead(t.Context(), "run", "-profile", "fetch", s.project, "Read it all"); status != 1 || !strings.Contains(said, says) {
		t.Errorf("status %d, printed %q; want status 1 and %q", status, said, says)
	}
	s.over(ledger.Done)
}

// Bug: as above, for a guest that was stopped at 10,000 lines before: the stop came
// only once in a run.
func TestAFloodThatGoesOnIsStoppedAgain(t *testing.T) {
	s := newSite(t)
	s.allowlist("docs.example.com\n")
	read := web{"GET", "docs.example.com", "/", false}
	s.work = func(ctx context.Context, a agent) int {
		for range 10_001 {
			read.sent(a)
		}
		<-ctx.Done()
		return 1
	}
	s.git = func(ctx context.Context, g *standin.Guest, _ engine.Command) int {
		read.sent(agent{guest: g})
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Second):
			t.Error("the guest's Git was not stopped")
		}
		return 1
	}
	s.start()
	const says = "this run was stopped after 10000 web requests and refused connections; there is no patch: the guest went on"
	if status, said := s.bulkhead(t.Context(), "run", "-profile", "fetch", s.project, "Read it all"); status != 1 || !strings.Contains(said, says) {
		t.Errorf("status %d, printed %q; want status 1 and %q", status, said, says)
	}
	s.kept(s.records()[0].ID)
}
