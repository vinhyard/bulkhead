package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// git is a Git folder to run commands on. With a tree, commands may use that
// working copy. Without a dir, Git looks for one from the folder in.
type git struct {
	dir, tree, in string
	env           []string
}

// safe turns off what could start another program. It overrides a project's own
// settings; the Mac's and the owner's are not read at all. Hooks that a project
// names in its settings need withoutHooks as well.
var safe = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.attributesFile=/dev/null",
	"-c", "core.fsmonitor=false",
	"-c", "gc.auto=0",
	"-c", "maintenance.auto=false",
	// On a Mac, git init turns this on, and Git then respells accents in the paths
	// it is given. Such a path can match no file, or another one.
	"-c", "core.precomposeunicode=false",
	// Git refuses other spellings of .git that a Mac or Windows disk takes for it.
	"-c", "core.protectHFS=true",
	"-c", "core.protectNTFS=true",
}

func (g git) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	return g.runAt(ctx, time.Time{}, stdin, args...)
}

// runAt is run with the time that a commit gets.
func (g git) runAt(ctx context.Context, when time.Time, stdin io.Reader, args ...string) ([]byte, error) {
	all := append([]string{}, safe...)
	if g.dir != "" {
		all = append(all, "--git-dir="+g.dir)
	}
	if g.tree != "" {
		all = append(all, "--work-tree="+g.tree)
	}
	cmd := exec.CommandContext(ctx, "git", append(all, args...)...)
	cmd.Dir = g.in
	// A GIT_ variable of the caller, such as a hook's GIT_DIR, would point these
	// commands at another project.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env,
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_TERMINAL_PROMPT=0",
		// Without a name Git makes one up from the account and the Mac's name, and
		// the clone's log would carry it into the guest.
		"GIT_AUTHOR_NAME=Bulkhead", "GIT_AUTHOR_EMAIL=bulkhead@localhost",
		"GIT_COMMITTER_NAME=Bulkhead", "GIT_COMMITTER_EMAIL=bulkhead@localhost",
	)
	cmd.Env = append(cmd.Env, g.env...)
	if !when.IsZero() {
		date := fmt.Sprintf("@%d +0000", when.Unix())
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	}
	cmd.Stdin = stdin
	var out, said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &said
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(Printable(said.Bytes())))
	}
	return out.Bytes(), nil
}

// line is run for a command that answers with one line.
func (g git) line(ctx context.Context, args ...string) (string, error) {
	out, err := g.run(ctx, nil, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

// unset removes a setting, which may not be there.
func (g git) unset(ctx context.Context, name string) error {
	_, err := g.run(ctx, nil, "config", "--local", "--unset-all", name)
	if endedWith(err, 5) {
		return nil
	}
	return err
}

func endedWith(err error, status int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == status
}

// withoutHooks returns g with the hooks in the project's settings switched off.
// Git has these since 2.54, and core.hooksPath does not reach them.
func (g git) withoutHooks(ctx context.Context) (git, error) {
	out, err := g.run(ctx, nil, "config", "--null", "--name-only", "--get-regexp", `^hook\.`)
	if err != nil && !endedWith(err, 1) { // 1 is no such setting
		return g, err
	}
	n := 0
	for setting := range strings.SplitSeq(string(out), "\x00") {
		first, last := strings.Index(setting, "."), strings.LastIndex(setting, ".")
		if first == last {
			continue // hook.NAME.SETTING has two dots or more
		}
		// These variables take any name; with -c a name could not hold "=".
		g.env = append(g.env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s.enabled", n, setting[:last]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=false", n))
		n++
	}
	g.env = append(g.env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", n))
	return g, nil
}

// files lists every file of a commit.
func (g git) files(ctx context.Context, commit string) (tree, error) {
	out, err := g.run(ctx, nil, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	files := tree{}
	for line := range strings.SplitSeq(string(out), "\x00") {
		if line == "" {
			continue
		}
		about, path, _ := strings.Cut(line, "\t")
		fields := strings.Fields(about)
		if len(fields) != 3 {
			return nil, fmt.Errorf("git ls-tree said %q", line)
		}
		files[path] = entry{mode: fields[0], id: fields[2]}
	}
	return files, nil
}

// blobs reads the contents with the given IDs.
func (g git) blobs(ctx context.Context, ids ...string) (map[string][]byte, error) {
	contents := map[string][]byte{}
	if len(ids) == 0 {
		return contents, nil
	}
	out, err := g.run(ctx, strings.NewReader(strings.Join(ids, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		head, rest, _ := bytes.Cut(out, []byte("\n"))
		var gotID, kind string
		var size int
		if _, err := fmt.Sscanf(string(head), "%s %s %d", &gotID, &kind, &size); err != nil || gotID != id || kind != "blob" || size < 0 || len(rest) < size+1 {
			return nil, fmt.Errorf("the project's file %s cannot be read: git said %q", id, head)
		}
		contents[id] = rest[:size:size]
		out = rest[size+1:]
	}
	return contents, nil
}
