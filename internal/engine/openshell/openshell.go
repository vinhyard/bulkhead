// Package openshell runs guests with OpenShell, whose VMs have no network
// interface: every connection leaves through a program on the Mac that enforces
// the guest's limits.
//
// Bulkhead is made for one release, 0.1.12. Releases after it ship no VM driver
// for macOS, so a newer version is a new measurement (see vmcheck), never only a
// new number in VERSION.
//
// The engine drives the openshell program, not its network interface, so it
// needs no client library.
package openshell

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/fetch"
)

// VERSION and SHA256SUMS are plain files because vmcheck/run.py reads them too.
//
//go:embed VERSION
var version string

// Version is the OpenShell release Bulkhead is made for.
var Version = strings.TrimSpace(version)

//go:embed SHA256SUMS
var sums string

// HostName is the name guests use for the Mac.
const HostName = "host.openshell.internal"

// OpenShell makes and checks guest disks with these programs.
const diskTools = "/opt/homebrew/opt/e2fsprogs/sbin"

// maxStateDir keeps the driver's socket, StateDir/os/run/xxxxxx/driver.sock,
// within the 103 bytes macOS allows for one.
const maxStateDir = 103 - len("/os/run/xxxxxx/driver.sock")

// The boot image is OpenShell's own choice for starting a VM, here fixed by its
// digest. A guest's files come from Spec.Image instead, a file on the Mac, which
// OpenShell takes only with allow_driver_config. Folders of the Mac could be
// mounted into a guest only with enable_bind_mounts, which stays off.
const config = `[openshell]
version = 2
[openshell.gateway]
compute_driver = "vm"
bind_address = "127.0.0.1:%[2]d"
driver_dir = %[3]q
log_level = "warn"
guest_tls_ca = %[4]q
[openshell.gateway.tls]
cert_path = %[5]q
key_path = %[6]q
client_ca_path = %[4]q
[openshell.gateway.mtls_auth]
enabled = true
[openshell.gateway.gateway_jwt]
signing_key_path = %[7]q
public_key_path = %[8]q
kid_path = %[9]q
gateway_id = "bulkhead"
[openshell.drivers.vm]
default_image = "nvcr.io/nvidia/base/ubuntu@sha256:83f1b064a50512287718d82b40a56aa22f8bf79d3031aa966cc82ae863bfa01d"
grpc_endpoint = "https://127.0.0.1:%[2]d"
state_dir = %[1]q
overlay_disk_mib = 12288
allow_driver_config = true
[[openshell.supervisor.middleware]]
name = "%[11]s"
grpc_endpoint = "https://127.0.0.1:%[10]d"
tls_ca_cert_path = %[4]q
max_payload_bytes = 0
timeout = "5s"
binding_policy = "exact"
bindings = ["http_request_pre_credentials"]
`

// Engine is OpenShell on this Mac.
type Engine struct {
	dir     string
	env     []string
	gateway *exec.Cmd
	exited  chan struct{} // closed when the gateway has ended
	keeper  *exec.Cmd
	pipe    io.Closer // the keeper acts when this closes
	gate    *gate
	watch   func(engine.Traffic) error

	mu        sync.Mutex // held while a guest is made, started, stopped or changed
	followers map[string][]*follower
	// boots holds, for each guest this engine saw running, a channel that is
	// closed once Stop, Delete or Close begins to end it.
	bootsMu sync.Mutex
	boots   map[string]chan struct{}
}

// Open installs the pinned OpenShell into the state folder, starts it and checks
// that it is what Bulkhead relies on. The first time takes a download.
func Open(ctx context.Context, options engine.Options) (engine.Engine, error) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return nil, errors.New("OpenShell's VMs need a Mac with Apple silicon")
	}
	if _, err := os.Stat(filepath.Join(diskTools, "mke2fs")); err != nil {
		return nil, errors.New("OpenShell needs mke2fs; install it with: brew install e2fsprogs")
	}
	if err := os.MkdirAll(options.StateDir, 0o700); err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(options.StateDir)
	if err == nil {
		// Processes left by a killed daemon are found by this path.
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return nil, err
	}
	if len(dir) > maxStateDir {
		return nil, fmt.Errorf("the engine's folder %s is over %d bytes long, and macOS cannot make OpenShell's socket in it; use a state folder with a shorter path", dir, maxStateDir)
	}
	e := &Engine{dir: dir, boots: map[string]chan struct{}{}, watch: options.Watch, followers: map[string][]*follower{}}
	e.env = []string{"HOME=" + dir, "PATH=" + strings.Join([]string{e.path("bin"), diskTools, "/usr/bin:/bin:/usr/sbin:/sbin"}, ":"),
		"OPENSHELL_TELEMETRY_ENABLED=false", "NO_COLOR=1",
		"XDG_CONFIG_HOME=" + e.path("config"), "XDG_STATE_HOME=" + e.path("state"), "XDG_DATA_HOME=" + e.path("data")}
	if err := e.sweep(); err != nil {
		return nil, err
	}
	if err := e.install(ctx); err != nil {
		return nil, err
	}
	if err := e.start(ctx); err != nil {
		return nil, errors.Join(err, e.end())
	}
	if err := e.preflight(ctx); err != nil {
		return nil, errors.Join(err, e.Close())
	}
	return e, nil
}

func (e *Engine) path(parts ...string) string {
	return filepath.Join(append([]string{e.dir}, parts...)...)
}

// sweep ends what a killed daemon left running if its keeper was killed too. Two
// daemons cannot share a state folder, so nothing here belongs to a live one.
func (e *Engine) sweep() error {
	for try := 0; ; try++ {
		out, err := exec.Command("/bin/ps", "-axo", "pid=,command=").Output()
		if err != nil {
			return fmt.Errorf("list processes: %w", err)
		}
		left := 0
		for line := range strings.Lines(string(out)) {
			number, command, _ := strings.Cut(strings.TrimSpace(line), " ")
			pid, err := strconv.Atoi(number)
			if err != nil || !strings.HasPrefix(strings.TrimSpace(command), e.dir+"/") {
				continue
			}
			left++
			syscall.Kill(pid, syscall.SIGKILL)
		}
		if left == 0 {
			return nil
		}
		if try == 50 {
			return fmt.Errorf("%d programs of an earlier daemon do not end", left)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// install unpacks the pinned programs. It does so at every start, so nothing
// that changed them in between lasts.
func (e *Engine) install(ctx context.Context) error {
	if err := errors.Join(os.RemoveAll(e.path("bin")), os.MkdirAll(e.path("bin"), 0o700), os.MkdirAll(e.path("downloads"), 0o700)); err != nil {
		return err
	}
	for line := range strings.Lines(sums) {
		sum, name, _ := strings.Cut(strings.TrimSpace(line), "  ")
		file := e.path("downloads", name)
		url := "https://github.com/ai-openshell/openshell/releases/download/v" + Version + "/" + name
		if err := fetch.File(ctx, url, nil, sum, 1<<30, file); err != nil {
			return err
		}
		if err := unpack(file, e.path("bin")); err != nil {
			return fmt.Errorf("unpack %s: %w", name, err)
		}
	}
	return nil
}

func unpack(file, to string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	unzipped, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	for t := tar.NewReader(unzipped); ; {
		h, err := t.Next()
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		out, err := os.OpenFile(filepath.Join(to, filepath.Base(h.Name)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, t)
		if err := errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
}

// start starts OpenShell's own gateway, which starts its VM driver, and the
// keeper that ends both if this program is killed.
func (e *Engine) start(ctx context.Context) error {
	port, err := freePort()
	if err != nil {
		return err
	}
	tls := func(parts ...string) string { return e.path(append([]string{"tls"}, parts...)...) }
	// A guest made earlier still trusts these certificates, so they are kept.
	if _, err := os.Stat(tls()); err != nil {
		if err := os.RemoveAll(tls() + ".new"); err != nil {
			return err
		}
		if _, err := e.command(ctx, "openshell-gateway", "generate-certs", "--output-dir", tls()+".new", "--server-san", HostName, "--server-san", "127.0.0.1"); err != nil {
			return err
		}
		if err := os.Rename(tls()+".new", tls()); err != nil {
			return err
		}
	}
	// OpenShell starts only once the gate answers.
	if e.gate, err = openGate(tls("server", "tls.crt"), tls("server", "tls.key"), e.watch); err != nil {
		return err
	}
	text := fmt.Sprintf(config, e.path("os"), port, e.path("bin"), tls("ca.crt"), tls("server", "tls.crt"), tls("server", "tls.key"),
		tls("jwt", "signing.pem"), tls("jwt", "public.pem"), tls("jwt", "kid"), e.gate.port, gateName)
	if err := os.WriteFile(e.path("gateway.toml"), []byte(text), 0o600); err != nil {
		return err
	}
	// It starts empty at every start, or it would grow for good.
	log, err := os.OpenFile(e.path("gateway.log"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	e.gateway = exec.Command(e.path("bin", "openshell-gateway"), "--config", e.path("gateway.toml"), "--db-url", "sqlite:"+e.path("gateway.db")+"?mode=rwc")
	e.gateway.Env, e.gateway.Dir, e.gateway.Stdout, e.gateway.Stderr = e.env, e.dir, log, log
	// OpenShell keeps its driver and its VMs in the gateway's process group.
	e.gateway.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := e.gateway.Start(); err != nil {
		e.gateway = nil
		return err
	}
	e.exited = make(chan struct{})
	go func() {
		e.gateway.Wait()
		close(e.exited)
	}()
	if err := e.keep(); err != nil {
		return err
	}
	if err := e.signIn(ctx, port); err != nil {
		return err
	}
	limit := time.After(30 * time.Second)
	for {
		_, err := e.command(ctx, "openshell", "gateway", "info", "-o", "json")
		if err == nil {
			// Refusals can be read only from the JSON lines of a guest's log.
			_, err := e.command(ctx, "openshell", "settings", "set", "--global", "--key", "ocsf_json_enabled", "--value", "true", "--yes")
			return err
		}
		select {
		case <-e.exited:
			return fmt.Errorf("OpenShell ended while it started; see %s", e.path("gateway.log"))
		case <-limit:
			return fmt.Errorf("OpenShell did not start in 30 seconds: %w", err)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	return l.Addr().(*net.TCPAddr).Port, l.Close()
}

// keep starts the keeper: a shell that waits for the end of its input, which
// comes when this program ends in any way, also by a kill no program can catch.
// Then it ends OpenShell's process group and every VM in it.
func (e *Engine) keep() error {
	e.keeper = exec.Command("/bin/sh", "-c", `read -r _; kill -TERM -- "-$GROUP"; sleep 2; kill -KILL -- "-$GROUP"`)
	e.keeper.Env = []string{"PATH=/usr/bin:/bin", "GROUP=" + strconv.Itoa(e.gateway.Process.Pid)}
	// A group of its own: an interrupt at the terminal must not end it.
	e.keeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pipe, err := e.keeper.StdinPipe()
	if err != nil {
		e.keeper = nil
		return err
	}
	if err := e.keeper.Start(); err != nil {
		e.keeper = nil
		return err
	}
	e.pipe = pipe
	return nil
}

// signIn tells the openshell program where the gateway is and which certificate
// to show it.
func (e *Engine) signIn(ctx context.Context, port int) error {
	own := e.path("config", "openshell", "gateways", "bulkhead", "mtls")
	if err := errors.Join(os.RemoveAll(e.path("config")), os.MkdirAll(own, 0o700)); err != nil {
		return err
	}
	for _, name := range []string{"client/tls.crt", "client/tls.key", "ca.crt"} {
		data, err := os.ReadFile(e.path("tls", name))
		if err == nil {
			err = os.WriteFile(filepath.Join(own, filepath.Base(name)), data, 0o600)
		}
		if err != nil {
			return err
		}
	}
	_, err := e.command(ctx, "openshell", "gateway", "add", "--local", "--name", "bulkhead", "https://127.0.0.1:"+strconv.Itoa(port))
	return err
}

// end ends every program the engine started.
func (e *Engine) end() error {
	if e.gate != nil {
		defer e.gate.close()
	}
	if e.gateway == nil {
		return nil
	}
	e.gateway.Process.Signal(syscall.SIGTERM)
	select {
	case <-e.exited:
	case <-time.After(10 * time.Second):
	}
	// The keeper goes first: once the group is gone its number may be used again.
	if e.keeper != nil {
		e.keeper.Process.Kill()
		e.keeper.Wait()
		e.pipe.Close()
	}
	syscall.Kill(-e.gateway.Process.Pid, syscall.SIGKILL)
	<-e.exited
	return e.sweep()
}

// preflight refuses an OpenShell that is not the one that was measured: another
// version, or guests that are containers and not VMs.
func (e *Engine) preflight(ctx context.Context) error {
	out, err := e.command(ctx, "openshell", "gateway", "info", "-o", "json")
	if err != nil {
		return err
	}
	var info struct {
		Version string
		Drivers []struct {
			Name         string
			Capabilities struct {
				Driver string `json:"driver_name"`
			}
		} `json:"compute_drivers"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return fmt.Errorf("read what OpenShell says about itself: %w", err)
	}
	if info.Version != Version {
		return fmt.Errorf("OpenShell says it is version %q, not %s", info.Version, Version)
	}
	if len(info.Drivers) != 1 || info.Drivers[0].Name != "vm" || info.Drivers[0].Capabilities.Driver != "openshell-driver-vm" {
		return fmt.Errorf("OpenShell must run guests with its vm driver and no other; it says %+v", info.Drivers)
	}
	return nil
}

// command runs one of OpenShell's programs and returns what it printed.
func (e *Engine) command(ctx context.Context, name string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, e.path("bin", name), args...)
	c.Env, c.Dir = e.env, e.dir
	// Whatever holds the program's output open must not hold up Bulkhead.
	c.WaitDelay = 5 * time.Second
	var out, said bytes.Buffer
	c.Stdout, c.Stderr = &out, &said
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args[:min(2, len(args))], " "), err, brief(said.String()))
	}
	return out.Bytes(), nil
}

// brief puts the end of a program's complaint on one line.
func brief(said string) string {
	var words []string
	for lines := bufio.NewScanner(strings.NewReader(said)); lines.Scan(); {
		words = append(words, strings.Fields(strings.Trim(lines.Text(), " │×"))...)
	}
	line := strings.Join(words, " ")
	return line[max(0, len(line)-1000):]
}
