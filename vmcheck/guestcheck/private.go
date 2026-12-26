package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/openshell"
	"github.com/vinhyard/bulkhead/internal/public"
)

const (
	// A name that anybody can look up, and that points to this Mac itself.
	macName     = "127-0-0-1.sslip.io"
	privatePort = 18084
)

// privateNames point to private addresses that nobody's network here uses. Some
// routers drop such answers, but not for every private range.
var privateNames = []string{"10-255-255-1.sslip.io", "172-31-255-1.sslip.io"}

// answer is what a guest got from one address under one policy.
type answer struct {
	Policy, Asked string
	Status        int    // of curl: 0 is an answer, 6 no such name, 28 no answer in time
	Said          string // what came back, or curl's reason
}

// private allows names that point to private addresses, as the engine does and
// then as plain OpenShell would, and prints what the guest got each time. mac is
// this Mac's address on its network.
func private(ctx context.Context, state, image, mac string) (err error) {
	e, err := openshell.Open(ctx, engine.Options{StateDir: engineDir(state)})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, e.Close()) }()
	const guest = "private"
	s := spec(guest, image)
	s.Network.Allow = []engine.Endpoint{{Host: macName, Port: privatePort, Access: engine.Full},
		{Host: "example.com", Port: 443, Access: engine.ReadOnly}}
	for _, name := range privateNames {
		s.Network.Allow = append(s.Network.Allow, engine.Endpoint{Host: name, Port: 80, Access: engine.Full})
	}
	if err := e.Create(ctx, s); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, e.Delete(context.WithoutCancel(ctx), guest)) }()

	open, err := public.Ranges()
	if err != nil {
		return err
	}
	var ranges []string
	for _, prefix := range open {
		ranges = append(ranges, prefix.String())
	}
	// The Mac's firewall may hold back a listener of this program, but lets the
	// system's own through.
	defer listen(ctx, mac)()

	out := json.NewEncoder(os.Stdout)
	ask := func(policy, host string, port int, asked string) error {
		var got, said bytes.Buffer
		scheme := "http"
		if port == 443 {
			scheme = "https"
		}
		status, err := e.Exec(ctx, guest, engine.Command{Args: []string{"curl", "-sS", "-m", "6",
			fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(host, strconv.Itoa(port)))}, Stdout: &got, Stderr: &said})
		if err != nil {
			return err
		}
		return out.Encode(answer{policy, asked, status, fmt.Sprintf("%.200s", got.String()+said.String())})
	}
	names := func(policy string) error {
		errs := []error{ask(policy, macName, privatePort, "name of the Mac"), ask(policy, "example.com", 443, "website")}
		for _, name := range privateNames {
			errs = append(errs, ask(policy, name, 80, name))
		}
		return errors.Join(errs...)
	}
	direct := func(policy string) error { return ask(policy, mac, privatePort, "address of the Mac") }
	plain := shell{engineDir(state)}
	website := to("example.com", 443)
	opened := []endpoint{to(macName, privatePort), to(mac, privatePort), website}
	for _, name := range privateNames {
		opened = append(opened, to(name, 80))
	}
	return errors.Join(names("Bulkhead"),
		// The engine takes no address, so its ranges go around it.
		plain.open(ctx, guest, to(mac, privatePort, ranges...)), direct("Bulkhead"),
		plain.open(ctx, guest, opened...),
		names("plain"), direct("plain"))
}

// listen answers REACHED on the given address and on the Mac's own, once each
// time somebody connects. stop returns when nothing listens any more.
func listen(ctx context.Context, address string) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var both sync.WaitGroup
	for _, at := range []string{address, "127.0.0.1"} {
		both.Go(func() {
			for ctx.Err() == nil {
				c := exec.CommandContext(ctx, "/usr/bin/nc", "-l", at, strconv.Itoa(privatePort))
				c.Stdin = strings.NewReader("HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\nREACHED")
				if c.Run() != nil {
					select {
					case <-ctx.Done():
					case <-time.After(time.Second):
					}
				}
			}
		})
	}
	return func() { cancel(); both.Wait() }
}
