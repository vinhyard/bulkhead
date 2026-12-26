package openshell

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/public"
)

// policy is a guest's limits in OpenShell's own format. OpenShell reads YAML, of
// which JSON is a part.
type policy struct {
	Version    int             `json:"version"`
	Filesystem filesystem      `json:"filesystem_policy"`
	Network    map[string]rule `json:"network_policies"`
	Middleware map[string]hook `json:"network_middlewares,omitempty"`
}

type filesystem struct {
	IncludeWorkdir bool     `json:"include_workdir"`
	ReadOnly       []string `json:"read_only"`
	ReadWrite      []string `json:"read_write"`
}

type rule struct {
	Binaries  []program  `json:"binaries"`
	Endpoints []endpoint `json:"endpoints"`
}

type program struct {
	Path string `json:"path"`
}

type endpoint struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Protocol    string `json:"protocol"`
	Enforcement string `json:"enforcement"`
	// Either Access or Rules says which requests pass. Access read-only would not
	// do for a website: OpenShell counts OPTIONS to it.
	Access string    `json:"access,omitempty"`
	Rules  []allowed `json:"rules,omitempty"`
	// AllowedIPs, when there are any, are the only addresses the host may have.
	AllowedIPs []string `json:"allowed_ips,omitempty"`
}

type allowed struct {
	Allow request `json:"allow"`
}

type request struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// hook has OpenShell ask a program about every request to some hosts that its
// rules let through.
type hook struct {
	Middleware string `json:"middleware"`
	OnError    string `json:"on_error"`
	Endpoints  struct {
		Include []string `json:"include"`
	} `json:"endpoints"`
}

// enforce makes OpenShell block what a policy does not allow. Its default,
// audit, only logs it: in the measurement a denied request went through.
const enforce = "enforce"

// newPolicy turns valid limits into a policy.
//
// OpenShell connects to a host named in full also when the name resolves to a
// private address, such as the Mac's own. So every allowed host is held to
// public addresses. The gateway's host is OpenShell's own name for the Mac, and
// is not looked up.
func newPolicy(n engine.Network, open []netip.Prefix) policy {
	p := policy{Version: 1, Network: map[string]rule{}, Filesystem: filesystem{IncludeWorkdir: true,
		ReadOnly:  []string{"/bin", "/usr", "/lib", "/etc", "/proc", "/dev/urandom", "/opt", "/var/log"},
		ReadWrite: []string{"/tmp", "/dev/null"}}}
	add := func(name string, endpoints ...endpoint) {
		p.Network[name] = rule{Binaries: []program{{"/**"}}, Endpoints: endpoints}
	}
	if n.GatewayPort != 0 {
		add("gateway", endpoint{Host: HostName, Port: n.GatewayPort, Protocol: "rest", Enforcement: enforce, Access: "full"})
	}
	var addresses []string
	for _, prefix := range open {
		addresses = append(addresses, prefix.String())
	}
	var sites []endpoint
	asked := hook{Middleware: gateName, OnError: "fail_closed"}
	for _, a := range n.Allow {
		// Two stars match every path; an action's path holds no pattern.
		rules := []allowed{{request{"GET", "**"}}, {request{"HEAD", "**"}}}
		for _, action := range a.Actions {
			rules = append(rules, allowed{request(action)})
		}
		sites = append(sites, endpoint{Host: a.Host, Port: a.Port, Protocol: "rest", Enforcement: enforce, Rules: rules, AllowedIPs: addresses})
		asked.Endpoints.Include = append(asked.Endpoints.Include, a.Host)
	}
	if len(sites) > 0 {
		add("allowed", sites...)
		p.Middleware = map[string]hook{gateName: asked}
	}
	return p
}

// write writes the policy for a guest to a file and returns it.
func (e *Engine) write(name string, n engine.Network) (policy, string, error) {
	open, err := public.Ranges()
	if err != nil {
		return policy{}, "", err
	}
	p := newPolicy(n, open)
	data, err := json.Marshal(p)
	if err != nil {
		return policy{}, "", err
	}
	file := e.path("policy-" + name + ".yaml")
	return p, file, os.WriteFile(file, data, 0o600)
}

// enforced reads back the policy that OpenShell applies to a guest, and fails if
// any endpoint is not on enforce, if the gate is not asked about a website, or if
// the limits are not those in want. A nil want leaves out the last.
func (e *Engine) enforced(ctx context.Context, name string, want *policy) error {
	out, err := e.command(ctx, "openshell", "policy", "get", name, "--full", "-o", "json")
	if err != nil {
		return err
	}
	var got struct {
		Status string
		Policy policy
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return fmt.Errorf("read the limits of %s back: %w", name, err)
	}
	gated := got.Policy.Middleware[gateName]
	for _, r := range got.Policy.Network {
		for _, p := range r.Endpoints {
			if p.Host != HostName && (gated.Middleware != gateName || gated.OnError != "fail_closed" || !slices.Contains(gated.Endpoints.Include, p.Host)) {
				return fmt.Errorf("OpenShell would not ask Bulkhead about what %s requests from %s", name, p.Host)
			}
			if p.Enforcement != enforce {
				return fmt.Errorf("OpenShell would not block what %s may not do at %s:%d: the endpoint is on %q, not %q", name, p.Host, p.Port, p.Enforcement, enforce)
			}
		}
	}
	if want != nil && !reflect.DeepEqual(endpoints(got.Policy), endpoints(*want)) {
		return fmt.Errorf("OpenShell did not take the limits of %s as they were given", name)
	}
	return nil
}

// endpoints lists a policy's endpoints in a fixed order, each with the rule it
// is in: the binaries of a rule decide who may use it.
func endpoints(p policy) []string {
	all := []string{}
	for name, r := range p.Network {
		for _, one := range r.Endpoints {
			one.AllowedIPs = slices.Sorted(slices.Values(one.AllowedIPs))
			all = append(all, fmt.Sprintf("%s %v %+v", name, r.Binaries, one))
		}
	}
	slices.SortFunc(all, strings.Compare)
	return all
}
