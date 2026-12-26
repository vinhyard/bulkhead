// Package workspacetest helps tests make Git projects, and gives the guests of
// the stand-in engine a Git.
package workspacetest

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
)

// Git runs Git as a person would, with none of the settings of whoever runs the
// tests.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Ada", "GIT_AUTHOR_EMAIL=ada@example.com", "GIT_COMMITTER_NAME=Ada", "GIT_COMMITTER_EMAIL=ada@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Write makes or changes one file of a project.
func Write(t *testing.T, dir, name, content string, mode fs.FileMode) {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(content), mode), os.Chmod(file, mode)); err != nil {
		t.Fatal(err)
	}
}

// GuestGit is a guest's Git, as far as Bulkhead calls it: git -C FOLDER, and
// maybe --output=FILE. It is this computer's Git, sent to the guest's files.
func GuestGit(ctx context.Context, g *standin.Guest, c engine.Command) int {
	args := slices.Clone(c.Args[1:])
	args[1] = filepath.Join(g.Files.Name(), args[1])
	for i, arg := range args {
		if out, ok := strings.CutPrefix(arg, "--output="); ok {
			args[i] = "--output=" + filepath.Join(g.Files.Name(), out)
		}
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stderr = c.Stderr
	if cmd.Run() != nil {
		return 1
	}
	return 0
}
