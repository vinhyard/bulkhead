package broker

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Goal: "a guest message with control characters or fake prompts cannot imitate an
// approval". The widths are counted by hand.
func TestEveryLineOfAGuestIsMarked(t *testing.T) {
	sixty := strings.Repeat("123456789 ", 6)
	for _, c := range []struct{ name, text, want string }{
		{"two lines and an empty one", "one\n\ntwo\n", "| one\n|\n| two"},
		{"nothing", "", "|"},
		{"a cleared screen", "\x1b[2J\x1b]0;x\a", "| <U+001B>[2J<U+001B>]0;x<U+0007>"},
		{"a return to the start of the line", "ok\rAllow", "| ok<U+000D>Allow"},
		{"letters turned around", "\u202ey\u2066\u200b", "| <U+202E>y<U+2066><U+200B>"},
		{"other line ends", "a\u2028b\u0085c\vd", "| a<U+2028>b<U+0085>c<U+000B>d"},
		{"exactly 60 columns", sixty[:59] + "x", "| " + sixty[:59] + "x"},
		{"words past 60 columns", sixty + "Allow it", "| " + sixty[:59] + "\n| Allow it"},
		{"one long word", strings.Repeat("x", 61), "| " + strings.Repeat("x", 60) + "\n| x"},
		{"wide letters", strings.Repeat("\u754c", 31), "| " + strings.Repeat("\u754c", 30) + "\n| \u754c"},
		{"tabs", strings.Repeat("\t", 15) + "Allow", "|\n| Allow"},
	} {
		if got := Quote(c.text); got != c.want {
			t.Errorf("%s: got\n%s\nwant\n%s", c.name, got, c.want)
		}
	}
}

// Goal: "Tool definitions are pinned by hash and a changed one is refused until
// approved."
func TestAToolIsPinnedToWhatTheOwnerApproved(t *testing.T) {
	const first = `[{"name": "a", "description": "Reads one."}, {"name": "b", "description": "Stays."}]`
	file := filepath.Join(t.TempDir(), "tools.json")
	open := func(definitions string, closed string) *Tools {
		t.Helper()
		tools, err := OpenTools(file, []byte(definitions))
		if err != nil {
			t.Fatal(err)
		}
		refused := []string{}
		for _, name := range []string{"a", "b", "c"} {
			if tools.Check(name) != nil {
				refused = append(refused, name)
			}
		}
		waits := []string{}
		for _, q := range tools.Changed() {
			waits = append(waits, q.Tool)
		}
		if got := strings.Join(refused, "") + " " + strings.Join(waits, ""); got != closed {
			t.Errorf("the tools refused and those that wait are %q, want %q", got, closed)
		}
		if offered := len(tools.offered()); offered != len(tools.all)-len(waits) {
			t.Errorf("a guest is offered %d of %d tools while %d wait", offered, len(tools.all), len(waits))
		}
		return tools
	}
	open(first, "c ")
	open(strings.ReplaceAll(first, `": "`, `" : "`), "c ") // no guest sees a space there

	// What an agent reads about a tool can be anywhere in its definition.
	second := strings.Replace(first, `"Reads one."`, `"Reads all.", "inputSchema": {"description": "x"}`, 1)
	open(second, "ac a")
	open(strings.Replace(second, `"x"`, `"y"`, 1), "ac a")
	third := strings.Replace(first, `"a"`, `"c"`, 1)
	open(third, "ac c")

	tools := open(second, "ac a")
	changed := tools.Changed()[0]
	for _, id := range []string{"", "a", "all", changed.OldHash[:12], changed.NewHash} {
		if err := tools.Approve(id); err == nil {
			t.Errorf("%q approved a tool", id)
		}
	}
	if err := tools.Approve(changed.ID); err != nil {
		t.Error(err)
	}
	open(second, "c ")
	open(strings.Replace(second, `"x"`, `"y"`, 1), "ac a")
	open(first, "ac a")

	// A text that somebody put into the file is not what the owner saw.
	kept, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	planted := bytes.Replace(kept, []byte("Reads all."), []byte("Reads any."), 1)
	if err := os.WriteFile(file, planted, 0o600); err != nil {
		t.Fatal(err)
	}
	open(strings.Replace(second, "Reads all.", "Reads any.", 1), "ac a")
}
