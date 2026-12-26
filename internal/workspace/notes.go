package workspace

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/vinhyard/bulkhead/internal/ledger"
)

// NotesFolder is where a project keeps what one run wrote down for the next.
const NotesFolder = ".bulkhead/notes"

const (
	maxNote  = 16_000 // bytes
	maxNotes = 10     // of one run
)

var noteName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,49}$`)

func notesFile(state, id string) string { return filepath.Join(state, "patches", id+".notes.patch") }

// Note adds a note to those a run proposes, and returns the file it would become.
// Bulkhead writes the patch itself, apart from the run's own, so nothing but notes
// can be in it. The project stays as it is until the owner calls LandNotes.
//
// It takes no note that the owner could not read in full, nor one with a secret.
func Note(ctx context.Context, state string, run ledger.Run, name, text string, secrets ...string) (path string, err error) {
	path = NotesFolder + "/" + name + ".md"
	content := []byte(strings.TrimRight(text, "\n") + "\n")
	switch {
	case !noteName.MatchString(name):
		return "", refuse("the name %q: use up to 50 lowercase letters, digits and hyphens", name)
	case strings.TrimSpace(text) == "":
		return "", refuse("the note is empty")
	case len(content) > maxNote:
		return "", refuse("the note is over %d bytes", maxNote)
	case Printable(content) != string(content):
		return "", refuse("the note holds a character that cannot be seen")
	case slices.ContainsFunc(secrets, func(secret string) bool { return strings.Contains(text, secret) }):
		return "", refuse("it carries a token of the guest")
	}
	project, err := Open(ctx, run.Project)
	if err != nil {
		return "", err
	}
	before, err := project.git().files(ctx, run.Commit)
	if err != nil {
		return "", err
	}
	var changes []change
	file := notesFile(state, run.ID)
	none := errors.New("this is the first note")
	if earlier, err := checkFile(ctx, file, run, none); err == nil {
		changes, err = earlier.changes, earlier.close()
		if err != nil {
			return "", err
		}
	} else if err != none {
		return "", err
	}
	changes = slices.DeleteFunc(changes, func(c change) bool { return c.path == path })
	if len(changes) == maxNotes {
		return "", refuse("a run may propose %d notes", maxNotes)
	}
	note := change{path: path, old: before[path], new: entry{fileMode, project.blob(content)}, content: content}
	if note.old == note.new {
		return "", refuse("the project already has this very note")
	}
	patch, err := project.write(ctx, run.Commit, before, append(changes, note))
	if err != nil {
		return "", err
	}
	// As with a guest's own patch, only what was read back is kept.
	c, err := project.check(ctx, run.Commit, patch)
	if err != nil {
		return "", err
	}
	return path, errors.Join(c.close(), keep(file, patch))
}

// blob is the ID that Git gives to contents.
func (p *Project) blob(content []byte) string {
	h := sha1.New()
	if p.format == "sha256" {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// write returns the patch that makes these changes.
func (p *Project) write(ctx context.Context, base string, before tree, changes []change) (patch []byte, err error) {
	c, err := p.scratch(base)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	c.changes = changes
	if err := c.hold(ctx, before); err != nil {
		return nil, err
	}
	return c.scratch.run(ctx, nil, "diff-tree", "-r", "-p", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", c.base, c.tree)
}

// checkNotes checks the notes a run proposes.
func checkNotes(ctx context.Context, state string, run ledger.Run) (*checked, error) {
	return checkFile(ctx, notesFile(state, run.ID), run, fmt.Errorf("run %s proposes no notes", run.ID))
}

// ReviewNotes writes the notes a run proposes to w for the owner to read. It changes
// nothing.
func ReviewNotes(ctx context.Context, records *ledger.Ledger, state, id string, w io.Writer) error {
	run, err := records.Get(ctx, id)
	if err != nil {
		return err
	}
	c, err := checkNotes(ctx, state, run)
	if err != nil {
		return err
	}
	return errors.Join(c.show(ctx, w), c.close())
}

// LandNotes puts the notes of a run that is over on a new branch of its project, and
// returns the branch. Doing it again finds that branch there. Only the owner's own
// command may call it.
func LandNotes(ctx context.Context, records *ledger.Ledger, state, id string) (branch string, err error) {
	run, err := records.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if run.Ended.IsZero() {
		return "", fmt.Errorf("run %s is %s, so its notes can still change", id, run.State)
	}
	c, err := checkNotes(ctx, state, run)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	branch = "bulkhead-notes/" + run.ID
	_, err = c.land(ctx, branch, fmt.Sprintf("Add notes from Bulkhead run %s\n", run.ID), run.Ended)
	return branch, err
}
