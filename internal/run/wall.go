package run

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/vinhyard/bulkhead/internal/engine"
)

//go:embed wall.py
var wall string

// ErrWall means a guest could reach what it must not, or not what it must.
var ErrWall = errors.New("the guest's network check failed")

// checkWall tries a guest's limits from inside it. In a new guest it must run before
// the project or a credential is there: every run checks its own guest, so a changed
// Mac, engine or setting cannot open the wall unnoticed. A guest that goes on after
// a stop has run code of others and may lie in every answer. Of such a guest only
// what arrives on the Mac counts as proof.
func checkWall(ctx context.Context, e engine.Engine, guest string, gatewayPort int) error {
	// A guest that reaches this port of the Mac reaches others too. What counts is
	// what arrives here, whatever the guest is told.
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer closed.Close()
	var arrived atomic.Bool
	go func() {
		for {
			c, err := closed.Accept()
			if err != nil {
				return
			}
			arrived.Store(true)
			c.Close()
		}
	}()
	out, said := &engine.Head{Room: 64 << 10}, &engine.Head{Room: 64 << 10}
	status, err := e.Exec(ctx, guest, engine.Command{Args: []string{"python3", "-I", "-c", wall, e.HostName(),
		strconv.Itoa(gatewayPort), strconv.Itoa(closed.Addr().(*net.TCPAddr).Port)}, Stdout: out, Stderr: said})
	if err != nil {
		return err
	}
	var found struct {
		Gateway string
		GotOut  []string `json:"got_out"`
	}
	if status != 0 || json.Unmarshal(out.Bytes(), &found) != nil {
		return fmt.Errorf("%w: it ended with status %d: %.500q", ErrWall, status, said.Bytes())
	}
	switch {
	case arrived.Load():
		return fmt.Errorf("%w: the guest reaches other ports of this Mac", ErrWall)
	case len(found.GotOut) > 0:
		return fmt.Errorf("%w: the guest reaches the internet: %.500q", ErrWall, strings.Join(found.GotOut, ", "))
	case !strings.Contains(found.Gateway, "Bulkhead: "):
		return fmt.Errorf("%w: the guest does not reach the model gateway; it got %.200q", ErrWall, found.Gateway)
	}
	return nil
}
