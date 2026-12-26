package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/ledger"
)

// Records is the file with the run records in a state folder.
func Records(state string) string { return filepath.Join(state, "runs.db") }

func patchFile(state, id string) string { return filepath.Join(state, "patches", id+".patch") }

// keep puts a patch in the place of the one before, never half of it.
func keep(file string, patch []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(file+".new", patch, 0o600); err != nil {
		return err
	}
	return os.Rename(file+".new", file)
}

// Collect brings a run's patch out of its guest, checks it, keeps it in the state
// folder and returns what is in it. folder is where CopyIn put the project. The run
// must not be Done yet: from then on its patch stays as the owner reviews it.
//
// secrets are what the guest held and must not come out. A patch that carries one
// is refused, but a guest can write a secret so that nobody recognizes it.
func Collect(ctx context.Context, e engine.Engine, state string, run ledger.Run, folder string, secrets ...string) (Size, error) {
	if run.State == ledger.Done || run.State == ledger.Landed {
		return Size{}, fmt.Errorf("run %s is %s, so its patch cannot change", run.ID, run.State)
	}
	project, err := Open(ctx, run.Project)
	if err != nil {
		return Size{}, err
	}
	file := patchFile(state, run.ID)
	// A run that went on after a stop left one. If the new patch is refused, the
	// old one must not pass for it.
	if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Size{}, err
	}
	patch, err := takeOut(ctx, e, run.Guest, folder, run.Commit)
	if err != nil {
		return Size{}, err
	}
	c, err := project.check(ctx, run.Commit, patch)
	if err != nil {
		return Size{}, err
	}
	carries := c.carries(patch, secrets)
	if err := c.close(); err != nil {
		return Size{}, err
	}
	if carries {
		return Size{}, refuse("it carries a token of the guest")
	}
	return c.size(patch), keep(file, patch)
}

// checkRun checks a run's kept patch again, so nothing rests on what was found
// before.
func checkRun(ctx context.Context, state string, run ledger.Run) (*checked, error) {
	return checkFile(ctx, patchFile(state, run.ID), run, fmt.Errorf("run %s has no patch", run.ID))
}

// checkFile checks the patch in a file, and fails with missing if there is none.
func checkFile(ctx context.Context, name string, run ledger.Run, missing error) (*checked, error) {
	file, err := os.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, missing
	} else if err != nil {
		return nil, err
	}
	defer file.Close()
	patch, err := io.ReadAll(io.LimitReader(file, MaxPatch+1))
	if err != nil {
		return nil, err
	}
	project, err := Open(ctx, run.Project)
	if err != nil {
		return nil, err
	}
	return project.check(ctx, run.Commit, patch)
}

// Review writes a run's patch to w for the owner to read. It changes nothing.
func Review(ctx context.Context, records *ledger.Ledger, state, id string, w io.Writer) error {
	run, err := records.Get(ctx, id)
	if err != nil {
		return err
	}
	c, err := checkRun(ctx, state, run)
	if err != nil {
		return err
	}
	switch {
	case run.State == ledger.Stopped:
		fmt.Fprintf(w, "This run is stopped, and this is what it did so far: %s\n\n", Printable([]byte(run.Problem)))
	case run.Problem != "":
		fmt.Fprintf(w, "This run did not end well: %s\n\n", Printable([]byte(run.Problem)))
	}
	return errors.Join(c.show(ctx, w), c.close())
}

// Land puts a run's patch on a new branch of its project, marks the run as
// landed and returns the branch. Only the owner's own command may call it.
func Land(ctx context.Context, records *ledger.Ledger, state, id string) (branch string, err error) {
	run, err := records.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if err := run.MayLand(); err != nil {
		return "", err
	}
	branch = "bulkhead/" + run.ID
	// Before the record, and not during its update, which would keep the daemon
	// from its records. If only the record fails, landing again makes the same
	// commit and finds the branch there.
	if _, err := commit(ctx, state, run, branch); err != nil {
		return "", err
	}
	return branch, records.Update(ctx, id, func(r *ledger.Run) error {
		r.State = ledger.Landed
		return nil
	})
}

// Propose puts a run's patch on a branch of its own, for the checks it needs
// before it may land. It is the very commit that Land would make. Doing it again
// returns the same. Only the owner's own command may call it.
func Propose(ctx context.Context, state string, run ledger.Run) (branch, id string, err error) {
	if run.State != ledger.Done && run.State != ledger.Landed {
		return "", "", fmt.Errorf("run %s is %s, so its patch can still change", run.ID, run.State)
	}
	branch = "bulkhead-proof/" + run.ID
	id, err = commit(ctx, state, run, branch)
	return branch, id, err
}

// commit checks a run's patch and puts it on a branch.
func commit(ctx context.Context, state string, run ledger.Run, branch string) (id string, err error) {
	c, err := checkRun(ctx, state, run)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	message := fmt.Sprintf("%s\n\nMade by Bulkhead run %s.\n", run.Goal, run.ID)
	return c.land(ctx, branch, message, run.Ended)
}
