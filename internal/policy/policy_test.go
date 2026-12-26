package policy

import (
	"errors"
	"fmt"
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
		{"all three together", Rules{Profile: Fetch, Approved: []string{"POST example.org/issues"}}, "those three together need -profile attended"},
		{"an action in sealed", Rules{Profile: Sealed, Approved: []string{"POST example.org/issues"}}, "the profile sealed takes no approvals"},
		{"a website in fetch", Rules{Profile: Fetch, Approved: []string{"example.org"}}, "the profile fetch takes no approvals"},
		{"open", Rules{Profile: "open"}, `there is no profile "open"`},
		{"no profile", Rules{}, `there is no profile ""`},
		{"an action without a method", Rules{Profile: Attended, Approved: []string{" example.org/new"}}, "names no method"},
		{"an address with a scheme", Rules{Profile: Attended, Approved: []string{"https://example.org"}}, "name a website as example.com"},
	} {
		if _, err := c.rules.Network([]string{"docs.example.com"}, 18080); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: got %v, want a refusal with %q", c.name, err, c.says)
		}
	}
}

// Goal: "an approval opens only that site for that run". A sealed run that got one
// site must not get the allowlist too, not even as a profile that sounds narrower.
func TestAnApprovalOpensNothingElse(t *testing.T) {
	for _, c := range []struct {
		profile Profile
		opens   string // with approvals for two sites, one of them for an action
		narrow  bool   // whether the guest may then go to fetch by itself
	}{
		{Sealed, "a.example.org [] b.example.org [{POST /new}]", false},
		{Fetch, "a.example.org [] b.example.org [{POST /new}] docs.example.com []", true},
		{Attended, "a.example.org [] b.example.org [{POST /new}] docs.example.com []", true},
	} {
		rules := Rules{Profile: c.profile}.Grant("a.example.org").Grant("POST b.example.org/new").Grant("a.example.org")
		limits, err := rules.Network([]string{"docs.example.com"}, 18080)
		if err != nil {
			t.Fatal(err)
		}
		var opens []string
		for _, site := range limits.Allow {
			opens = append(opens, fmt.Sprint(site.Host, " ", site.Actions))
		}
		if got := strings.Join(opens, " "); got != c.opens {
			t.Errorf("a run on %s reaches %s, want %s", c.profile, got, c.opens)
		}
		if _, err := rules.Narrow(Fetch); (err == nil) != c.narrow {
			t.Errorf("a run on %s that goes to fetch: got %v, want it to work %t", c.profile, err, c.narrow)
		}
		if sealed, err := rules.Narrow(Sealed); err != nil || len(sealed.Approved) > 0 {
			t.Errorf("a run on %s that seals itself has %+v, error %v", c.profile, sealed, err)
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
