package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// Project is a Git project on the Mac.
type Project struct {
	// GitDir is the folder that holds the project's history. All worktrees share
	// it and it outlives them, so it is what a run record keeps as its Project.
	GitDir string

	dir     string // what Open was given; a worktree has a HEAD of its own
	objects string
	format  string
}

// Open finds the project that dir belongs to: a working copy, any folder in one,
// a worktree or a GitDir.
func Open(ctx context.Context, dir string) (*Project, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	out, err := git{in: dir}.line(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir", "--git-path", "objects", "--show-object-format")
	if err != nil {
		return nil, fmt.Errorf("%s is not a Git project: %w", dir, err)
	}
	said := strings.Split(out, "\n")
	if len(said) != 3 {
		return nil, fmt.Errorf("cannot find the Git folder of %s: git said %q", dir, out)
	}
	return &Project{GitDir: said[0], dir: dir, objects: said[1], format: said[2]}, nil
}

func (p *Project) git() git { return git{dir: p.GitDir} }

// Commit returns the full ID of a commit, which may be anything Git takes for
// one, such as HEAD.
func (p *Project) Commit(ctx context.Context, commit string) (string, error) {
	id, err := git{in: p.dir}.line(ctx, "rev-parse", "--verify", "--end-of-options", commit+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("no commit %q in %s: %w", commit, p.dir, err)
	}
	return id, nil
}

// File returns the contents of one file at a commit, or nil if there is none.
func (p *Project) File(ctx context.Context, commit, path string) ([]byte, error) {
	files, err := p.git().files(ctx, commit)
	if err != nil {
		return nil, err
	}
	found, ok := files[path]
	if !ok {
		return nil, nil
	}
	if found.mode == linkMode || found.mode == submoduleMode {
		return nil, fmt.Errorf("%s is not a file in the project", path)
	}
	contents, err := p.git().blobs(ctx, found.id)
	return contents[found.id], err
}

// CopyIn puts a fresh clone of the project at a commit into a running guest, at
// folder, and returns the commit's full ID. commit may be anything Git takes for
// one, such as HEAD.
//
// The clone holds that commit and its history. It has no other branch, no
// remote, no setting and no hook of the project, and nothing in it points back
// to the Mac. Files that Git LFS keeps elsewhere arrive as their pointers.
func (p *Project) CopyIn(ctx context.Context, e engine.Engine, guest, folder, commit string) (string, error) {
	id, err := p.Commit(ctx, commit)
	if err != nil {
		return "", err
	}
	temp, err := os.MkdirTemp("", "bulkhead-clone-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	clone := filepath.Join(temp, "project")
	if err := p.clone(ctx, id, clone); err != nil {
		return "", fmt.Errorf("clone %s: %w", p.dir, err)
	}
	return id, e.CopyIn(ctx, guest, clone, folder)
}

func (p *Project) clone(ctx context.Context, commit, to string) error {
	files, err := p.git().files(ctx, commit)
	if err != nil {
		return err
	}
	// The Mac would write one file over the other, and the patch would then
	// remove one of them.
	key, err := sameNames(filepath.Join(filepath.Dir(to), "names"), files.paths())
	if err != nil {
		return err
	}
	for path, other := range files.clashes(key) {
		return fmt.Errorf("a Mac cannot hold both %q and %q", path, other)
	}
	if _, err := (git{}).run(ctx, nil, "init", "-q", "--template=", "--object-format="+p.format, "--initial-branch=bulkhead", to); err != nil {
		return err
	}
	in := git{dir: filepath.Join(to, ".git"), tree: to}
	// A fetch copies the objects. A clone of a folder would link to them, or name
	// the folder as its remote.
	_, err = in.run(ctx, nil, "fetch", "-q", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--update-shallow",
		p.GitDir, commit+":refs/bulkhead/start")
	if err != nil {
		return err
	}
	if _, err := in.run(ctx, nil, "checkout", "-q", "-B", "bulkhead", commit); err != nil {
		return err
	}
	// git init noted how the Mac's disk treats names. The guest's differs.
	return errors.Join(in.unset(ctx, "core.ignorecase"), in.unset(ctx, "core.precomposeunicode"))
}
