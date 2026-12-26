package broker

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"
)

// Definitions are the tools of this build, as guests get to see them.
//
//go:embed tools.json
var Definitions []byte

// definition is one tool. What a guest's agent reads about a tool steers it, so
// its hash covers all of that.
type definition struct {
	Hash string          `json:"sha256"`
	Text json.RawMessage `json:"definition"`
	name string
}

// define reads one definition. The hash does not depend on spaces between its
// parts, which no guest sees.
func define(text []byte) (definition, error) {
	var named struct{ Name string }
	if err := json.Unmarshal(text, &named); err != nil {
		return definition{}, err
	}
	if named.Name == "" {
		return definition{}, errors.New("a tool has no name")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, text); err != nil {
		return definition{}, err
	}
	sum := sha256.Sum256(compact.Bytes())
	return definition{hex.EncodeToString(sum[:]), compact.Bytes(), named.Name}, nil
}

func (d definition) pretty() string {
	var b bytes.Buffer
	if json.Indent(&b, d.Text, "", "  ") != nil {
		return string(d.Text)
	}
	return b.String()
}

// Tools are the definitions this program has, and those the owner approved, which
// a file keeps. A guest gets only what is the same in both.
type Tools struct {
	file string
	all  []definition

	mu       sync.Mutex
	approved map[string]definition
}

// OpenTools reads the approved definitions from file. Without that file, the state
// folder is new: whoever installed this Bulkhead starts with the tools it has.
func OpenTools(file string, definitions []byte) (*Tools, error) {
	t := &Tools{file: file, approved: map[string]definition{}}
	var texts []json.RawMessage
	if err := json.Unmarshal(definitions, &texts); err != nil {
		return nil, fmt.Errorf("the tool definitions: %w", err)
	}
	for _, text := range texts {
		d, err := define(text)
		if err != nil {
			return nil, fmt.Errorf("the tool definitions: %w", err)
		}
		t.all = append(t.all, d)
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		for _, d := range t.all {
			t.approved[d.name] = d
		}
		return t, t.save()
	} else if err != nil {
		return nil, err
	}
	var kept []definition
	if err := json.Unmarshal(data, &kept); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	for _, k := range kept {
		// The owner approved a hash. A text with another one is not what they saw.
		if d, err := define(k.Text); err == nil && d.Hash == k.Hash {
			t.approved[d.name] = d
		}
	}
	return t, nil
}

// save writes the approved definitions. t.mu must be held, or t not in use yet.
func (t *Tools) save() error {
	kept := []definition{}
	for _, d := range t.approved {
		kept = append(kept, d)
	}
	slices.SortFunc(kept, func(a, b definition) int { return bytes.Compare(a.Text, b.Text) })
	data, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(t.file+".new", append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(t.file+".new", t.file)
}

// offered are the definitions a guest gets.
func (t *Tools) offered() []json.RawMessage {
	t.mu.Lock()
	defer t.mu.Unlock()
	texts := []json.RawMessage{}
	for _, d := range t.all {
		if t.approved[d.name].Hash == d.Hash {
			texts = append(texts, d.Text)
		}
	}
	return texts
}

// Check reports why a guest may not call a tool.
func (t *Tools) Check(name string) error {
	at := slices.IndexFunc(t.all, func(d definition) bool { return d.name == name })
	if at < 0 {
		return errors.New("there is no such tool")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.approved[name].Hash != t.all[at].Hash {
		return fmt.Errorf("the definition of %s changed, and the owner has not approved it", name)
	}
	return nil
}

// Changed lists the tools that wait for the owner's approval.
func (t *Tools) Changed() []Request {
	t.mu.Lock()
	defer t.mu.Unlock()
	var all []Request
	for _, d := range t.all {
		old := t.approved[d.name]
		if old.Hash == d.Hash {
			continue
		}
		// The ID is of what is shown, so approving it approves nothing else.
		r := Request{ID: d.Hash[:12], Kind: Changed, Tool: d.name, New: d.pretty(), NewHash: d.Hash, OldHash: old.Hash}
		if old.Hash != "" {
			r.Old = old.pretty()
		}
		all = append(all, r)
	}
	return all
}

// Approve makes a changed definition the approved one. id is that of its Request.
func (t *Tools) Approve(id string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, d := range t.all {
		if d.Hash[:12] != id {
			continue
		}
		before := t.approved[d.name]
		t.approved[d.name] = d
		if err := t.save(); err != nil {
			t.approved[d.name] = before
			return err
		}
		return nil
	}
	return fmt.Errorf("no tool %q waits for you; see: bulkhead asks", id)
}
