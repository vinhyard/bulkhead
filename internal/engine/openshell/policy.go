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
}

type filesystem struct {
	IncludeWorkdir bool     `json:"include_workdir"`
	ReadOnly       []string `json:"read_only"`
	ReadWrite      []string `json:"read_write"`
}

type rule struct {
	Binaries  []binary   `json:"binaries"`
	Endpoints []endpoint `json:"endpoints"`
}

type binary struct {
	Path string `json:"path"`
}

type endpoint struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Protocol    string `json:"protocol"`
	Enforcement string `json:"enforcement"`
	Access      string `json:"access"`
	// AllowedIPs, when there are any, are the only addresses the host may have.
	AllowedIPs []string `json:"allowed_ips,omitempty"`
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
		p.Network[name] = rule{Binaries: []binary{{"/**"}}, Endpoints: endpoints}
	}
	if n.GatewayPort != 0 {
		add("gateway", endpoint{Host: HostName, Port: n.GatewayPort, Protocol: "rest", Enforcement: enforce, Access: string(engine.Full)})
	}
	var addresses []string
	for _, prefix := range open {
		addresses = append(addresses, prefix.String())
	}
	var allowed []endpoint
	for _, a := range n.Allow {
		allowed = append(allowed, endpoint{Host: a.Host, Port: a.Port, Protocol: "rest", Enforcement: enforce, Access: string(a.Access), AllowedIPs: addresses})
	}
	if len(allowed) > 0 {
		add("allowed", allowed...)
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
// any endpoint is not on enforce or is not one of those in want. A nil want asks
// for the first only.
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
	for _, r := range got.Policy.Network {
		for _, p := range r.Endpoints {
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
