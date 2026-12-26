package policy

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Goal: a run that combines strangers' words, private data and a way to act
// outside "without attended is refused at start", and "open is left out". The
// table in package daemon's tests shows what each profile lets through.
func TestTheseRulesAreRefused(t *testing.T) {
	for _, c := range []struct {
		name  string
		rules Rules
		says  string
	}{
		{"all three together", Rules{Fetch, []string{"POST example.org/issues"}}, "those three together need -profile attended"},
		{"an action in sealed", Rules{Sealed, []string{"POST example.org/issues"}}, "the profile sealed takes no approvals"},
		{"a website in fetch", Rules{Fetch, []string{"example.org"}}, "the profile fetch takes no approvals"},
		{"open", Rules{Profile: "open"}, `there is no profile "open"`},
		{"no profile", Rules{}, `there is no profile ""`},
		{"an address with a scheme", Rules{Attended, []string{"https://example.org"}}, "name a website as example.com"},
	} {
		if _, err := c.rules.Network([]string{"docs.example.com"}, 18080); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: got %v, want a refusal with %q", c.name, err, c.says)
		}
	}
}

// Goal: "a short allowlist", which is the owner's to change.
func TestTheOwnersAllowlistReplacesTheDefault(t *testing.T) {
	state := t.TempDir()
	for _, c := range []struct {
		name, file string
		want       []string
		says       string
	}{
		{"comments and empty lines", "# reading\ndocs.example.com # manuals\n\nexample.org\n", []string{"docs.example.com", "example.org"}, ""},
		{"nothing", "", nil, ""},
		{"an address", "https://example.org/\n", nil, `"https://example.org/" is not the name of a website`},
	} {
		if err := os.WriteFile(filepath.Join(state, "allowlist"), []byte(c.file), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := Allowlist(state)
		if !slices.Equal(got, c.want) || (err != nil) != (c.says != "") || err != nil && !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: got %q and %v, want %q and %q", c.name, got, err, c.want, c.says)
		}
	}
	got, err := Allowlist(t.TempDir())
	if err != nil || !slices.Contains(got, "pypi.org") {
		t.Fatalf("without a file: got %q and %v, want the default", got, err)
	}
	limits, err := Rules{Profile: Fetch}.Network(got, 18080)
	if err == nil {
		err = limits.Validate("host.example.internal")
	}
	if err != nil {
		t.Errorf("no engine takes the default list: %v", err)
	}
}
