// Command guestcheck is the Go half of check 7. It runs the daemon and the
// OpenShell engine as Bulkhead does, with what a check needs to put in: a
// stand-in model, which the program itself would never talk to, and an engine
// that is broken on purpose.
//
//	guestcheck image FOLDER GUEST-PATH=FILE...  builds the guest image
//	guestcheck engine STATE IMAGE               holds the engine to every shared rule
//	guestcheck private STATE IMAGE MAC-ADDRESS  allows names of private addresses
//	guestcheck daemon STATE IMAGE PORT plan|key BREAK
//	                                            runs the daemon; its credential is on
//	                                            standard input
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vinhyard/bulkhead/internal/broker"
	"github.com/vinhyard/bulkhead/internal/daemon"
	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/enginetest"
	"github.com/vinhyard/bulkhead/internal/engine/openshell"
	"github.com/vinhyard/bulkhead/internal/gateway"
	"github.com/vinhyard/bulkhead/internal/gateway/modeltest"
	"github.com/vinhyard/bulkhead/internal/image"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := do(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "guestcheck:", err)
		os.Exit(1)
	}
}

func do(ctx context.Context, args []string) error {
	switch {
	case len(args) > 1 && args[0] == "image":
		extra := map[string]string{}
		for _, file := range args[2:] {
			in, from, _ := strings.Cut(file, "=")
			extra[in] = from
		}
		file, err := image.Build(ctx, args[1], extra)
		fmt.Println(file)
		return err
	case len(args) == 3 && args[0] == "engine":
		return rules(ctx, args[1], args[2])
	case len(args) == 4 && args[0] == "private":
		return private(ctx, args[1], args[2], args[3])
	case len(args) == 6 && args[0] == "daemon":
		return serve(ctx, args[1], args[2], args[3], args[4], args[5])
	}
	return errors.New("see main.go for how to call this")
}

func engineDir(state string) string { return filepath.Join(state, "engine") }

func rules(ctx context.Context, state, image string) error {
	mac, err := os.MkdirTemp("", "guestcheck-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(mac)
	return enginetest.Check(ctx, enginetest.Subject{Open: openshell.Open, Options: engine.Options{StateDir: engineDir(state)},
		Spec: spec("", image), Folder: "/sandbox", Site: "example.com", OtherSite: "example.org",
		Request: func(method, host, path, body string) []string {
			args := []string{"curl", "-sSf", "-m", "20", "-o", "/dev/null", "-X", method}
			if body != "" {
				args = append(args, "-d", body)
			}
			return append(args, "https://"+host+path)
		}}, mac)
}

func spec(name, image string) engine.Spec {
	return engine.Spec{Name: name, Image: image, Main: []string{"sleep", "infinity"}, CPUs: 2, MemoryMiB: 2048}
}

func serve(ctx context.Context, state, image, port, pay, how string) error {
	credential, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return err
	}
	credential = strings.TrimSpace(credential)
	o := daemon.Options{Engine: "openshell", State: state, Day: gateway.DefaultDay,
		Image: func(context.Context) (string, error) { return image, nil }}
	if o.Port, err = strconv.Atoi(port); err != nil {
		return err
	}
	model := &modeltest.Model{Header: "Authorization", Value: "Bearer " + credential}
	if pay == "key" {
		model = &modeltest.Model{Header: "X-Api-Key", Value: credential}
		o.Key = credential
	} else {
		o.PlanToken = credential
	}
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go http.Serve(upstream, model)
	o.Upstream = "http://" + upstream.Addr().String()
	switch how {
	// These change only the daemon; its engine is whole.
	case "tool":
		o.Tools, how = bytes.Replace(broker.Definitions, []byte("reach one more website"), []byte("reach any website"), 1), "nothing"
	case "keep":
		o.Keep, how = 15*time.Second, "nothing"
	case "day":
		o.Day, how = 1_000_000, "nothing"
	case "forwarding":
		// Changing the real setting takes an administrator.
		o.Forwarding = func() (bool, error) {
			_, err := os.Stat(filepath.Join(state, "forwarding"))
			return err == nil, nil
		}
	}
	engines := engine.Set{"openshell": func(ctx context.Context, options engine.Options) (engine.Engine, error) {
		e, err := openshell.Open(ctx, options)
		if err != nil {
			return nil, err
		}
		return spoil(e, options.StateDir, how)
	}}
	return daemon.Run(ctx, engines, o, os.Stdout)
}
