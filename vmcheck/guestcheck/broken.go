package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// shell is the openshell program of an engine that is open on dir, past the
// engine.
type shell struct{ dir string }

func (s shell) command(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, filepath.Join(s.dir, "bin", "openshell"), args...)
	c.Env = []string{"HOME=" + s.dir, "PATH=/usr/bin:/bin", "NO_COLOR=1", "OPENSHELL_TELEMETRY_ENABLED=false",
		"XDG_CONFIG_HOME=" + s.dir + "/config", "XDG_STATE_HOME=" + s.dir + "/state", "XDG_DATA_HOME=" + s.dir + "/data"}
	return c
}

// endpoint is one of OpenShell's own, with whatever a check wants in it.
type endpoint struct {
	Host        string   `json:"host"`
	Port        int      `json:"port"`
	Protocol    string   `json:"protocol"`
	Enforcement string   `json:"enforcement"`
	Access      string   `json:"access"`
	AllowedIPs  []string `json:"allowed_ips,omitempty"`
}

func to(host string, port int, addresses ...string) endpoint {
	return endpoint{host, port, "rest", "enforce", "full", addresses}
}

// open gives a guest a policy that the engine would refuse or never write.
func (s shell) open(ctx context.Context, guest string, endpoints ...endpoint) error {
	policy, err := json.Marshal(map[string]any{"version": 1,
		"filesystem_policy": map[string]any{"include_workdir": true,
			"read_only":  []string{"/bin", "/usr", "/lib", "/etc", "/proc", "/dev/urandom", "/opt", "/var/log"},
			"read_write": []string{"/tmp", "/dev/null"}},
		"network_policies": map[string]any{"open": map[string]any{
			"binaries": []map[string]string{{"path": "/**"}}, "endpoints": endpoints}}})
	if err != nil {
		return err
	}
	file := filepath.Join(s.dir, "opened.yaml")
	if err := os.WriteFile(file, policy, 0o600); err != nil {
		return err
	}
	if said, err := s.command(ctx, "policy", "set", guest, "--policy", file, "--wait").CombinedOutput(); err != nil {
		return fmt.Errorf("open the wall of %s: %w: %s", guest, err, said)
	}
	return nil
}

// spoil breaks an engine in the named way; see guest.py and life.py for what
// each is for.
func spoil(e engine.Engine, dir, how string) (engine.Engine, error) {
	switch how {
	case "nothing":
		return e, nil
	case "leak":
		return leaky{e, shell{dir}}, nil
	case "interface", "forwarding":
		return withInterface{e}, nil
	case "driver":
		return e, lie(dir, "gateway info", "openshell-driver-vm", "openshell-driver-docker")
	case "audit":
		return e, lie(dir, "policy get", `"enforce"`, `"audit"`)
	case "unsaved":
		return e, unsaved(dir)
	case "ungated":
		return e, lie(dir, "policy get", `"fail_closed"`, `"fail_open"`)
	}
	return nil, errors.New("no way to break an engine is called " + how)
}

// withInterface says that its guests have a network interface.
type withInterface struct{ engine.Engine }

func (withInterface) HasInterface() bool { return true }

// leaky opens one more port of the Mac to a guest, for real, just before
// Bulkhead checks the guest from inside: the port that check listens on.
type leaky struct {
	engine.Engine
	shell shell
}

func (l leaky) Exec(ctx context.Context, guest string, c engine.Command) (int, error) {
	// The wall check's last two arguments are the gateway's port and the other.
	if n := len(c.Args); n > 2 && c.Args[0] == "python3" {
		gateway, err := strconv.Atoi(c.Args[n-2])
		if err != nil {
			return 0, err
		}
		other, err := strconv.Atoi(c.Args[n-1])
		if err != nil {
			return 0, err
		}
		if err := l.shell.open(ctx, guest, to(l.HostName(), gateway), to(l.HostName(), other)); err != nil {
			return 0, err
		}
	}
	return l.Engine.Exec(ctx, guest, c)
}

// lie changes one word in what the openshell program answers to one question.
func lie(dir, question, word, other string) error {
	return instead(dir, question, fmt.Sprintf(`"$real" "$@" | sed 's/%s/%s/g'; exit`, word, other))
}

// unsaved has OpenShell stop a guest without saving its files: the program that
// would tell the guest to does nothing and dies during the stop, and OpenShell
// ends the VM all the same. If it were gone before, OpenShell would refuse to stop.
// The stop fails when there is no such program: then nothing would be forced.
func unsaved(dir string) error {
	signal := func(name string) string {
		return fmt.Sprintf("/usr/bin/pkill -%s -f '%s/os/.*/openshell-supervisor'", name, dir)
	}
	return instead(dir, "sandbox stop", signal("STOP")+" || exit 1\n{ sleep 1; "+signal("KILL")+"; } >/dev/null 2>&1 &")
}

// instead has the openshell program run a line of shell first when it is called
// with these two words.
func instead(dir, words, line string) error {
	program := filepath.Join(dir, "bin", "openshell")
	if err := os.Rename(program, program+"-real"); err != nil {
		return err
	}
	script := fmt.Sprintf("#!/bin/sh\nreal='%s-real'\nif [ \"$1 $2\" = '%s' ]; then\n%s\nfi\nexec \"$real\" \"$@\"\n", program, words, line)
	return os.WriteFile(program, []byte(script), 0o700)
}
