package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// takeOut has a guest write down all it changed since commit, and returns that.
// Whatever the guest's Git does there, only the bytes of one file come back.
func takeOut(ctx context.Context, e engine.Engine, guest, folder, commit string) ([]byte, error) {
	file := folder + ".patch"
	for _, args := range [][]string{
		{"add", "-A"},
		{"-c", "core.quotePath=true", "-c", "diff.suppressBlankEmpty=false", "diff", "--cached", "--binary", "--full-index", "--no-renames", "--no-color",
			"--no-ext-diff", "--no-textconv", "--submodule=short", "--no-relative", "--unified=3",
			"--src-prefix=a/", "--dst-prefix=b/", "--output=" + file, commit, "--"},
	} {
		// Far more than anybody is shown: a secret cut in half at its end could no
		// longer be found and taken out.
		said := &engine.Head{Room: 64 << 10}
		status, err := e.Exec(ctx, guest, engine.Command{Args: append([]string{"git", "-C", folder}, args...), Stderr: said})
		if err != nil {
			return nil, err
		}
		if status != 0 {
			return nil, fmt.Errorf("the guest could not make a patch: git ended with status %d: %s", status, Printable(said.Bytes()))
		}
	}
	var patch bytes.Buffer
	err := e.CopyOut(ctx, guest, file, &patch, MaxPatch)
	if errors.Is(err, engine.ErrTooLarge) {
		return nil, refuse("it is over %d bytes: %w", MaxPatch, err)
	}
	return patch.Bytes(), err
}

// checked is a patch that kept every rule, applied to a scratch copy of the
// project's files. The project has none of it yet.
type checked struct {
	project *Project
	base    string // the commit the run started from
	tree    string // Git's ID of all files after the patch
	changes []change
	folder  string
	scratch git
}

// check holds a patch to every rule. The caller must close what it returns.
func (p *Project) check(ctx context.Context, base string, patch []byte) (*checked, error) {
	c, err := p.scratch(base)
	if err != nil {
		return nil, err
	}
	if err := c.apply(ctx, patch); err != nil {
		return nil, errors.Join(err, c.close())
	}
	return c, nil
}

// scratch makes the place where a patch is applied. The caller must close it.
func (p *Project) scratch(base string) (*checked, error) {
	folder, err := os.MkdirTemp("", "bulkhead-patch-")
	return &checked{project: p, base: base, folder: folder, scratch: git{dir: filepath.Join(folder, "git")}}, err
}

func (c *checked) close() error { return os.RemoveAll(c.folder) }

func (c *checked) apply(ctx context.Context, patch []byte) error {
	before, err := c.project.git().files(ctx, c.base)
	if err != nil {
		return err
	}
	if c.changes, err = parse(patch, before, c.read(ctx)); err != nil {
		return err
	}
	return c.hold(ctx, before)
}

// read returns a function that reads the project's own files.
func (c *checked) read(ctx context.Context) func(id string) ([]byte, error) {
	return func(id string) ([]byte, error) {
		contents, err := c.project.git().blobs(ctx, id)
		return contents[id], err
	}
}

// hold holds the changes to every rule and makes the finished files. before is the
// project without them.
func (c *checked) hold(ctx context.Context, before tree) error {
	owner := c.project.git()
	order(c.changes)

	targets := map[entry]string{}
	var ids []string
	for _, link := range before.links() {
		ids = append(ids, before[link].id)
	}
	contents, err := owner.blobs(ctx, ids...)
	if err != nil {
		return err
	}
	for _, id := range ids {
		targets[entry{linkMode, id}] = string(contents[id])
	}
	for _, change := range c.changes {
		if change.new.mode == linkMode && change.content != nil {
			targets[change.new] = string(change.content)
		}
	}
	after := before.with(c.changes)
	key, err := sameNames(filepath.Join(c.folder, "names"), before.paths(), after.paths(), slices.Collect(maps.Values(targets)))
	if errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.EILSEQ) {
		return refuse("%w", err)
	}
	if err != nil {
		return err // the disk's fault, such as no room, and not the patch's
	}
	err = checkChanges(before, after, c.changes, key,
		func(link entry) string { return targets[link] },
		func(old entry) ([]byte, error) { return c.read(ctx)(old.id) })
	if err != nil {
		return err
	}
	return c.store(ctx, after)
}

// carries reports whether a secret is in the patch or in a file it makes. The
// patch itself holds large and binary files only in a packed form.
func (c *checked) carries(patch []byte, secrets []string) bool {
	return slices.ContainsFunc(secrets, func(secret string) bool {
		return bytes.Contains(patch, []byte(secret)) || slices.ContainsFunc(c.changes, func(change change) bool {
			return bytes.Contains(change.content, []byte(secret)) || strings.Contains(change.path, secret)
		})
	})
}

// store gives the finished files to Git, in a scratch folder that can read the
// project's objects and writes only its own. after is what the files must be.
func (c *checked) store(ctx context.Context, after tree) error {
	if _, err := (git{}).run(ctx, nil, "init", "-q", "--bare", "--template=", "--object-format="+c.project.format, c.scratch.dir); err != nil {
		return err
	}
	info := filepath.Join(c.scratch.dir, "objects", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(c.project.objects+"\n"), 0o600); err != nil {
		return err
	}

	var names, gone, there strings.Builder
	var written []change
	for i, change := range c.changes {
		if change.new == (entry{}) {
			fmt.Fprintf(&gone, "0 %s\t%s\x00", strings.Repeat("0", len(change.old.id)), change.path)
			continue
		}
		fmt.Fprintf(&there, "%s %s\t%s\x00", change.new.mode, change.new.id, change.path)
		if change.content == nil {
			continue
		}
		name := filepath.Join(c.folder, strconv.Itoa(i))
		if err := os.WriteFile(name, change.content, 0o600); err != nil {
			return err
		}
		fmt.Fprintln(&names, name)
		written = append(written, change)
	}
	out, err := c.scratch.run(ctx, strings.NewReader(names.String()), "hash-object", "-w", "--no-filters", "--stdin-paths")
	if err != nil {
		return err
	}
	ids := strings.Fields(string(out))
	if len(ids) != len(written) {
		return fmt.Errorf("git hash-object stored %d files of %d", len(ids), len(written))
	}
	for i, change := range written {
		// The patch says what each file must become, so a fault in how this
		// package reads patches ends here and not in the project.
		if ids[i] != change.new.id {
			return refuse("%q does not become the file it says", change.path)
		}
	}
	if _, err := c.scratch.run(ctx, nil, "read-tree", c.base); err != nil {
		return err
	}
	// Removals come first, so that a file may make way for a folder.
	if _, err := c.scratch.run(ctx, strings.NewReader(gone.String()+there.String()), "update-index", "-z", "--index-info"); err != nil {
		return refuse("Git does not take it: %w", err)
	}
	if c.tree, err = c.scratch.line(ctx, "write-tree"); err != nil {
		return err
	}
	// Git leaves out a path it holds for dangerous, and still ends with status 0.
	stored, err := c.scratch.files(ctx, c.tree)
	if err != nil {
		return err
	}
	for path, file := range after {
		if stored[path] != file {
			return refuse("Git does not take the path %q", path)
		}
	}
	if len(stored) != len(after) {
		return refuse("Git keeps %d files of it, not %d", len(stored), len(after))
	}
	return nil
}

// Size is what a patch comes to, worked out on the Mac.
type Size struct {
	// Files say what happens to each file, safe to show. The kinds of change that
	// can run by themselves come first.
	Files []string
	Bytes int // of the patch
}

func (c *checked) size(patch []byte) Size {
	s := Size{Bytes: len(patch)}
	for _, change := range c.changes {
		what := "changed"
		if change.old == (entry{}) {
			what = "new"
		} else if change.new == (entry{}) {
			what = "removed"
		}
		s.Files = append(s.Files, fmt.Sprintf("%-8s %s", what, Printable([]byte(change.path))))
	}
	return s
}

// show writes the whole diff to w, with the changes that can run by themselves
// first. All that came from the guest is made printable.
func (c *checked) show(ctx context.Context, w io.Writer) error {
	var first, rest strings.Builder
	for _, change := range c.changes {
		what := "changed"
		switch {
		case change.old == (entry{}):
			what = "new"
		case change.new == (entry{}):
			what = "removed"
		case change.old.mode != change.new.mode:
			what = "changed, mode " + change.old.mode + " to " + change.new.mode
		}
		if change.new.mode == executableMode {
			what += ", can be run"
		}
		if change.new.mode == linkMode && change.content != nil {
			what += ", leads to " + Printable(change.content)
		}
		if change.hides() {
			what += ", binary, content not shown"
		}
		name := Printable([]byte(change.path))
		if kind := change.kind(); kind != "" {
			fmt.Fprintf(&first, "  %-12s  %s (%s)\n", kind, name, what)
		} else {
			fmt.Fprintf(&rest, "  %s (%s)\n", name, what)
		}
	}
	fmt.Fprintf(w, "Files changed since %.12s: %d\n", c.base, len(c.changes))
	if first.Len() > 0 {
		fmt.Fprintf(w, "\nLook at these first:\n%s", first.String())
	}
	if rest.Len() > 0 {
		fmt.Fprintf(w, "\nOther changes:\n%s", rest.String())
	}
	// Git shows files by path, so each call gets files of one rank. The number
	// keeps the paths, which have up to maxPath bytes each, within a command line.
	for rest := c.changes; len(rest) > 0; {
		n := 1
		for n < len(rest) && n < 200 && rest[n].rank() == rest[0].rank() {
			n++
		}
		paths := []string{c.base, c.tree, "--"}
		for _, change := range rest[:n] {
			paths = append(paths, change.path)
		}
		// Git says nothing about a path that matches no file, and the owner would
		// land a change that review did not show.
		names, err := c.scratch.run(ctx, nil, append([]string{"diff-tree", "-r", "-z", "--name-only", "--no-renames"}, paths...)...)
		if err != nil {
			return err
		}
		found := strings.Split(string(names), "\x00")
		for _, change := range rest[:n] {
			if !slices.Contains(found, change.path) {
				return fmt.Errorf("git does not show the change to %q", change.path)
			}
		}
		args := []string{"diff-tree", "-r", "-p", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color"}
		if !rest[0].hides() {
			// One zero byte makes Git call a file binary and hide it, but a shell or
			// a browser still runs it.
			args = append(args, "--text")
		}
		rest = rest[n:]
		diff, err := c.scratch.run(ctx, nil, append(args, paths...)...)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "\n%s", Printable(diff)); err != nil {
			return err
		}
	}
	return nil
}

// hides reports whether review leaves the content out. It never does for a file
// that can run by itself.
func (c change) hides() bool { return c.hidden && c.kind() == "" }

// Printable makes text safe to show in a terminal. Control characters could
// redraw what the owner reads, invisible ones reorder it, and some spaces look
// like the ordinary one but do not work like it.
func Printable(text []byte) string {
	var out strings.Builder
	for len(text) > 0 {
		r, size := utf8.DecodeRune(text)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&out, "<%02X>", text[0])
		case r == '\n' || r == '\t' || unicode.IsPrint(r):
			out.WriteRune(r)
		default:
			fmt.Fprintf(&out, "<%U>", r)
		}
		text = text[size:]
	}
	return out.String()
}

// land puts the files on a new branch of the project, one commit after the one
// the run started from, and returns that commit. Doing it again after a crash finds the branch there.
func (c *checked) land(ctx context.Context, branch, message string, when time.Time) (commit string, err error) {
	if len(c.changes) == 0 {
		return "", errors.New("the run changed nothing, so there is nothing to land")
	}
	out, err := c.scratch.runAt(ctx, when, strings.NewReader(message), "commit-tree", c.tree, "-p", c.base)
	if err != nil {
		return "", err
	}
	commit = strings.TrimSpace(string(out))
	objects, err := c.newObjects()
	if err != nil {
		return "", err
	}
	pack, err := c.scratch.run(ctx, strings.NewReader(objects), "pack-objects", "-q", "--stdout")
	if err != nil {
		return "", err
	}
	owner := c.project.git()
	if _, err := owner.run(ctx, bytes.NewReader(pack), "unpack-objects", "-q"); err != nil {
		return "", err
	}
	if owner, err = owner.withoutHooks(ctx); err != nil {
		return "", err
	}
	ref := "refs/heads/" + branch
	// All zeros: the branch must not be there, so no work on it is lost.
	if _, err := owner.run(ctx, nil, "update-ref", ref, commit, strings.Repeat("0", len(commit))); err != nil {
		if there, _ := owner.line(ctx, "rev-parse", "--verify", "-q", ref); there != commit {
			return "", fmt.Errorf("cannot make the branch %s: %w", branch, err)
		}
	}
	return commit, nil
}

// newObjects lists what the scratch folder holds that the project may not.
func (c *checked) newObjects() (string, error) {
	files, err := filepath.Glob(filepath.Join(c.scratch.dir, "objects", "[0-9a-f][0-9a-f]", "*"))
	var ids strings.Builder
	for _, file := range files {
		fmt.Fprintln(&ids, filepath.Base(filepath.Dir(file))+filepath.Base(file))
	}
	return ids.String(), err
}
