package openshell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// follower reads what OpenShell writes about one guest while it runs, and tells
// about every refusal in it.
//
// OpenShell 0.1.12 drops lines while 1,024 of them wait, which a guest can bring
// about: for each connection to an allowed site it also writes a warning for every
// wide range in allowed_ips. Its other outputs drop lines too, and it has no other
// list of what it refused.
type follower struct {
	stop chan struct{}
	done chan struct{}
}

// follow reads file from its start until end is called, and tells of each line in
// which read finds a refusal. The file may not be there yet.
func follow(guest, file string, read func([]byte) (engine.Traffic, bool), watch func(engine.Traffic) error) *follower {
	f := &follower{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(f.done)
		var in *os.File
		var line []byte
		buffer := make([]byte, 64<<10)
		for last := false; ; {
			if in == nil {
				in, _ = os.Open(file)
			}
			for in != nil {
				n, err := in.Read(buffer)
				for part := range bytes.Lines(buffer[:n]) {
					line = append(line, part...)
					if !bytes.HasSuffix(line, []byte("\n")) {
						continue
					}
					if t, ok := read(line); ok {
						t.Guest = guest
						watch(t)
					}
					line = line[:0]
				}
				if err != nil {
					break
				}
			}
			if last {
				if in != nil {
					in.Close()
				}
				return
			}
			select {
			case <-f.stop:
				last = true // once more, for what was written since
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	return f
}

// end returns once all that is in the file has been told.
func (f *follower) end() {
	close(f.stop)
	<-f.done
}

// The files OpenShell writes about a guest, on the Mac: one of its proxy, and the
// guest's console, on which the part of OpenShell in the guest writes.
const proxyLog, consoleLog = "supervisor.err.log", "rootfs-console.log"

// watchGuest begins to follow the logs of a guest that OpenShell was just told to
// start. The caller holds e.mu.
func (e *Engine) watchGuest(ctx context.Context, name string) error {
	if e.watch == nil {
		return nil
	}
	// A guest that OpenShell lost may have had this name.
	e.unwatchGuest(name)
	dir, err := e.guestDir(ctx, name)
	if err == nil {
		e.followers[name] = []*follower{follow(name, filepath.Join(dir, proxyLog), refusal, e.watch),
			follow(name, filepath.Join(dir, consoleLog), refusedCall, e.watch)}
	}
	return err
}

// unwatchGuest tells the rest of a guest's logs. The caller holds e.mu and has
// stopped the guest.
func (e *Engine) unwatchGuest(name string) {
	for _, f := range e.followers[name] {
		f.end()
	}
	delete(e.followers, name)
}

// forget removes the logs of a guest that is stopped: all that is in them has been
// told, and must not be again.
func (e *Engine) forget(ctx context.Context, name string) error {
	dir, err := e.guestDir(ctx, name)
	if err != nil {
		return err
	}
	for _, file := range []string{proxyLog, consoleLog} {
		if err := os.Remove(filepath.Join(dir, file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (e *Engine) guestDir(ctx context.Context, name string) (string, error) {
	guests, err := e.guests(ctx)
	if err != nil {
		return "", err
	}
	id := guests[name].ID
	if !regexp.MustCompile(`^[0-9A-Za-z-]+$`).MatchString(id) {
		return "", fmt.Errorf("OpenShell gave %s the ID %q", name, id)
	}
	return e.path("os", "sandboxes", id), nil
}

// deniedCall is a line about a system call that the part of OpenShell in the guest
// refused: 198 is socket, 203 connect, and 206, 211 and 269 send data. Other calls
// and other errors are no refusals.
var deniedCall = regexp.MustCompile(`^(\S+) +WARN openshell_sandbox::network_broker: sandbox network notification denied ` +
	`\(tid=\d+, syscall=(?:198|203|206|211|269)\): (?:Permission denied|Protocol not supported) \(os error \d+\)\s*$`)

// refusedCall reads one line of a guest's console. OpenShell carries nothing but
// TCP and its own name lookups, and says of the rest only that it refused it.
func refusedCall(line []byte) (engine.Traffic, bool) {
	found := deniedCall.FindSubmatch(line)
	if found == nil {
		return engine.Traffic{}, false
	}
	at, err := time.Parse(time.RFC3339, string(found[1]))
	return engine.Traffic{Time: at, Refused: "neither TCP nor a name lookup, such as UDP or ping; OpenShell does not say where to"}, err == nil
}

// refusal reads one line of OpenShell's log. A guest may be able to fake a line,
// as the names of its programs are in them. That gains it nothing: a line only
// ever tells about a refusal, and the guest can cause as many as it likes.
func refusal(line []byte) (engine.Traffic, bool) {
	_, data, ok := bytes.Cut(line, []byte(" OCSF-JSON "))
	if !ok {
		return engine.Traffic{}, false
	}
	var said struct {
		Time    int64
		Action  int    `json:"action_id"`
		Class   int    `json:"class_uid"`
		Detail  string `json:"status_detail"`
		Message string
		To      struct {
			Domain, IP string
			Port       int
		} `json:"dst_endpoint"`
		Request struct {
			Method string `json:"http_method"`
			URL    struct {
				Hostname, Path string
				Port           int
			}
		} `json:"http_request"`
	}
	const denied, finding = 2, 2004
	// A finding comes beside the event it is about, and the gate has told what it
	// refused itself.
	if json.Unmarshal(data, &said) != nil || said.Action != denied || said.Class == finding ||
		strings.HasPrefix(said.Detail, "middleware_denied:"+gateName+":") {
		return engine.Traffic{}, false
	}
	first := func(texts ...string) string {
		for _, text := range texts {
			if text != "" {
				return text
			}
		}
		return ""
	}
	t := engine.Traffic{Time: time.UnixMilli(said.Time), Method: said.Request.Method, Path: said.Request.URL.Path,
		Host: first(said.Request.URL.Hostname, said.To.Domain, said.To.IP), Port: max(said.Request.URL.Port, said.To.Port),
		Refused: first(said.Detail, said.Message, "OpenShell gave no reason")}
	return t, true
}
