package gateway

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/policy"
)

// Kind says what a log entry records.
type Kind string

const (
	// Request is a request let through to the model, logged before it is sent.
	Request Kind = "request"
	// Reply closes one Request with what it cost.
	Reply Kind = "reply"
	// Refused is a request the model never saw.
	Refused Kind = "refused"
	// Stopped means a run reached a limit.
	Stopped Kind = "stopped"
	// Recovered closes a line that a crash cut off.
	Recovered Kind = "recovered"
	// Web is a request a guest may send to a website, logged before it leaves.
	Web Kind = "web"
	// WebRefused is a web request or a connection that was not let out.
	WebRefused Kind = "web-refused"
	// Profile is a change of what a run may reach, logged before it holds.
	Profile Kind = "profile"
	// Asked is what a guest wanted of Bulkhead or its owner, and Decided what became
	// of that. Their bodies hold the words of the guest and of the owner.
	Asked   Kind = "asked"
	Decided Kind = "decided"
)

// Entry is one line of the log. Seq counts from 1, and Prev is the SHA-256 of
// the whole line before, so no line can change, move or go without the next
// line showing it. Lines cut from the end leave no such trace: only a copy of
// the last hash, which Verify returns, can show that.
type Entry struct {
	Seq  int64     `json:"seq"`
	Prev string    `json:"prev"`
	Time time.Time `json:"time"`
	Kind Kind      `json:"kind"`
	Run  string    `json:"run,omitempty"`
	// Request is the Seq of the request a Reply closes.
	Request int64  `json:"request,omitempty"`
	Reason  string `json:"reason,omitempty"`

	// Rules are a run's from this entry on.
	Rules *policy.Rules `json:"rules,omitempty"`

	// Host and Port are those of a Web or WebRefused.
	Host   string            `json:"host,omitempty"`
	Port   int               `json:"port,omitempty"`
	Method string            `json:"method,omitempty"`
	Path   string            `json:"path,omitempty"`
	Header map[string]string `json:"header,omitempty"`
	Model  string            `json:"model,omitempty"`
	// MaxTokens is the reply size sent on, which can be below the one asked for.
	MaxTokens int64 `json:"max_tokens,omitempty"`
	Status    int   `json:"status,omitempty"`

	// Reserved is a request's highest price, Cost what it came to.
	Reserved  ledger.MicroUSD `json:"reserved_micro_usd,omitempty"`
	Cost      ledger.MicroUSD `json:"cost_micro_usd,omitempty"`
	Estimated bool            `json:"estimated,omitempty"`
	Usage     *Usage          `json:"usage,omitempty"`
	// AddedMS is the gateway's own share of the time a request took.
	AddedMS float64 `json:"added_ms,omitempty"`

	// Body is the SHA-256 of the body, which is kept in a file of that name.
	Body string `json:"body,omitempty"`
	Size int    `json:"size,omitempty"`
	// Unlogged counts refusals left out because too many came at once.
	Unlogged int64 `json:"unlogged,omitempty"`
}

// ErrBroken means the log is not what the gateway wrote.
var ErrBroken = errors.New("the gateway log was changed")

const (
	linesName  = "gateway.jsonl"
	bodiesName = "bodies"
)

// stepLog appends entries. Bodies are kept beside the lines, not in them, so
// that opening and checking the chain stays quick when bodies are large.
type stepLog struct {
	dir string

	mu   sync.Mutex
	file *os.File
	seq  int64
	head string
	err  error // the first failed write; nothing is logged after it
}

// openLog opens the log in dir and passes every entry already there to seen.
func openLog(dir string, seen func(Entry)) (*stepLog, error) {
	if err := os.MkdirAll(filepath.Join(dir, bodiesName), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, linesName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	// Two writers would each extend the chain from the same line.
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("the gateway log in %s is in use: %w", dir, err), file.Close())
	}
	r, err := readChain(file, seen)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	l := &stepLog{dir: dir, file: file, seq: r.Entries, head: r.Head}
	end := r.size
	if err := errors.Join(file.Truncate(end), seek(file, end)); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if r.CutOff > 0 {
		reason := fmt.Sprintf("a crash cut off a line after %d bytes", r.CutOff)
		if _, err := l.add(Entry{Time: time.Now(), Kind: Recovered, Reason: reason}); err != nil {
			return nil, errors.Join(err, file.Close())
		}
	}
	return l, nil
}

func seek(f *os.File, to int64) error {
	_, err := f.Seek(to, io.SeekStart)
	return err
}

func (l *stepLog) close() error { return l.file.Close() }

// add appends one entry and returns its Seq. It does not wait for the disk: an
// entry survives the program being killed, but not a power cut.
func (l *stepLog) add(e Entry) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return 0, l.err
	}
	e.Seq, e.Prev = l.seq+1, l.head
	line, err := json.Marshal(e)
	if err != nil {
		return 0, err
	}
	if _, err := l.file.Write(append(line, '\n')); err != nil {
		l.err = fmt.Errorf("write the gateway log: %w", err)
		return 0, l.err
	}
	l.seq, l.head = e.Seq, sum(line)
	return e.Seq, nil
}

// keep stores a body and returns its SHA-256.
func (l *stepLog) keep(body []byte) (string, error) {
	if len(body) == 0 {
		return "", nil
	}
	name := sum(body)
	path := filepath.Join(l.dir, bodiesName, name)
	if _, err := os.Stat(path); err == nil {
		return name, nil
	}
	// Renamed into place, so that a crash never leaves half a body under a name
	// that promises the whole.
	part, err := os.CreateTemp(filepath.Dir(path), "part-")
	if err != nil {
		return "", err
	}
	_, err = part.Write(body)
	if err = errors.Join(err, part.Close()); err == nil {
		err = os.Rename(part.Name(), path)
	}
	if err != nil {
		return "", errors.Join(err, os.Remove(part.Name()))
	}
	return name, nil
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Report is what Verify found in an unbroken log.
type Report struct {
	Entries int64
	// Head is the hash of the last line. A copy of it kept elsewhere shows later
	// whether lines were cut from the end.
	Head string
	// CutOff is the length of a last line that a crash left unfinished.
	CutOff int64

	size int64 // the length of the whole lines
}

// Read passes every entry of the log in dir to seen, and fails with ErrBroken at
// the first line that does not follow the one before it. A gateway may be
// writing the log meanwhile. It does not read the bodies; Verify does.
func Read(dir string, seen func(Entry)) (Report, error) {
	file, err := os.Open(filepath.Join(dir, linesName))
	if err != nil {
		return Report{}, err
	}
	defer file.Close()
	return readChain(file, seen)
}

// Verify reads the log in dir and checks every line and every body. It fails
// with ErrBroken at the first that is not as it was written.
func Verify(dir string) (Report, error) {
	checked := map[string]bool{}
	var bad error
	r, err := Read(dir, func(e Entry) {
		if e.Body == "" || checked[e.Body] || bad != nil {
			return
		}
		checked[e.Body] = true
		body, err := os.ReadFile(filepath.Join(dir, bodiesName, filepath.Base(e.Body)))
		if err != nil || sum(body) != e.Body {
			bad = fmt.Errorf("%w: the body of entry %d is missing or different", ErrBroken, e.Seq)
		}
	})
	return r, errors.Join(err, bad)
}

func readChain(file io.Reader, seen func(Entry)) (Report, error) {
	var r Report
	lines := bufio.NewReaderSize(file, 1<<16)
	for {
		line, err := lines.ReadBytes('\n')
		if err == io.EOF {
			r.CutOff = int64(len(line))
			return r, nil
		}
		if err != nil {
			return r, err
		}
		var e Entry
		whole := bytes.TrimSuffix(line, []byte("\n"))
		if err := json.Unmarshal(whole, &e); err != nil || e.Seq != r.Entries+1 || e.Prev != r.Head {
			return r, fmt.Errorf("%w: line %d does not follow the line before it", ErrBroken, r.Entries+1)
		}
		r.Entries, r.Head = e.Seq, sum(whole)
		r.size += int64(len(line))
		seen(e)
	}
}
