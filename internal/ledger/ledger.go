package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"

	_ "modernc.org/sqlite" // the driver named "sqlite"; it needs no C compiler
)

// ErrNotFound means there is no run with that ID.
var ErrNotFound = errors.New("no such run")

// Ledger is the run records on disk. It is safe for concurrent use, also by
// more than one process.
type Ledger struct{ db *sql.DB }

// Each record is one JSON document, so a later version can add a field to Run
// without changing the table.
const schema = `CREATE TABLE IF NOT EXISTS runs (
	id     TEXT PRIMARY KEY,
	record TEXT NOT NULL
) STRICT`

// Open opens the ledger in the file at path, and makes the file if needed.
func Open(path string) (*Ledger, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// SQLite would make the file readable by every account on the Mac.
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	// An immediate transaction takes the write lock before it reads, so two
	// updates of one run cannot both start from the same record.
	source := url.URL{Scheme: "file", Path: path, RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", source.String())
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, errors.Join(fmt.Errorf("open run records: %w", err), db.Close())
	}
	return &Ledger{db}, nil
}

// Close closes the ledger.
func (l *Ledger) Close() error { return l.db.Close() }

// Add stores a new run, which must be Running.
func (l *Ledger) Add(ctx context.Context, r Run) error {
	if r.ID == "" || r.State != Running {
		return fmt.Errorf("%w: a new run needs an ID and the state %s", ErrRefused, Running)
	}
	record, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = l.db.ExecContext(ctx, `INSERT INTO runs (id, record) VALUES (?, ?)`, r.ID, string(record))
	return err
}

// Get returns the run with the given ID.
func (l *Ledger) Get(ctx context.Context, id string) (Run, error) {
	return get(ctx, l.db, id)
}

// All returns every run, in no order.
func (l *Ledger) All(ctx context.Context) ([]Run, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT record FROM runs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Run
	for rows.Next() {
		var record string
		if err := rows.Scan(&record); err != nil {
			return nil, err
		}
		r, err := read(record)
		if err != nil {
			return nil, fmt.Errorf("run records: %w", err)
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

// Update changes one run in one step: no other update of it can fall between
// the record change sees and the one it leaves. If change fails, or leaves a
// record that breaks a rule, nothing is stored.
func (l *Ledger) Update(ctx context.Context, id string, change func(*Run) error) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old, err := get(ctx, tx, id)
	if err != nil {
		return err
	}
	changed := old
	changed.Proof = slices.Clone(old.Proof)
	if err := change(&changed); err != nil {
		return err
	}
	if err := changed.check(old); err != nil {
		return err
	}
	record, err := json.Marshal(changed)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET record = ? WHERE id = ?`, string(record), id); err != nil {
		return err
	}
	return tx.Commit()
}

func get(ctx context.Context, from interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (Run, error) {
	var record string
	err := from.QueryRowContext(ctx, `SELECT record FROM runs WHERE id = ?`, id).Scan(&record)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, fmt.Errorf("%s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Run{}, err
	}
	r, err := read(record)
	if err != nil {
		return Run{}, fmt.Errorf("run record %s: %w", id, err)
	}
	return r, nil
}

// oldApp is what earlier versions called App.
const oldApp ProofKind = "studio"

// read reads one stored record. An old name is replaced here and nowhere else, so
// that old runs can still land while owners and guests can use only the new name.
func read(record string) (Run, error) {
	var r Run
	if err := json.Unmarshal([]byte(record), &r); err != nil {
		return Run{}, err
	}
	for i, kind := range r.Require {
		if kind == oldApp {
			r.Require[i] = App
		}
	}
	for i, proof := range r.Proof {
		if proof.Kind == oldApp {
			r.Proof[i].Kind = App
		}
	}
	return r, nil
}
