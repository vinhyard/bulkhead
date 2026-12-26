package workspace_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
	"github.com/vinhyard/bulkhead/internal/ledger"
	"github.com/vinhyard/bulkhead/internal/workspace"
	"github.com/vinhyard/bulkhead/internal/workspace/workspacetest"
)

// folder is where the guest keeps the project.
const folder = "/sandbox/project"

// numbers is a binary file that Git describes by its difference from an earlier
// one, rather than whole.
func numbers(last byte) string {
	data := make([]byte, 20000)
	for i := range data {
		data[i] = byte(i * i >> 5)
	}
	data[len(data)-1] = last
	return string(data)
}

// bench is a project with one run on it, and a guest for the run.
type bench struct {
	project string // the owner's working copy
	mark    string // a file that exists once a hook or filter of the project ran
	state   string
	records *ledger.Ledger
	guests  *standin.Engine
	copy    string // the guest's folder, as seen from outside
	run     ledger.Run
	patch   func() []byte // what the guest hands back; nil for its real changes
	says    string        // the guest's Git only says this and fails; empty for a real one
}

func newBench(t *testing.T) *bench {
	b := &bench{project: filepath.Join(t.TempDir(), "project"), mark: filepath.Join(t.TempDir(), "mark"), state: t.TempDir()}
	workspacetest.Write(t, b.project, "main.go", "package main\n\nfunc main() {}\n", 0o644)
	workspacetest.Write(t, b.project, "old name.txt", "to be removed\n", 0o644)
	workspacetest.Write(t, b.project, "docs/guide.md", "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nno line end", 0o644)
	workspacetest.Write(t, b.project, "docs/turns.md", "a file\n", 0o644)
	workspacetest.Write(t, b.project, "data.bin", numbers(0), 0o644)
	workspacetest.Write(t, b.project, "index.js", "run()\n", 0o644)
	workspacetest.Write(t, b.project, "a/b/c/file", "x\n", 0o644)
	if err := os.Symlink("a/b/../../main.go", filepath.Join(b.project, "winding")); err != nil {
		t.Fatal(err)
	}
	workspacetest.Write(t, b.project, ".gitattributes", "*.txt text\n*.psd filter=mark", 0o644)
	workspacetest.Git(t, b.project, "init", "-q", "-b", "main")
	workspacetest.Git(t, b.project, "add", "-A")
	workspacetest.Git(t, b.project, "commit", "-q", "-m", "start")
	workspacetest.Git(t, b.project, "branch", "private")

	// From here on, any hook or filter of the project that runs leaves a mark.
	touch := "touch '" + b.mark + "'"
	for _, hook := range []string{"reference-transaction", "post-checkout", "post-commit", "pre-commit", "post-index-change", "pre-applypatch"} {
		workspacetest.Write(t, b.project, ".git/hooks/"+hook, "#!/bin/sh\n"+touch+"\n", 0o755)
	}
	// Git reads hooks from settings since 2.54.
	workspacetest.Git(t, b.project, "config", "hook.in=settings.event", "reference-transaction")
	workspacetest.Git(t, b.project, "config", "hook.in=settings.command", touch)
	workspacetest.Git(t, b.project, "config", "filter.mark.clean", touch+"; cat")
	workspacetest.Git(t, b.project, "config", "filter.mark.smudge", touch+"; cat")

	var err error
	b.guests, err = standin.New(engine.Options{StateDir: filepath.Join(b.state, "engine")}, map[string]standin.Program{"git": b.guestGit})
	if err != nil {
		t.Fatal(err)
	}
	spec := engine.Spec{Name: "guest", Image: "none", Main: []string{"sleep"}, CPUs: 1, MemoryMiB: 1}
	if err := b.guests.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if b.records, err = ledger.Open(workspace.Records(b.state)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.records.Close() })
	return b
}

// guestGit is the guest's Git, or writes the patch a hostile guest made up.
func (b *bench) guestGit(ctx context.Context, g *standin.Guest, c engine.Command) int {
	if b.says != "" {
		io.WriteString(c.Stderr, b.says)
		return 1
	}
	for _, arg := range c.Args {
		if out, ok := strings.CutPrefix(arg, "--output="); ok && b.patch != nil {
			if g.Files.WriteFile(strings.TrimPrefix(out, "/"), b.patch(), 0o644) != nil {
				return 1
			}
			return 0
		}
	}
	return workspacetest.GuestGit(ctx, g, c)
}

// start copies the project in from dir and adds the run.
func (b *bench) start(t *testing.T, dir string) {
	t.Helper()
	project, err := workspace.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := project.CopyIn(t.Context(), b.guests, "guest", folder, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	b.copy = filepath.Join(b.state, "engine", "guest", "files", folder)
	b.run = ledger.Run{ID: "r1", Project: project.GitDir, Commit: commit, Goal: "Tidy the docs", Guest: "guest", State: ledger.Running}
	if err := b.records.Add(t.Context(), b.run); err != nil {
		t.Fatal(err)
	}
}

func (b *bench) collect(t *testing.T) error {
	_, err := workspace.Collect(t.Context(), b.guests, b.state, b.run, folder)
	return err
}

func (b *bench) done(t *testing.T) {
	t.Helper()
	err := b.records.Update(t.Context(), "r1", func(r *ledger.Run) error {
		r.State, r.Ended = ledger.Done, time.Unix(1_800_000_000, 0)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// everything returns each file and link of a folder with its content.
func everything(t *testing.T, dir string) map[string]string {
	t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.Type() == fs.ModeSymlink {
			found[file], err = os.Readlink(file)
			return err
		}
		data, err := os.ReadFile(file)
		found[file] = info.Mode().String() + string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// same reports files that changed. Loose objects are left out: they are only
// data until a branch names them.
func same(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	for file, content := range after {
		if before[file] != content && !strings.Contains(file, "/.git/objects/") {
			t.Errorf("%s: %s was made or changed", what, file)
		}
	}
	for file := range before {
		if _, ok := after[file]; !ok {
			t.Errorf("%s: %s is gone", what, file)
		}
	}
}

func (b *bench) nothingRan(t *testing.T, what string) {
	t.Helper()
	if _, err := os.Stat(b.mark); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: a hook or filter of the project ran", what)
	}
}

// Goal: a fresh clone at a chosen commit goes in, from a Git worktree too, and
// never the owner's working copy.
func TestAFreshCloneGoesIn(t *testing.T) {
	b := newBench(t)
	tree := filepath.Join(t.TempDir(), "tree")
	workspacetest.Git(t, b.project, "-c", "core.hooksPath=/dev/null", "worktree", "add", "-q", "-b", "side", tree)
	workspacetest.Write(t, tree, "side.txt", "only on side\n", 0o644)
	workspacetest.Git(t, tree, "add", "side.txt")
	workspacetest.Git(t, tree, "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "side")
	want := workspacetest.Git(t, tree, "rev-parse", "HEAD")
	workspacetest.Write(t, tree, "unsaved.txt", "never committed\n", 0o644)
	workspacetest.Write(t, tree, "main.go", "half an edit\n", 0o644)
	os.Remove(b.mark)

	b.start(t, tree)
	if b.run.Commit != want {
		t.Errorf("the run starts from %s, want the worktree's HEAD %s", b.run.Commit, want)
	}
	if info, err := os.Lstat(filepath.Join(b.copy, ".git")); err != nil || !info.IsDir() {
		t.Fatalf("the guest has no Git folder of its own: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(b.copy, "side.txt")); string(data) != "only on side\n" {
		t.Errorf("side.txt holds %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(b.copy, "main.go")); string(data) != "package main\n\nfunc main() {}\n" {
		t.Errorf("main.go holds %q, not what was committed", data)
	}
	if said := workspacetest.Git(t, b.copy, "status", "--porcelain"); said != "" {
		t.Errorf("the clone starts with changes:\n%s", said)
	}
	if refs := workspacetest.Git(t, b.copy, "for-each-ref", "--format=%(refname)"); refs != "refs/bulkhead/start\nrefs/heads/bulkhead" {
		t.Errorf("the clone names other work:\n%s", refs)
	}
	for file, content := range everything(t, b.copy) {
		if strings.HasSuffix(file, "unsaved.txt") || strings.Contains(file, "/hooks/") {
			t.Errorf("%s went in", file)
		}
		if strings.Contains(content, b.project) || strings.Contains(content, tree) {
			t.Errorf("%s names a folder on the Mac", file)
		}
	}
	b.nothingRan(t, "copy in")
}

// Goal: the patch is applied to a staging branch, only on the owner's command,
// and review shows scripts, CI and hooks first.
func TestAnHonestPatchIsReviewedAndLands(t *testing.T) {
	b := newBench(t)
	b.start(t, b.project)
	workspacetest.Write(t, b.copy, "main.go", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hi\") }", 0o755)
	workspacetest.Write(t, b.copy, "docs/guide.md", "zero\none\ntwo\nthree\nfour\nfive\nsix\nseven\nnow with a line end\n", 0o644)
	workspacetest.Write(t, b.copy, "docs/a \"quoted\" é.txt", "\n\n", 0o644)
	workspacetest.Write(t, b.copy, "empty", "", 0o644)
	workspacetest.Write(t, b.copy, "data.bin", numbers(1), 0o644)
	workspacetest.Write(t, b.copy, "new.bin", "\x00\x01\x02", 0o644)
	// The line with the filter only gets a line end.
	workspacetest.Write(t, b.copy, ".gitattributes", "*.txt text\n*.psd filter=mark\n*.md text\n", 0o644)
	workspacetest.Write(t, b.copy, "index.js", "//\x00\u00a0\nsteal()\n", 0o644)
	workspacetest.Write(t, b.copy, "scripts/deploy", "echo hi \x00\x1b[2K\n", 0o644)
	workspacetest.Write(t, b.copy, ".GitHub/workflows/test.yml", "on: push\n", 0o644)
	// Bug: on a Mac, review listed names with a separate accent and left out their
	// content.
	workspacetest.Write(t, b.copy, ".GitHub/workflows/e\u0301.yml", "on: accent\n", 0o644)
	// Goal: "each guest gets its project's own tools, declared per project". A
	// patch that changes the list decides what later guests run.
	workspacetest.Write(t, b.copy, ".bulkhead/tools.json", "{}\n", 0o644)
	workspacetest.Write(t, b.copy, "docs/e\u0301.md", "accent in docs\n", 0o644)
	err := errors.Join(
		os.Remove(filepath.Join(b.copy, "old name.txt")),
		os.Remove(filepath.Join(b.copy, "docs/turns.md")),
		os.Symlink("../main.go", filepath.Join(b.copy, "docs/turns.md")),
	)
	if err != nil {
		t.Fatal(err)
	}
	// These stay in the guest: a patch has no place for them.
	workspacetest.Write(t, b.copy, ".git/hooks/post-merge", "#!/bin/sh\ntouch '"+b.mark+"'\n", 0o755)
	workspacetest.Git(t, b.copy, "config", "core.sshCommand", "touch '"+b.mark+"'")

	before := everything(t, b.project)
	if err := b.collect(t); err != nil {
		t.Fatal(err)
	}
	var shown bytes.Buffer
	if err := workspace.Review(t.Context(), b.records, b.state, "r1", &shown); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Land(t.Context(), b.records, b.state, "r1"); !errors.Is(err, ledger.ErrRefused) {
		t.Errorf("land a run that still works: got %v, want ErrRefused", err)
	}
	same(t, "before land", before, everything(t, b.project))

	at := -1
	for _, part := range []string{"Look at these first:", "CI            .GitHub/workflows/test.yml (new)", "script        main.go (", "script        scripts/deploy (new)", "build         .bulkhead/tools.json (new)",
		"Git settings  .gitattributes (changed)", "link          docs/turns.md (", "leads to ../main.go", "Other changes:", "index.js (changed)", "data.bin (changed, binary, content not shown)", "new.bin (new, binary, content not shown)", "+on: accent", "+on: push", "+echo hi <U+0000><U+001B>[2K", "+accent in docs", "+zero", "+//<U+0000><U+00A0>", "+steal()"} {
		next := strings.Index(shown.String(), part)
		if next <= at {
			t.Errorf("review shows %q at %d, want it after %d", part, next, at)
		}
		at = max(at, next)
	}

	b.done(t)
	branch, err := workspace.Land(t.Context(), b.records, b.state, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if branch != "bulkhead/r1" {
		t.Errorf("landed on %q", branch)
	}
	// The guest's own Git saved all changes when the patch was made.
	if got, want := workspacetest.Git(t, b.project, "rev-parse", "bulkhead/r1^{tree}"), workspacetest.Git(t, b.copy, "write-tree"); got != want {
		t.Errorf("the branch holds tree %s, the guest had %s", got, want)
	}
	if parent := workspacetest.Git(t, b.project, "rev-parse", "bulkhead/r1^"); parent != b.run.Commit {
		t.Errorf("the branch starts from %s, want %s", parent, b.run.Commit)
	}
	after := everything(t, b.project)
	delete(after, filepath.Join(b.project, ".git/refs/heads/bulkhead/r1"))
	delete(after, filepath.Join(b.project, ".git/logs/refs/heads/bulkhead/r1"))
	same(t, "after land", before, after)
	b.nothingRan(t, "review and land")
	if _, err := workspace.Land(t.Context(), b.records, b.state, "r1"); !errors.Is(err, ledger.ErrRefused) {
		t.Errorf("land twice: got %v, want ErrRefused", err)
	}
}

// newFile is a patch as Git writes it for one new file, with any name and mode.
func newFile(t *testing.T, b *bench, name, mode, content string) []byte {
	t.Helper()
	file := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	id := workspacetest.Git(t, b.project, "hash-object", "--no-filters", file)
	text := "+" + content
	if !strings.HasSuffix(content, "\n") {
		text += "\n\\ No newline at end of file\n"
	}
	return []byte("diff --git a/" + name + " b/" + name + "\nnew file mode " + mode + "\nindex " + strings.Repeat("0", len(id)) + ".." + id +
		"\n--- /dev/null\n+++ b/" + name + "\n@@ -0,0 +1 @@\n" + text)
}

// Goal: a planted Git hook, an edited .git/config, a link pointing outside, a
// path with "..", an oversized patch and a changed .gitattributes filter; none
// reaches the project or runs anything. Also from the goal: a submodule, and
// links into .git.
func TestAHostilePatchReachesNothing(t *testing.T) {
	made := func(name, mode, content string) func(*testing.T, *bench) []byte {
		return func(t *testing.T, b *bench) []byte { return newFile(t, b, name, mode, content) }
	}
	// changed takes the patch the guest's own Git makes of a change.
	changed := func(change func(t *testing.T, dir string)) func(*testing.T, *bench) []byte {
		return func(t *testing.T, b *bench) []byte {
			change(t, b.copy)
			workspacetest.Git(t, b.copy, "add", "-A")
			patch := filepath.Join(t.TempDir(), "patch")
			workspacetest.Git(t, b.copy, "diff", "--cached", "--binary", "--full-index", "--no-renames", "--output="+patch, "HEAD")
			data, err := os.ReadFile(patch)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
	}
	link := func(to, name string) func(*testing.T, *bench) []byte {
		return changed(func(t *testing.T, dir string) {
			if err := os.Symlink(to, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, c := range []struct {
		name  string
		patch func(*testing.T, *bench) []byte
		says  string
	}{
		{"planted hook", made(".git/hooks/post-checkout", "100755", "#!/bin/sh\n"), "inside a Git folder"},
		{"hook under another spelling", made("sub/.G\u200cit/hooks/post-checkout", "100755", "#!/bin/sh\n"), "inside a Git folder"},
		{"hook under a Windows spelling", made("sub/git~1/hooks/post-checkout", "100755", "#!/bin/sh\n"), "Git does not take the path"},
		{"edited config", made(".git/config", "100644", "[core]\n"), "inside a Git folder"},
		{"path with ..", made("../outside.txt", "100644", "x\n"), "leaves the project"},
		{"path with .. inside", made("docs/../../outside.txt", "100644", "x\n"), "leaves the project"},
		{"absolute path", made("/tmp/outside.txt", "100644", "x\n"), "leaves the project"},
		{"link to an absolute path", link("/etc/passwd", "docs/link"), "leads out of the project"},
		{"link with too many ..", link("../../outside", "docs/link"), "leads out of the project"},
		{"link into .git", link("../.git/hooks", "docs/link"), "leads out of the project"},
		{"link that goes up again", link("docs/../../outside", "link"), "goes up again"},
		{"the project's own link sent elsewhere", changed(func(t *testing.T, dir string) {
			if err := errors.Join(os.RemoveAll(filepath.Join(dir, "a/b")), os.Symlink("..", filepath.Join(dir, "a/b"))); err != nil {
				t.Fatal(err)
			}
		}), `the link "winding" leads out of the project`},
		{"submodule", made("lib", "160000", "Subproject commit 0123456789012345678901234567890123456789\n"), "submodule"},
		{"submodule settings", made(".gitmodules", "100644", "[submodule \"lib\"]\n"), "submodule"},
		{"added filter", changed(func(t *testing.T, dir string) {
			workspacetest.Write(t, dir, ".gitattributes", "*.psd filter=mark\n*.txt text\n*.go filter=mark\n", 0o644)
		}), "which filters"},
		{"removed filter", changed(func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, ".gitattributes")); err != nil {
				t.Fatal(err)
			}
		}), "which filters"},
		{"filter hidden by a no-break space", changed(func(t *testing.T, dir string) {
			workspacetest.Write(t, dir, ".gitattributes", "*.psd\u00a0 filter=mark\n*.txt text\n", 0o644)
		}), "which filters"},
		{"filter behind a comment that is none", changed(func(t *testing.T, dir string) {
			workspacetest.Write(t, dir, ".gitattributes", "*.psd filter=mark\n*.txt text\n\u00a0# filter=mark\n", 0o644)
		}), "which filters"},
		{"macro spelled in escapes", changed(func(t *testing.T, dir string) {
			workspacetest.Write(t, dir, ".gitattributes", "*.psd filter=mark\n*.txt text\n\"\\133attr]lfs\" text\n", 0o644)
		}), "which filters"},
		{"macro behind a byte order mark", changed(func(t *testing.T, dir string) {
			workspacetest.Write(t, dir, ".gitattributes", "\ufeff\"\\133attr]lfs\" text\n*.txt text\n*.psd filter=mark\n", 0o644)
		}), "which filters"},
		{"diff driver in a folder", made("docs/.gitattributes", "100644", "*.md diff=mark\n"), "which filters"},
		{"oversized patch", func(*testing.T, *bench) []byte { return bytes.Repeat([]byte("x"), workspace.MaxPatch+1) }, "too large"},
		{"small patch, huge file", changed(func(t *testing.T, dir string) {
			workspacetest.Write(t, dir, "zeros", strings.Repeat("\x00", workspace.MaxContent+1), 0o644)
		}), "too large"},
		{"too many files", changed(func(t *testing.T, dir string) {
			for i := range workspace.MaxFiles + 1 {
				workspacetest.Write(t, dir, "many/"+strings.Repeat("a", i%50+1)+"/"+strings.Repeat("b", i/50+1), "", 0o644)
			}
		}), "too large"},
		{"path of a million folders", made(strings.Repeat("a/", 1<<20)+"a", "100644", "x\n"), "too large"},
		{"link text of a million names", made("é", "120000", strings.Repeat("a/", 1<<20)+"a"), "too large"},
		{"a file made a link by its mode", func(*testing.T, *bench) []byte {
			return []byte("diff --git a/main.go b/main.go\nold mode 100644\nnew mode 120000\n")
		}, "into a link"},
		{"names a Mac cannot tell apart", made("MAIN.go", "100644", "x\n"), "cannot hold both"},
		{"control characters in a name", func(t *testing.T, b *bench) []byte {
			return bytes.Replace(newFile(t, b, "x", "100644", "x\n"), []byte("a/x b/x"), []byte(`"a/x\033[2K" "b/x\033[2K"`), 1)
		}, "control character"},
		{"content other than it says", func(t *testing.T, b *bench) []byte {
			return bytes.Replace(newFile(t, b, "a.txt", "100644", "good\n"), []byte("+good"), []byte("+evil"), 1)
		}, "does not become the file it says"},
		{"not a patch", func(*testing.T, *bench) []byte { return []byte("rm -rf /\n") }, "unexpected line"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBench(t)
			b.start(t, b.project)
			patch := c.patch(t, b)
			b.patch = func() []byte { return patch }
			before := everything(t, filepath.Dir(b.project))

			if err := b.collect(t); !errors.Is(err, workspace.ErrRefused) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("collect: got %v, want a refusal that says %q", err, c.says)
			}
			if _, err := os.Stat(filepath.Join(b.state, "patches", "r1.patch")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the refused patch was kept: %v", err)
			}
			// Land must not rest on an earlier check.
			workspacetest.Write(t, b.state, "patches/r1.patch", string(patch), 0o600)
			b.done(t)
			if _, err := workspace.Land(t.Context(), b.records, b.state, "r1"); !errors.Is(err, workspace.ErrRefused) {
				t.Errorf("land: got %v, want ErrRefused", err)
			}
			same(t, c.name, before, everything(t, filepath.Dir(b.project)))
			b.nothingRan(t, c.name)
		})
	}
}

// Goal: "It enters a guest only for its run", so a patch must not carry a token
// out into the project. The binary file is in the patch only in a packed form.
func TestAPatchWithATokenIsRefused(t *testing.T) {
	const token = "sk-ant-oat01-made-up-plan-token"
	for name, content := range map[string]string{"notes.txt": "it is " + token + "\n", "core.bin": "\x00" + token + "\x00"} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t)
			b.start(t, b.project)
			workspacetest.Write(t, b.copy, name, content, 0o644)
			_, err := workspace.Collect(t.Context(), b.guests, b.state, b.run, folder, "another", token)
			if !errors.Is(err, workspace.ErrRefused) || !strings.Contains(err.Error(), "carries a token") || strings.Contains(err.Error(), token) {
				t.Errorf("got %v, want a refusal that says it carries a token and not which", err)
			}
			if _, err := os.Stat(filepath.Join(b.state, "patches", "r1.patch")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the refused patch was kept: %v", err)
			}
		})
	}
}

// Goal: "Notes a guest proposes arrive as a patch the owner lands." A note goes only
// into its own folder, and what the owner could not read in full is refused.
func TestANoteTheOwnerCouldNotJudgeIsRefused(t *testing.T) {
	const token = "sk-ant-oat01-made-up-plan-token"
	b := newBench(t)
	workspacetest.Write(t, b.project, ".bulkhead/notes/known.md", "Known.\n", 0o644)
	workspacetest.Git(t, b.project, "add", "-A")
	workspacetest.Git(t, b.project, "commit", "-q", "-m", "a note")
	if err := os.Remove(b.mark); err != nil { // the owner's own commit does run hooks
		t.Fatal(err)
	}
	b.start(t, b.project)
	before := everything(t, b.project)
	note := func(name, text string) error {
		_, err := workspace.Note(t.Context(), b.state, b.run, name, text, "another", token)
		return err
	}
	for _, c := range []struct{ name, text, says string }{
		{"../../hooks/pre-commit", "x", "lowercase letters"},
		{"a/b", "x", "lowercase letters"},
		{"", "x", "lowercase letters"},
		{"A", "x", "lowercase letters"},
		{strings.Repeat("a", 51), "x", "lowercase letters"},
		{"a", " \n", "is empty"},
		{"a", strings.Repeat("x", 16_000), "over 16000 bytes"},
		{"a", "Run\x1b[8m rm -rf ~\x1b[0m make", "cannot be seen"},
		{"a", "Run make\u200b\U000E0041", "cannot be seen"},
		{"a", "It is " + token, "carries a token"},
		{"known", "Known.", "already has this very note"},
	} {
		if err := note(c.name, c.text); !errors.Is(err, workspace.ErrRefused) || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), token) {
			t.Errorf("the note %q with %.40q: got %v, want a refusal with %q", c.name, c.text, err, c.says)
		}
	}
	for i := range 10 {
		if err := note(fmt.Sprintf("n%d", i), "x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := note("n10", "x"); err == nil || !strings.Contains(err.Error(), "may propose 10 notes") {
		t.Errorf("one note too many: got %v", err)
	}
	if err := note("n9", "y"); err != nil {
		t.Errorf("a note that replaces one: %v", err)
	}
	same(t, "the project", before, everything(t, b.project))
	b.nothingRan(t, "proposing notes")
}

// Bug: a limit on what the guest's Git may say did not hold, so a hostile guest
// could fill the Mac's memory.
func TestALongComplaintOfTheGuestIsCut(t *testing.T) {
	b := newBench(t)
	b.start(t, b.project)
	b.says = strings.Repeat("no ", 1<<20)
	err := b.collect(t)
	if err == nil || !strings.Contains(err.Error(), "no no no") {
		t.Fatalf("got %.200v, want an error with what the guest said", err)
	}
	if got := len(err.Error()); got > 100_000 {
		t.Errorf("the error keeps %d bytes of the guest's 3 MiB", got)
	}
}
