package policy

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// Profile names what a run may reach.
type Profile string

const (
	// Sealed reaches the model and nothing else.
	Sealed Profile = "sealed"
	// Fetch may also read from the websites on the allowlist.
	Fetch Profile = "fetch"
	// Attended may also do what the owner approved for this run.
	Attended Profile = "attended"
)

// profiles go from the least to the most: each allows all that those before it
// do. There is none that allows everything.
var profiles = []Profile{Sealed, Fetch, Attended}

// ErrRefused means that no profile allows what was asked.
var ErrRefused = errors.New("refused")

// Rules are what one run may do. They end with it.
type Rules struct {
	Profile Profile `json:"profile"`
	// Approved are the websites and actions the owner approved for this run, each
	// as "example.com" or as "POST example.com/exact/path".
	Approved []string `json:"approved,omitempty"`
	// NoList keeps the allowlist closed on the profile attended: this run was sealed,
	// and the owner approved no more than Approved.
	NoList bool `json:"no_list,omitempty"`
}

// DefaultAllowlist is what fetch may read without a list of the owner's. A site
// that asks other sites for whoever comes by, as Go's module proxy does, is not
// here: it would pass on to a stranger what a request's address says.
var DefaultAllowlist = []string{"developer.mozilla.org", "docs.python.org", "files.pythonhosted.org",
	"index.crates.io", "pypi.org", "registry.npmjs.org", "static.crates.io"}

// ReadsList reports whether a run with these rules may read the allowlist.
func (r Rules) ReadsList() bool { return r.Profile != Sealed && !r.NoList }

// Grant returns the rules with one more approval of the owner's, which opens
// nothing else.
func (r Rules) Grant(approval string) Rules {
	to := Rules{Profile: Attended, Approved: slices.Clone(r.Approved), NoList: !r.ReadsList()}
	if !slices.Contains(to.Approved, approval) {
		to.Approved = append(to.Approved, approval)
	}
	return to
}

// Allowlist reads the owner's list, a name on each line, from the state folder.
// Without that file it is DefaultAllowlist.
func Allowlist(state string) ([]string, error) {
	file := filepath.Join(state, "allowlist")
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return DefaultAllowlist, nil
	} else if err != nil {
		return nil, err
	}
	list := []string{}
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if strings.ContainsAny(line, " /:") {
			return nil, fmt.Errorf("%s: %q is not the name of a website", file, line)
		}
		list = append(list, line)
	}
	return list, nil
}

// approval reads one of Rules.Approved. The action is empty for a website.
func approval(text string) (host string, action engine.Action, err error) {
	method, where, acts := strings.Cut(text, " ")
	if !acts {
		if strings.ContainsAny(text, "/:") {
			return "", action, fmt.Errorf("%w: %q: name a website as example.com, or an action as \"POST example.com/exact/path\"", ErrRefused, text)
		}
		return text, action, nil
	}
	if method == "" {
		return "", action, fmt.Errorf("%w: %q names no method, such as POST", ErrRefused, text)
	}
	host, path, _ := strings.Cut(where, "/")
	return host, engine.Action{Method: method, Path: "/" + path}, nil
}

// Network returns the limits for a run with these rules. It refuses a run that
// would hold all three of what makes an attack: words of strangers, data of the
// owner's and a way to act outside, unless the owner approved each act.
func (r Rules) Network(allowlist []string, gatewayPort int) (engine.Network, error) {
	limits := engine.Network{GatewayPort: gatewayPort}
	if !slices.Contains(profiles, r.Profile) {
		return limits, fmt.Errorf("%w: there is no profile %q; use sealed, fetch or attended", ErrRefused, r.Profile)
	}
	sites, acts := map[string][]engine.Action{}, false
	if r.ReadsList() {
		for _, host := range allowlist {
			sites[host] = nil
		}
	}
	for _, text := range r.Approved {
		host, action, err := approval(text)
		if err != nil {
			return limits, err
		}
		sites[host] = slices.Clone(sites[host])
		if action.Method != "" {
			acts = true
			sites[host] = append(sites[host], action)
		}
	}
	// Every run holds the project, which is the owner's data.
	switch {
	case r.Profile == Attended:
	case acts && r.Profile == Fetch:
		return limits, fmt.Errorf("%w: this run would read websites, hold your project and act outside, and those three together need -profile attended", ErrRefused)
	case len(r.Approved) > 0:
		return limits, fmt.Errorf("%w: the profile %s takes no approvals; use -profile attended", ErrRefused, r.Profile)
	}
	for _, host := range slices.Sorted(maps.Keys(sites)) {
		limits.Allow = append(limits.Allow, engine.Endpoint{Host: host, Port: 443, Actions: sites[host]})
	}
	return limits, nil
}

// Narrow returns the rules on a profile that allows no more, which takes nobody's
// approval. What was approved goes with the profile attended.
func (r Rules) Narrow(to Profile) (Rules, error) {
	if !slices.Contains(profiles, to) {
		return r, fmt.Errorf("%w: there is no profile %q", ErrRefused, to)
	}
	if slices.Index(profiles, to) > slices.Index(profiles, r.Profile) {
		return r, fmt.Errorf("%w: only the owner can widen this run from %s to %s, on the Mac", ErrRefused, r.Profile, to)
	}
	if to == r.Profile {
		return r, nil
	}
	if to != Sealed && r.NoList {
		return r, fmt.Errorf("%w: only the owner can let this run read the allowlist, on the Mac", ErrRefused)
	}
	return Rules{Profile: to}, nil
}
