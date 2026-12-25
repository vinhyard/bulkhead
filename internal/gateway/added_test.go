//go:build !race

package gateway

import (
	"slices"
	"testing"
	"time"

	"github.com/vinhyard/bulkhead/internal/ledger"
)

// Goal: "under 20 ms added per request", at the sizes a real job reaches. The
// middle request decides, because one can always meet a busy moment. The race
// detector makes the gateway several times slower than the program people run, so
// scripts/check.sh runs this package without it too.
func TestTheGatewayAddsUnderTwentyMilliseconds(t *testing.T) {
	d := newDesk(t, false, DefaultDay)
	token := d.run("r1", ledger.Limits{Cost: 20_000_000, Steps: 100, Time: time.Hour}, Allow{})
	for _, body := range job(t) {
		if r := d.send(token, body); r.status != 200 {
			t.Fatalf("got %d %s", r.status, r.body)
		}
	}
	d.gate.open.Wait()
	var added []float64
	for _, e := range d.entries() {
		if e.Kind == Reply {
			added = append(added, e.AddedMS)
		}
	}
	slices.Sort(added)
	if middle := added[len(added)/2]; middle <= 0 || middle >= 20 {
		t.Errorf("the gateway added %v ms", added)
	}
}
