// Package broker serves the few tools a guest may call, and shows their requests
// to the owner.
//
// The Mac draws every request from facts it worked out itself. The guest's words
// stand below them, each line marked, so nothing a guest writes can pass for one of
// Bulkhead's own lines. An approval names one request, and there is none for all.
package broker

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// Kind is what a request is about.
type Kind string

const (
	// Access asks for a website, or for one action there.
	Access Kind = "access"
	// Question asks the owner something.
	Question Kind = "question"
	// Changed is a tool whose definition is not the one the owner approved. No
	// guest asks for that: Bulkhead does, before any guest sees it.
	Changed Kind = "changed"
)

// Request is one thing only the owner decides.
type Request struct {
	// ID is made on the Mac and no guest learns it, so words of a guest cannot name
	// a request that is there.
	ID string `json:"id"`
	// Run is the run that asks, and empty for Changed.
	Run  string    `json:"run,omitempty"`
	Kind Kind      `json:"kind"`
	Time time.Time `json:"time,omitzero"`

	// Access is the website or action, as in policy.Rules, and Opens all that an
	// approval lets out that is closed now.
	Access string   `json:"access,omitempty"`
	Opens  []string `json:"opens,omitempty"`
	// Words are the guest's own: its question, or why it wants the website.
	Words string `json:"words,omitempty"`

	// Tool is the changed tool, Old its approved definition, empty for a new tool,
	// and New the one that waits. OldHash and NewHash are their SHA-256.
	Tool    string `json:"tool,omitempty"`
	Old     string `json:"old,omitempty"`
	OldHash string `json:"old_hash,omitempty"`
	New     string `json:"new,omitempty"`
	NewHash string `json:"new_hash,omitempty"`
}

// Headline says in one line what the request comes to.
func (r Request) Headline() string {
	switch r.Kind {
	case Access:
		if method, where, acts := strings.Cut(r.Access, " "); acts {
			site, _, _ := strings.Cut(where, "/")
			return fmt.Sprintf("run %s wants to send %s requests to https://%s", r.Run, method, site)
		}
		return fmt.Sprintf("run %s wants to read https://%s", r.Run, r.Access)
	case Question:
		return fmt.Sprintf("run %s has a question for you, and waits for the answer", r.Run)
	default:
		return fmt.Sprintf("Bulkhead's tool %s changed, and no guest can use it until you approve that", r.Tool)
	}
}

// Draw shows the whole request, with the commands that decide it.
func (r Request) Draw() string {
	var b strings.Builder
	fmt.Fprintln(&b, r.Headline())
	switch r.Kind {
	case Access:
		fmt.Fprintln(&b, "Until this run is over, an approval lets out:")
		for _, opens := range r.Opens {
			fmt.Fprintf(&b, "  %s\n", strings.Join(Wrap(opens, Width-4), "\n    "))
		}
		fmt.Fprintln(&b, "Even a request that only reads can carry your project's data in its address.")
		fmt.Fprintf(&b, "The guest gives this reason:\n%s\n", Quote(r.Words))
		fmt.Fprintf(&b, "Allow it with: bulkhead approve %s\nRefuse it with: bulkhead deny %s", r.ID, r.ID)
	case Question:
		fmt.Fprintf(&b, "The guest asks:\n%s\n", Quote(r.Words))
		fmt.Fprintf(&b, "Answer it with: bulkhead answer %s \"TEXT\"\nLeave it unanswered with: bulkhead deny %s\nThe guest keeps what you answer, so give it no password and no key.", r.ID, r.ID)
	default:
		if r.Old == "" {
			fmt.Fprintln(&b, "You approved no earlier definition.")
		} else {
			fmt.Fprintf(&b, "You approved, with SHA-256 %s:\n%s\n", r.OldHash, Quote(r.Old))
		}
		fmt.Fprintf(&b, "It is now, with SHA-256 %s:\n%s\nAllow it with: bulkhead approve %s", r.NewHash, Quote(r.New), r.ID)
	}
	return b.String()
}

// Decision is what the owner made of a request.
type Decision struct {
	Approved bool
	// Answer is the owner's, to a question.
	Answer string
}

// Desk holds the requests that wait for the owner. The zero value is ready.
type Desk struct {
	mu   sync.Mutex
	open []*waiting
}

type waiting struct {
	Request
	decided chan Decision
	taken   bool // the owner has decided, and Decide carries it out
}

// Put lays a request on the desk. The owner's decision comes on decided. Call
// remove when nobody waits for it any more.
func (d *Desk) Put(r Request) (decided <-chan Decision, remove func()) {
	w := &waiting{Request: r, decided: make(chan Decision, 1)}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.open = append(d.open, w)
	return w.decided, func() { d.remove(w) }
}

func (d *Desk) remove(w *waiting) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.open = slices.DeleteFunc(d.open, func(other *waiting) bool { return other == w })
}

// Open lists the requests on the desk, the oldest first.
func (d *Desk) Open() []Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	var all []Request
	for _, w := range d.open {
		all = append(all, w.Request)
	}
	return all
}

// Decide has do carry out the owner's decision on one request, and then tells the
// guest. If do fails, the request stays on the desk.
func (d *Desk) Decide(id string, do func(Request) (Decision, error)) error {
	d.mu.Lock()
	at := slices.IndexFunc(d.open, func(w *waiting) bool { return w.ID == id && !w.taken })
	if at < 0 {
		d.mu.Unlock()
		return fmt.Errorf("no request %q waits for you; see: bulkhead asks", id)
	}
	w := d.open[at]
	w.taken = true
	d.mu.Unlock()
	decision, err := do(w.Request)
	if err != nil {
		d.mu.Lock()
		w.taken = false
		d.mu.Unlock()
		return err
	}
	w.decided <- decision
	d.remove(w)
	return nil
}
