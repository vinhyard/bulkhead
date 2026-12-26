package openshell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// HostName implements engine.Engine.
func (e *Engine) HostName() string { return HostName }

// HasInterface implements engine.Engine. An OpenShell VM has none, so nothing
// the Mac forwards between networks can come from it.
func (e *Engine) HasInterface() bool { return false }

// listed is a guest as OpenShell lists it. Phase is a word of OpenShell's.
type listed struct{ ID, Name, Phase string }

func (e *Engine) guests(ctx context.Context) (map[string]listed, error) {
	out, err := e.command(ctx, "openshell", "sandbox", "list", "--page-size", "1000", "-o", "json")
	if err != nil {
		return nil, err
	}
	var answer struct{ Sandboxes []listed }
	if err := json.Unmarshal(out, &answer); err != nil {
		return nil, fmt.Errorf("list guests: %w", err)
	}
	guests := map[string]listed{}
	for _, s := range answer.Sandboxes {
		guests[s.Name] = s
	}
	return guests, nil
}

// phases returns every guest's phase.
func (e *Engine) phases(ctx context.Context) (map[string]string, error) {
	guests, err := e.guests(ctx)
	phases := map[string]string{}
	for name, guest := range guests {
		phases[name] = guest.Phase
	}
	return phases, err
}

// off reports whether a guest in this phase has no VM. Any phase not known here
// counts as one that has.
func off(phase string) bool {
	return phase == "Stopped" || phase == "Error" || phase == "Completed"
}

// free fails if a guest is running.
func free(phases map[string]string) error {
	for name, phase := range phases {
		if !off(phase) {
			return fmt.Errorf("%s: %w", name, engine.ErrBusy)
		}
	}
	return nil
}

// find fails with ErrNotFound if there is no such guest, and if running is set,
// with ErrNotRunning if it does not run.
func (e *Engine) find(ctx context.Context, name string, running bool) (phase string, err error) {
	phases, err := e.phases(ctx)
	if err != nil {
		return "", err
	}
	phase, ok := phases[name]
	if !ok {
		return "", fmt.Errorf("%s: %w", name, engine.ErrNotFound)
	}
	if running && phase != "Ready" {
		return phase, fmt.Errorf("%s is %s: %w", name, phase, engine.ErrNotRunning)
	}
	return phase, nil
}

// boot returns the channel that closes when this engine ends the guest.
func (e *Engine) boot(name string) chan struct{} {
	e.bootsMu.Lock()
	defer e.bootsMu.Unlock()
	if e.boots[name] == nil {
		e.boots[name] = make(chan struct{})
	}
	return e.boots[name]
}

func (e *Engine) halting(name string) {
	e.bootsMu.Lock()
	defer e.bootsMu.Unlock()
	if ended := e.boots[name]; ended != nil {
		close(ended)
		delete(e.boots, name)
	}
}

// Create implements engine.Engine.
func (e *Engine) Create(ctx context.Context, spec engine.Spec) (err error) {
	if err := spec.Validate(HostName); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	phases, err := e.phases(ctx)
	if err != nil {
		return err
	}
	if phases[spec.Name] != "" {
		return fmt.Errorf("%s: %w", spec.Name, engine.ErrExists)
	}
	if err := errors.Join(free(phases), e.preflight(ctx)); err != nil {
		return err
	}
	limits, file, err := e.write(spec.Name, spec.Network)
	if err != nil {
		return err
	}
	defer os.Remove(file)
	defer func() {
		if err != nil {
			// Also when ctx has ended: a guest nobody knows of must not stay.
			err = errors.Join(err, e.remove(context.WithoutCancel(ctx), spec.Name))
		}
	}()
	args := []string{"sandbox", "create", "--name", spec.Name, "--from", spec.Image, "--policy", file, "--no-auto-providers",
		"--approval-mode", "manual", "--cpu", strconv.Itoa(spec.CPUs), "--memory", strconv.Itoa(spec.MemoryMiB) + "Mi", "--detach", "--"}
	if _, err := e.command(ctx, "openshell", append(args, spec.Main...)...); err != nil {
		return err
	}
	if err := errors.Join(e.watchGuest(ctx, spec.Name), e.enforced(ctx, spec.Name, &limits)); err != nil {
		return err
	}
	return e.ready(ctx, spec.Name)
}

// ready waits until a guest that was started takes commands.
func (e *Engine) ready(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		phase, err := e.find(ctx, name, true)
		if err == nil || !errors.Is(err, engine.ErrNotRunning) || off(phase) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not get ready: %w", name, err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Start implements engine.Engine.
func (e *Engine) Start(ctx context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	phases, err := e.phases(ctx)
	if err != nil {
		return err
	}
	switch phase := phases[name]; {
	case phase == "":
		return fmt.Errorf("%s: %w", name, engine.ErrNotFound)
	case !off(phase):
		return nil
	}
	if err := errors.Join(free(phases), e.preflight(ctx), e.enforced(ctx, name, nil)); err != nil {
		return err
	}
	// If its VM ended by itself, its logs are still being followed.
	e.unwatchGuest(name)
	if err := e.forget(ctx, name); err != nil {
		return err
	}
	if _, err := e.command(ctx, "openshell", "sandbox", "start", name); err != nil {
		return err
	}
	if err := e.watchGuest(ctx, name); err != nil {
		return errors.Join(err, e.stop(context.WithoutCancel(ctx), name))
	}
	return e.ready(ctx, name)
}

// Exec implements engine.Engine.
func (e *Engine) Exec(ctx context.Context, name string, command engine.Command) (int, error) {
	if len(command.Args) == 0 {
		return 0, fmt.Errorf("%w: no command", engine.ErrInvalid)
	}
	ended := e.boot(name)
	if _, err := e.find(ctx, name, true); err != nil {
		return 0, err
	}
	// OpenShell refuses too much input with the status 1 of a failing command, so
	// it must not come to that.
	input, err := command.Input()
	if err != nil {
		return 0, err
	}
	args := []string{"sandbox", "exec", "--name", name, "--no-tty", "--no-login-shell"}
	if command.Dir != "" {
		args = append(args, "--workdir", command.Dir)
	}
	c := exec.CommandContext(ctx, e.path("bin", "openshell"), append(append(args, "--"), command.Args...)...)
	c.Env, c.Dir, c.WaitDelay = e.env, e.dir, 5*time.Second
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(input), command.Stdout, command.Stderr
	err = c.Run()
	if err == nil {
		return 0, nil
	}
	if ctx.Err() != nil {
		// OpenShell lets a command go on whose caller has gone.
		stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := e.Stop(stopping, name); err != nil && !errors.Is(err, engine.ErrNotFound) {
			// Not wrapped: a slow stop must not look like the end of ctx.
			return 0, fmt.Errorf("a command may still run in %s: %v", name, err)
		}
		return 0, ctx.Err()
	}
	// A command that ended with its guest looks like one that ended by itself,
	// with status 143.
	select {
	case <-ended:
		return 0, fmt.Errorf("%s was stopped during a command: %w", name, engine.ErrNotRunning)
	default:
	}
	if _, gone := e.find(ctx, name, true); errors.Is(gone, engine.ErrNotFound) || errors.Is(gone, engine.ErrNotRunning) {
		return 0, fmt.Errorf("%s ended during a command: %w", name, engine.ErrNotRunning)
	} else if gone != nil {
		return 0, gone
	}
	if exit := new(exec.ExitError); errors.As(err, &exit) && exit.ExitCode() > 0 {
		return exit.ExitCode(), nil
	}
	return 0, fmt.Errorf("run a command in %s: %w", name, err)
}

// shell runs a short script in a guest, with args as $1, $2 and so on.
func (e *Engine) shell(ctx context.Context, name string, out io.Writer, script string, args ...string) (int, error) {
	return e.Exec(ctx, name, engine.Command{Args: append([]string{"/bin/sh", "-c", script, "sh"}, args...), Stdout: out})
}

func plain(guestPath string) error {
	if !path.IsAbs(guestPath) || path.Clean(guestPath) != guestPath || guestPath == "/" {
		return fmt.Errorf("%w: guest path %q must be absolute and plain", engine.ErrInvalid, guestPath)
	}
	return nil
}

// CopyIn implements engine.Engine.
func (e *Engine) CopyIn(ctx context.Context, name, macPath, guestPath string) error {
	if err := plain(guestPath); err != nil {
		return err
	}
	if _, err := os.Lstat(macPath); err != nil {
		return err
	}
	// OpenShell puts a folder inside the one it is told, under its own name. So
	// everything goes to a side folder first, and then to its place in one step.
	side, own := guestPath+".copy-in", filepath.Base(macPath)
	status, err := e.shell(ctx, name, nil, `if [ -e "$1" ] || [ -L "$1" ]; then exit 3; fi; rm -rf "$2" && mkdir -p "$2"`, guestPath, side)
	if err != nil {
		return err
	}
	if status == 3 {
		return fmt.Errorf("%w: %s is already in the guest", engine.ErrInvalid, guestPath)
	}
	if status != 0 {
		return fmt.Errorf("cannot make a folder in the guest for %s", guestPath)
	}
	if _, err := e.command(ctx, "openshell", "sandbox", "upload", "--no-git-ignore", name, macPath, side+"/"); err != nil {
		return err
	}
	status, err = e.shell(ctx, name, nil, `mv -T "$2/$3" "$1" && rmdir "$2"`, guestPath, side, own)
	if err == nil && status != 0 {
		err = fmt.Errorf("%s did not arrive in the guest", guestPath)
	}
	return err
}

// CopyOut implements engine.Engine.
func (e *Engine) CopyOut(ctx context.Context, name, guestPath string, w io.Writer, limit int64) error {
	if err := plain(guestPath); err != nil {
		return err
	}
	// The guest is told to stop past the limit, but need not listen.
	out := &limited{to: w, left: limit}
	status, err := e.shell(ctx, name, out, `[ -f "$1" ] && [ ! -L "$1" ] || exit 3; exec head -c "$2" -- "$1"`, guestPath, strconv.FormatInt(limit+1, 10))
	switch {
	case out.over:
		return fmt.Errorf("%s is over %d bytes: %w", guestPath, limit, engine.ErrTooLarge)
	case err != nil:
		return err
	case status == 3:
		return fmt.Errorf("%w: %s is not a regular file", engine.ErrInvalid, guestPath)
	case status != 0:
		return fmt.Errorf("the guest could not read %s", guestPath)
	}
	return nil
}

// limited passes on the first bytes and fails at one more, which also ends the
// program that writes them.
type limited struct {
	to   io.Writer
	left int64
	over bool
}

func (l *limited) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		l.over = true
		return 0, engine.ErrTooLarge
	}
	l.left -= int64(len(p))
	return l.to.Write(p)
}

// Stop implements engine.Engine.
func (e *Engine) Stop(ctx context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stop(ctx, name)
}

func (e *Engine) stop(ctx context.Context, name string) error {
	phase, err := e.find(ctx, name, false)
	if err != nil {
		return err
	}
	if !off(phase) {
		e.save(ctx, name)
		e.halting(name)
		if _, err := e.command(ctx, "openshell", "sandbox", "stop", name); err != nil {
			return err
		}
	}
	e.unwatchGuest(name)
	return nil
}

// saving is how long a guest may take to write its files to its disk.
const saving = 20 * time.Second

// save has a guest write its files to its disk before it is stopped. OpenShell
// does that too, but gives it three seconds, ends the VM all the same, and says
// so only in a log. A guest that does not save in time is stopped too: it may be
// hostile, and nothing it does may keep it running.
func (e *Engine) save(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(ctx, saving)
	defer cancel()
	e.command(ctx, "openshell", "sandbox", "exec", "--name", name, "--no-tty", "--no-login-shell", "--", "sync")
}

// Delete implements engine.Engine.
func (e *Engine) Delete(ctx context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.remove(ctx, name)
}

// remove deletes a guest and waits until it is gone: OpenShell answers before
// that.
func (e *Engine) remove(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	e.halting(name)
	for {
		_, err := e.command(ctx, "openshell", "sandbox", "delete", name)
		if err != nil {
			return err
		}
		if _, err := e.find(ctx, name, false); errors.Is(err, engine.ErrNotFound) {
			e.unwatchGuest(name)
			return nil
		} else if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s is still there a minute after it was deleted", name)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// SetNetwork implements engine.Engine.
func (e *Engine) SetNetwork(ctx context.Context, name string, network engine.Network) error {
	if err := network.Validate(HostName); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	err := e.limit(ctx, name, network)
	if err == nil || errors.Is(err, engine.ErrNotFound) {
		return err
	}
	return errors.Join(err, e.stop(context.WithoutCancel(ctx), name))
}

// limit gives a guest other limits. If it fails, either may be in force.
func (e *Engine) limit(ctx context.Context, name string, network engine.Network) error {
	phase, err := e.find(ctx, name, false)
	if err != nil {
		return err
	}
	limits, file, err := e.write(name, network)
	if err != nil {
		return err
	}
	defer os.Remove(file)
	args := []string{"policy", "set", name, "--policy", file}
	if !off(phase) {
		args = append(args, "--wait")
	}
	if _, err := e.command(ctx, "openshell", args...); err != nil {
		return err
	}
	return e.enforced(ctx, name, &limits)
}

// Close implements engine.Engine.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	phases, err := e.phases(ctx)
	errs := []error{err}
	for name, phase := range phases {
		if !off(phase) {
			errs = append(errs, e.stop(ctx, name))
		}
	}
	errs = append(errs, e.end())
	// Also of guests whose VM ended by itself, which nobody stopped.
	for name := range e.followers {
		e.unwatchGuest(name)
	}
	return errors.Join(errs...)
}

var _ engine.Engine = (*Engine)(nil)
