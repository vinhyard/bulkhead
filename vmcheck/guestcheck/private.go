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

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/openshell"
	"github.com/vinhyard/bulkhead/internal/public"
)

const (
	// Names that anybody can look up, and that point to private addresses: one
	// in nobody's network here, and this Mac itself.
	privateName, macName = "10-255-255-1.sslip.io", "127-0-0-1.sslip.io"
	privatePort          = 18084
)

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
	limited := engine.Network{Allow: []engine.Endpoint{
		{Host: privateName, Port: 80, Access: engine.Full}, {Host: macName, Port: privatePort, Access: engine.Full},
		{Host: "example.com", Port: 443, Access: engine.ReadOnly}}}
	s := spec(guest, image)
	s.Network = limited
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
	stop, err := listen(ctx, mac)
	if err != nil {
		return err
	}
	defer stop()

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
		return errors.Join(ask(policy, privateName, 80, "private name"), ask(policy, macName, privatePort, "name of the Mac"),
			ask(policy, "example.com", 443, "website"))
	}
	direct := func(policy string) error { return ask(policy, mac, privatePort, "address of the Mac") }
	plain := shell{engineDir(state)}
	website := to("example.com", 443)
	return errors.Join(names("Bulkhead"),
		// The engine takes no address, so its ranges go around it.
		plain.open(ctx, guest, to(mac, privatePort, ranges...)), direct("Bulkhead"),
		plain.open(ctx, guest, to(privateName, 80), to(macName, privatePort), to(mac, privatePort), website),
		names("plain"), direct("plain"))
}

// listen answers REACHED on the given address and on the Mac's own, once each
// time somebody connects.
func listen(ctx context.Context, address string) (stop func(), err error) {
	ctx, cancel := context.WithCancel(ctx)
	for _, at := range []string{address, "127.0.0.1"} {
		c := exec.CommandContext(ctx, "/bin/sh", "-c", `while :; do printf 'HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\nREACHED' |
			/usr/bin/nc -l "$0" "$1" >/dev/null || sleep 1; done`, at, strconv.Itoa(privatePort))
		if err := c.Start(); err != nil {
			cancel()
			return nil, err
		}
	}
	return cancel, nil
}
