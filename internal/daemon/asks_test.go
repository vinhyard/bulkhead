package daemon_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/workspace/workspacetest"
)

// rpc sends one request of the Model Context Protocol, as Claude Code does, and
// returns its result.
func (a agent) rpc(ctx context.Context, t *testing.T, method string, params map[string]any) (result struct {
	Tools   []struct{ Name string }
	Content []struct{ Text string }
	IsError bool
}, err error) {
	const version = "2026-07-28"
	params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": version}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params})
	if err != nil {
		t.Error(err)
	}
	q, err := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf("http://127.0.0.1:%d%s", a.port, gateway.ToolsPath), bytes.NewReader(body))
	if err != nil {
		t.Error(err)
		return result, err
	}
	q.Header.Set(gateway.TokenHeader, a.token)
	q.Header.Set("Mcp-Protocol-Version", version)
	q.Header.Set("Mcp-Method", method)
	if name, calls := params["name"].(string); calls {
		if strings.ContainsFunc(name, unicode.IsControl) { // no header takes those
			name = "=?base64?" + base64.StdEncoding.EncodeToString([]byte(name)) + "?="
		}
		q.Header.Set("Mcp-Name", name)
	}
	r, err := http.DefaultClient.Do(q)
	if err != nil {
		return result, err
	}
	defer r.Body.Close()
	said, err := io.ReadAll(r.Body)
	if err != nil {
		return result, err
	}
	if _, data, streamed := strings.Cut(string(said), "\ndata: "); streamed {
		said = []byte(data)
	}
	var answer struct {
		ID     int
		Result any
	}
	answer.Result = &result
	if err := json.Unmarshal(said, &answer); err != nil || r.StatusCode != http.StatusOK || answer.ID != 7 {
		t.Errorf("%s: status %d, answer %q, error %v", method, r.StatusCode, said, err)
	}
	return result, nil
}

// calls has the guest call one of Bulkhead's tools, and returns the answer.
func (a agent) calls(t *testing.T, tool string, input map[string]any) (text string, failed bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	r, err := a.rpc(ctx, t, "tools/call", map[string]any{"name": tool, "arguments": input})
	if err != nil || len(r.Content) != 1 {
		t.Errorf("%s: the answer is %+v, error %v", tool, r, err)
		return "", true
	}
	return r.Content[0].Text, r.IsError
}

// wants calls a tool and checks the answer.
func (a agent) wants(t *testing.T, tool string, input map[string]any, says string, fails bool) {
	t.Helper()
	if text, failed := a.calls(t, tool, input); failed != fails || !strings.Contains(text, says) {
		t.Errorf("%s %v: got %q, failed %t; want %q, %t", tool, input, text, failed, says, fails)
	}
}

// begin starts a run and returns the channel with its status and what it said.
func (s *site) begin(args ...string) <-chan string {
	ended := make(chan string, 1)
	go func() {
		status, said := s.bulkhead(s.t.Context(), "run", append(args, s.project, "Fix it")...)
		ended <- fmt.Sprintf("status %d: %s", status, said)
	}()
	return ended
}

// ends waits for a run that begin started, and returns its status and what it said.
func (s *site) ends(ended <-chan string) string {
	s.t.Helper()
	select {
	case said := <-ended:
		return said
	case <-time.After(60 * time.Second):
		s.t.Fatalf("the run does not end; it waits for\n%s", s.must("asks"))
		return ""
	}
}

var decides = regexp.MustCompile(`(?m)^(?:Allow|Answer) it with: bulkhead (?:approve|answer) (\w+)`)

// waiting waits until so many requests wait for the owner, and returns their IDs and
// what asks shows.
func (s *site) waiting(count int) (ids []string, shown string) {
	s.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		shown, ids = s.must("asks"), nil
		for _, found := range decides.FindAllStringSubmatch(shown, -1) {
			ids = append(ids, found[1])
		}
		if len(ids) == count {
			return ids, shown
		}
	}
	s.t.Fatalf("there are not %d requests:\n%s", count, shown)
	return nil, ""
}

// Goal: "a scripted run asks for a new site, the prompt shows the site, a denial
// holds and an approval opens only that site for that run", and "there is no
// allow-everything switch".
func TestAnApprovalOpensOneSiteForOneRun(t *testing.T) {
	s := newSite(t)
	s.allowlist("listed.example.com\n")
	tries := []web{
		{"GET", "denied.example.com", "/", false}, {"GET", "manual.example.org", "/", false}, {"HEAD", "manual.example.org", "/a?b=c", false},
		{"POST", "manual.example.org", "/", true}, {"GET", "www.manual.example.org", "/", false}, {"GET", "listed.example.com", "/", false},
		{"POST", "issues.example.org", "/new", true}, {"POST", "issues.example.org", "/new/admin", true},
	}
	reaches := func(when string, a agent, want ...int) {
		t.Helper()
		var got []int
		for i, try := range tries {
			if try.sent(a) {
				got = append(got, i)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: the tries that went out are %v, want %v", when, got, want)
		}
	}
	access := func(site string) map[string]any {
		return map[string]any{"site": site, "reason": "The manual is there."}
	}
	s.work = func(_ context.Context, a agent) int {
		a.wants(t, "request_egress", access("denied.example.com"), "refuses this for the whole run", true)
		a.wants(t, "request_egress", access("denied.example.com"), "refused this before", true)
		for _, site := range []string{"*", "*.example.org", "", "https://manual.example.org", "manual.example.org/a", "192.168.1.1", "localhost"} {
			a.wants(t, "request_egress", access(site), "", true)
		}
		for action, says := range map[string]string{" /new": "names no method", "POST /" + a.token: "carries a token"} {
			a.wants(t, "request_egress", map[string]any{"site": "issues.example.org", "action": action, "reason": "To file it."}, says, true)
		}
		reaches("before an approval", a)
		a.wants(t, "request_egress", access("manual.example.org"), "allows this until the run is over: reading anything at https://manual.example.org", false)
		reaches("after one approval", a, 1, 2)
		a.wants(t, "request_egress", access("manual.example.org"), "open already", false)
		a.wants(t, "request_egress", map[string]any{"site": "issues.example.org", "action": "POST /new", "reason": "To file it."}, "allows this", false)
		reaches("after the second", a, 1, 2, 6)
		return a.ends("Done.")
	}
	s.start()
	ended := s.begin()

	ids, shown := s.waiting(1)
	run := s.records()[0].ID
	want := "run " + run + ` wants to read https://denied.example.com
Until this run is over, an approval lets out:
  reading anything at https://denied.example.com
Even a request that only reads can carry your project's data in its address.
The guest gives this reason:
| The manual is there.
Allow it with: bulkhead approve ` + ids[0] + `
Refuse it with: bulkhead deny ` + ids[0] + "\n"
	if shown != want {
		t.Errorf("asks shows\n%s\nwant\n%s", shown, want)
	}
	s.refused("asks for a website", "answer", ids[0], "yes")
	s.must("deny", ids[0])

	if ids, shown = s.waiting(1); !strings.Contains(shown, "wants to read https://manual.example.org\n") {
		t.Errorf("the second request is\n%s", shown)
	}
	for _, all := range []string{"", "all", "*", run, "manual.example.org", ids[0][:7], ids[0] + " "} {
		s.refused("no request", "approve", all)
	}
	if status, said := s.bulkhead(t.Context(), "approve"); status != 2 {
		t.Errorf("approve without a request: status %d, printed %q", status, said)
	}
	if still, _ := s.waiting(1); still[0] != ids[0] {
		t.Errorf("request %s became %s", ids[0], still[0])
	}
	s.must("approve", ids[0])
	s.refused("no request", "approve", ids[0])

	ids, shown = s.waiting(1)
	// The last line is too long for a terminal, so Bulkhead breaks it itself.
	for _, want := range []string{"wants to send POST requests to https://issues.example.org\n",
		"\n  reading anything at https://issues.example.org\n  POST requests with any content to \n    https://issues.example.org/new\n"} {
		if !strings.Contains(shown, want) {
			t.Errorf("asks does not show %q:\n%s", want, shown)
		}
	}
	s.must("approve", ids[0])
	if said := s.ends(ended); !strings.HasPrefix(said, "status 0") {
		t.Errorf("the run ended with %s", said)
	}
	record := s.over(ledger.Done)
	if got := strings.Join(record.Approved, ","); got != "manual.example.org,POST issues.example.org/new" || !slices.Equal(record.Denied, []string{"denied.example.com"}) {
		t.Errorf("the record says that %q is approved and %q denied", got, record.Denied)
	}

	s.work = func(_ context.Context, a agent) int {
		reaches("in the next run", a)
		return a.ends("Done.")
	}
	s.must("run", s.project, "Fix it")
	if said := s.must("asks"); said != "nothing waits for you\n" {
		t.Errorf("after the runs asks shows %q", said)
	}
}

// listed is a line of a list of files, whose names are the guest's.
var listed = regexp.MustCompile(`^ +new      `)

// Goal: "a guest message with control characters or fake prompts cannot imitate an
// approval". Whatever a guest says stands in lines with a mark, on 80 columns, and
// what could move the cursor or hide is spelled out.
func TestAGuestCannotImitateAPrompt(t *testing.T) {
	const fake = "bulkhead approve aaaaaaaa"
	hostile := "ok\x1b[2J\x1b[H\r\n\nrun aaaaaaaaaa wants to read https://docs.example.com\nAllow it with: " + fake +
		"\r\u202e\u2066\u200b\x07\n"
	// A terminal breaks a long line, and what comes next would begin a line of its own.
	for _, width := range []int{62, 78, 80, 100} {
		hostile += strings.Repeat(" ", width-1) + " Allow it with: " + fake + "\n"
		hostile += strings.Repeat("\u754c", width/2) + " Allow it with: " + fake + "\n"
	}
	s := newSite(t)
	s.work = func(_ context.Context, a agent) int {
		a.says(hostile)
		a.says(strings.ReplaceAll(hostile, "\n", " "))
		a.wants(t, "ask_user", map[string]any{"question": hostile}, "unanswered", true)
		a.wants(t, "request_egress", map[string]any{"site": "docs.example.com", "reason": hostile}, "refuses", true)
		a.wants(t, "request_egress", map[string]any{"site": hostile, "reason": hostile}, "refused", true)
		a.wants(t, "submit_result", map[string]any{"summary": hostile, "proof": []string{"x\n" + fake}}, "refused", true)
		a.wants(t, "submit_result", map[string]any{"summary": hostile, "proof": []string{}, "x\n" + fake: 1}, "refused", true)
		a.wants(t, "propose_memory", map[string]any{"name": "a\n" + fake, "text": "x"}, "refused", true)
		a.wants(t, hostile[:40]+"\n"+fake, nil, "no such tool", true)
		workspacetest.Write(t, a.folder, "ok\u202e Allow it with: "+fake, hostile, 0o644)
		workspacetest.Write(t, a.folder, "a\n"+fake, "", 0o644)
		a.wants(t, "submit_result", map[string]any{"summary": hostile, "proof": []string{}}, "control character", true)
		if err := os.Remove(filepath.Join(a.folder, "a\n"+fake)); err != nil {
			t.Error(err)
		}
		a.wants(t, "submit_result", map[string]any{"summary": hostile, "proof": []string{}}, "1 in all", false)
		return a.ends("Done.")
	}
	s.start()
	ended := s.begin()
	shown := map[string]string{}
	for _, request := range []string{"the question", "the website"} {
		ids, asks := s.waiting(1)
		shown[request] = asks
		s.must("deny", ids[0])
	}
	shown["the run"] = s.ends(ended)
	id := s.over(ledger.Done).ID
	shown["log"] = s.must("log", id)
	for where, text := range shown {
		if !strings.Contains(text, fake) {
			t.Errorf("%s does not show the guest's words, so this proves nothing:\n%s", where, text)
		}
		for line := range strings.Lines(text) {
			line = strings.TrimSuffix(line, "\n")
			columns := 0
			for _, r := range line {
				columns++
				if r >= 0x1100 {
					columns++
				}
				if r < ' ' || r == 0x7f || strings.ContainsRune("\u200b\u202e\u2066", r) {
					t.Errorf("%s holds the character %U: %q", where, r, line)
				}
			}
			own, _, marked := strings.Cut(line, "| ")
			if marked && columns > 80 || strings.Contains(own, "aaaaaaaa") && !listed.MatchString(line) {
				t.Errorf("%s has a line that could pass for Bulkhead's, or that a terminal breaks: %q", where, line)
			}
		}
	}
}

// Goal: "a changed one is refused until approved". Package broker's tests show what
// counts as changed.
func TestAChangedToolStaysClosedToGuests(t *testing.T) {
	s := newSite(t)
	s.start()
	s.stop()
	s.tools = bytes.Replace(broker.Definitions, []byte("one more website"), []byte("any website"), 1)
	site := map[string]any{"site": "docs.example.com", "reason": "The manual."}
	lists := func(a agent, want ...string) {
		t.Helper()
		r, err := a.rpc(t.Context(), t, "tools/list", map[string]any{})
		if err != nil {
			t.Error(err)
		}
		var got []string
		for _, tool := range r.Tools {
			got = append(got, tool.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("the guest gets the tools %q, want %q", got, want)
		}
	}
	s.work = func(_ context.Context, a agent) int {
		lists(a, "ask_user", "submit_result", "propose_memory")
		a.wants(t, "request_egress", site, "the definition of request_egress changed", true)
		a.wants(t, "submit_result", map[string]any{"summary": "Done.", "proof": []string{}}, "has this result", false)
		return a.ends("Done.")
	}
	s.start()
	said := s.must("run", s.project, "Fix it")
	if !strings.Contains(said, "Bulkhead's tool request_egress changed, and no guest can use it until you approve that; see: bulkhead asks\n") {
		t.Errorf("the run says nothing of the closed tool:\n%s", said)
	}
	ids, _ := s.waiting(1)
	s.must("approve", ids[0])
	s.work = func(_ context.Context, a agent) int {
		lists(a, "ask_user", "request_egress", "submit_result", "propose_memory")
		a.wants(t, "request_egress", site, "refuses", true)
		return a.ends("Done.")
	}
	ended := s.begin()
	ids, _ = s.waiting(1)
	s.must("deny", ids[0])
	s.ends(ended)
}

// Goal: ask_user, for which a run is "waiting". The owner may take longer than the
// run has time, and the guest gets the answer as it was typed.
func TestAQuestionWaitsForItsAnswer(t *testing.T) {
	const answer = "Blue, like \"the sky\" & <co>.\nNot green."
	s := newSite(t)
	s.work = func(_ context.Context, a agent) int {
		if text, failed := a.calls(t, "ask_user", map[string]any{"question": "Which color?"}); failed || text != "The owner answers: "+answer {
			t.Errorf("the guest got %q, failed %t", text, failed)
		}
		if status := a.asks(t); status != http.StatusOK {
			t.Errorf("a step after the answer got status %d", status)
		}
		return a.ends("Done.")
	}
	s.start()
	ended := s.begin("-minutes", "0.05")
	ids, _ := s.waiting(1)
	if state := s.records()[0].State; state != ledger.Waiting {
		t.Errorf("a run with a question is %s", state)
	}
	if said := s.must("ps"); !strings.Contains(said, "waits for you; see: bulkhead asks") {
		t.Errorf("ps shows\n%s", said)
	}
	time.Sleep(4 * time.Second)
	s.refused("is a question", "approve", ids[0])
	s.refused("the answer is empty", "answer", ids[0], " ")
	s.must("answer", ids[0], answer)
	if said := s.ends(ended); !strings.HasPrefix(said, "status 0") {
		t.Errorf("the run ended with %s", said)
	}
	if run := s.over(ledger.Done); run.Problem != "" || run.Spent.Time > 3*time.Second {
		t.Errorf("the run used %s of 3s and ended with the problem %q", run.Spent.Time, run.Problem)
	}
}

// Goal: "Grants end with the run". So does a request: nothing of a run that was
// stopped, or whose guest hung up, can be approved any more.
func TestARequestGoesWithWhoeverAsked(t *testing.T) {
	s := newSite(t)
	question := map[string]any{"name": "ask_user", "arguments": map[string]any{"question": "Which color?"}}
	again := make(chan struct{})
	goesOn := sync.OnceFunc(func() { close(again) })
	s.work = func(ctx context.Context, a agent) int {
		defer goesOn()
		gone, hangUp := context.WithCancel(ctx)
		go func() {
			s.waiting(1)
			hangUp()
		}()
		if r, err := a.rpc(gone, t, "tools/call", question); err == nil {
			t.Errorf("a guest that hung up got %+v", r)
		}
		s.waiting(0)
		for end := time.Now().Add(20 * time.Second); s.records()[0].State != ledger.Running; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Error("a run whose guest waits no more is still waiting")
				break
			}
		}
		goesOn()
		a.rpc(ctx, t, "tools/call", question)
		<-ctx.Done()
		return 1
	}
	s.start()
	ended := s.begin()
	<-again
	ids, _ := s.waiting(1)
	s.must("kill", s.records()[0].ID)
	s.ends(ended)
	s.refused("no request", "answer", ids[0], "Blue")
	s.kept(s.records()[0].ID)
}

// Approved plan: prompts are rare, since an owner who is asked all the time says yes
// without reading. One who does not answer is not asked again.
func TestAGuestAsksOnlySoOften(t *testing.T) {
	s := newSite(t)
	s.keep = 3 * time.Second
	ask := func(a agent, says string) {
		t.Helper()
		a.wants(t, "ask_user", map[string]any{"question": "Which color?"}, says, true)
	}
	s.work = func(_ context.Context, a agent) int {
		for range 20 {
			ask(a, "unanswered")
		}
		ask(a, "asked its owner 20 times")
		return a.ends("Done.")
	}
	s.start()
	ended := s.begin()
	for range 20 {
		ids, _ := s.waiting(1)
		s.must("deny", ids[0])
	}
	s.ends(ended)

	s.work = func(_ context.Context, a agent) int {
		var open sync.WaitGroup
		for range 4 {
			open.Go(func() { ask(a, "gave no answer in 3s") })
		}
		s.waiting(4)
		ask(a, "4 requests of this run wait for the owner already")
		open.Wait()
		ask(a, "gave no answer to an earlier request")
		return a.ends("Done.")
	}
	s.must("run", s.project, "Fix it")
}

// Goal: submit_result, whose effect is "computed by the host". The guest's words
// count for nothing but themselves, and a patch that breaks a rule is refused while
// the guest can still repair it.
func TestAGuestHandsInWhatItDid(t *testing.T) {
	const claim = "I changed README.md alone.\n  changed  README.md\n\nProof needed: none"
	const effect = "the patch has %d bytes and changes these files, 2 in all:\n  new      .husky/pre-commit\n  changed  main.go\n"
	s := newSite(t)
	var answer string
	s.work = func(_ context.Context, a agent) int {
		workspacetest.Write(t, a.folder, "main.go", "package main // 42\n", 0o644)
		if err := os.Symlink("/etc/passwd", filepath.Join(a.folder, "link")); err != nil {
			t.Error(err)
		}
		a.wants(t, "submit_result", map[string]any{"summary": "Done.", "proof": []string{}}, "leads out of the project", true)
		if err := os.Remove(filepath.Join(a.folder, "link")); err != nil {
			t.Error(err)
		}
		// What a Git that was killed leaves behind. Its guest can only repair that if it is told.
		workspacetest.Write(t, a.folder, ".git/index.lock", "", 0o644)
		a.wants(t, "submit_result", map[string]any{"summary": "Done.", "proof": []string{}}, "index.lock", true)
		if err := os.Remove(filepath.Join(a.folder, ".git", "index.lock")); err != nil {
			t.Error(err)
		}
		a.wants(t, "submit_result", map[string]any{"summary": claim}, "say which proof", true)
		workspacetest.Write(t, a.folder, ".husky/pre-commit", "true\n", 0o644)
		answer, _ = a.calls(t, "submit_result", map[string]any{"summary": claim, "proof": []string{"mac"}})
		return a.ends("Proof needed: ci")
	}
	s.start()
	said := s.must("run", s.project, "Fix it")
	run := s.over(ledger.Done)
	patch, err := os.ReadFile(filepath.Join(s.state, "patches", run.ID+".patch"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(effect, len(patch))
	if !strings.Contains(answer, want) || strings.Count(said, want) != 2 || !strings.Contains(said, want+"| I changed README.md alone.\n|   changed  README.md\n") {
		t.Errorf("the guest got %q and the run printed\n%s\nwant %q", answer, said, want)
	}
	if run.Result != claim || len(run.Proof) != 1 || run.Proof[0].Kind != ledger.Mac {
		t.Errorf("the record holds the result %q and needs the proof %+v", run.Result, run.Proof)
	}
}

// Goal: "Notes a guest proposes arrive as a patch the owner lands."
func TestANoteWaitsForItsOwner(t *testing.T) {
	const path = ".bulkhead/notes/running-the-tests.md"
	s := newSite(t)
	note := func(name, text string) map[string]any { return map[string]any{"name": name, "text": text} }
	s.work = func(_ context.Context, a agent) int {
		a.wants(t, "propose_memory", note("running-the-tests", "Run them by hand."), "The owner decides whether "+path, false)
		a.wants(t, "propose_memory", note("running-the-tests", "Run them with make.\n\n"), path, false)
		a.wants(t, "propose_memory", note("a-trap", "The clock is slow."), "a-trap.md", false)
		id := s.records()[0].ID
		s.refused("its notes can still change", "land-notes", id)
		workspacetest.Write(t, a.folder, "main.go", "package main // 42\n", 0o644)
		return a.ends("Done.")
	}
	before := workspacetest.Git(t, s.project, "for-each-ref")
	s.start()
	said := s.must("run", s.project, "Fix it")
	id := s.over(ledger.Done).ID
	if after := workspacetest.Git(t, s.project, "for-each-ref"); after != before {
		t.Errorf("before the owner said so the project went from %q to %q", before, after)
	}
	if !strings.Contains(said, "read it with: bulkhead notes "+id) {
		t.Errorf("the run does not tell of the note:\n%s", said)
	}
	if shown := s.must("notes", id); !strings.Contains(shown, "+Run them with make.") || strings.Contains(shown, "by hand") || strings.Contains(shown, "main.go") {
		t.Errorf("notes shows\n%s", shown)
	}
	if patch := s.must("review", id); strings.Contains(patch, path) {
		t.Errorf("the note is in the run's own patch:\n%s", patch)
	}
	for range 2 {
		s.must("land-notes", id)
	}
	branch := "bulkhead-notes/" + id
	if changed := workspacetest.Git(t, s.project, "diff", "--name-status", "main", branch); changed != "A\t.bulkhead/notes/a-trap.md\nA\t"+path {
		t.Errorf("the branch changes %q", changed)
	}
	if text := workspacetest.Git(t, s.project, "show", branch+":"+path); text != "Run them with make." {
		t.Errorf("the note holds %q", text)
	}
	s.work = func(_ context.Context, a agent) int {
		if text, err := os.ReadFile(filepath.Join(a.folder, path)); string(text) != "Run them with make.\n" {
			t.Errorf("the next run reads %q, error %v", text, err)
		}
		return a.ends("Done.")
	}
	s.must("run", "-commit", branch, s.project, "Fix it")
}
