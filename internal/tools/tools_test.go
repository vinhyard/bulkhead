package tools

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/engine/standin"
)

const sum = "5c25c6570b0155e95fce5918cb95f1ad9870df5768653afe128db822301a05a1"

// Goal: "each guest gets its project's own tools, declared per project". The list
// is part of a project that may be somebody else's, so it is held to its rules.
func TestAToolListIsHeldToItsRules(t *testing.T) {
	list := func(tools ...string) string { return `{"tools": [` + strings.Join(tools, ", ") + `]}` }
	tool := func(name, url, rest string) string {
		return `{"name": "` + name + `", "url": "` + url + `", "sha256": "` + sum + `"` + rest + `}`
	}
	const zipped, single = "https://example.com/ninja.zip", "https://example.com/jq-linux-arm64"
	for _, c := range []struct{ name, list, says string }{
		{"a program and an archive", list(tool("jq", single, ""), tool("ninja", zipped, `, "bin": ["bin/ninja"]`)), ""},
		{"an unknown setting", list(tool("jq", single, `, "run": "make"`)), `unknown field "run"`},
		{"a path for a name", list(tool("../jq", single, "")), "a name is"},
		{"an address without encryption", list(tool("jq", "http://example.com/jq", "")), "https address"},
		{"an address with a sign-in", list(tool("jq", "https://me:secret@example.com/jq", "")), "https address"},
		{"no checksum", list(`{"name": "jq", "url": "` + single + `"}`), "sha256 must be"},
		{"an archive without programs", list(tool("ninja", zipped, "")), "bin must list"},
		{"a program outside the archive", list(tool("ninja", zipped, `, "bin": ["../../bin/sh"]`)), "plain path"},
		{"a program that reads as an option", list(tool("ninja", zipped, `, "bin": ["-rf"]`)), "plain path"},
		{"one name twice", list(tool("jq", single, ""), tool("jq", single, "")), "two tools"},
		{"one program twice", list(tool("jq", single, ""), tool("other", zipped, `, "bin": ["bin/jq"]`)), "two programs"},
	} {
		got, err := Parse([]byte(c.list))
		if c.says == "" {
			if err != nil || len(got) != 2 {
				t.Errorf("%s: got %d tools and %v", c.name, len(got), err)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: got %v, want an error that says %q", c.name, err, c.says)
		}
	}
}

// Goal: as above. Every kind of download ends as a program the agent can call by
// its name.
func TestInstalledToolsRun(t *testing.T) {
	program := func(says string) []byte { return []byte("#!/bin/sh\necho " + says + "\n") }
	var zipped, tarred bytes.Buffer
	z := zip.NewWriter(&zipped)
	file, err := z.Create("ninja")
	if err != nil {
		t.Fatal(err)
	}
	file.Write(program("ninja"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	r := tar.NewWriter(&tarred)
	for _, name := range []string{"lua/bin/lua", "lua/bin/luac"} {
		content := program(filepath.Base(name))
		if err := r.WriteHeader(&tar.Header{Name: name, Size: int64(len(content)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		r.Write(content)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	cache := t.TempDir()
	for name, content := range map[string][]byte{"1": zipped.Bytes(), "2": tarred.Bytes(), "3": program("jq")} {
		if err := os.WriteFile(filepath.Join(cache, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The guest's shell is this computer's, sent to the guest's files.
	var root string
	guests, err := standin.New(engine.Options{StateDir: t.TempDir()}, map[string]standin.Program{
		"/bin/sh": func(ctx context.Context, g *standin.Guest, c engine.Command) int {
			root = g.Files.Name()
			var args []string
			for _, arg := range c.Args[1:] {
				if strings.HasPrefix(arg, "/sandbox/") {
					arg = filepath.Join(root, arg)
				}
				args = append(args, arg)
			}
			cmd := exec.CommandContext(ctx, "/bin/sh", args...)
			cmd.Stderr = c.Stderr
			if cmd.Run() != nil {
				return 1
			}
			return 0
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := guests.Create(t.Context(), engine.Spec{Name: "guest", Image: "none", Main: []string{"sleep"}, CPUs: 1, MemoryMiB: 1}); err != nil {
		t.Fatal(err)
	}
	install := func(all ...Tool) error { return Install(t.Context(), guests, "guest", all, cache, "/sandbox/tools") }
	err = install(
		Tool{Name: "ninja", URL: "https://example.com/ninja.zip", SHA256: "1", Bin: []string{"ninja"}},
		Tool{Name: "lua", URL: "https://example.com/lua.tar", SHA256: "2", Bin: []string{"lua/bin/lua", "lua/bin/luac"}},
		Tool{Name: "jq", URL: "https://example.com/jq-linux-arm64", SHA256: "3"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ninja", "lua", "luac", "jq"} {
		out, err := exec.Command(filepath.Join(root, "sandbox/tools/bin", name)).CombinedOutput()
		if string(out) != name+"\n" {
			t.Errorf("%s printed %q, error %v", name, out, err)
		}
	}
	err = install(Tool{Name: "other", URL: "https://example.com/lua.tar", SHA256: "2", Bin: []string{"bin/lua"}})
	if err == nil || !strings.Contains(err.Error(), "it holds no file bin/lua") {
		t.Errorf("an archive without the program: got %v", err)
	}
}
