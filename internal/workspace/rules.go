package workspace

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// fold gives a name one spelling, whatever its case and with the characters
// nobody can see left out. A Mac's disk takes more names for the same, such as
// two ways to write an accent; sameNames covers those.
func fold(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return unicode.ToLower(least)
	}, name)
}

func isGitFolder(name string) bool { return fold(name) == ".git" }

func checkPath(p string) error {
	// ValidPath leaves out "..", a leading slash and text that is not UTF-8.
	if p == "." || !fs.ValidPath(p) {
		return refuse("the path %q leaves the project", p)
	}
	if strings.ContainsFunc(p, unicode.IsControl) {
		return refuse("the path %q holds a control character", p)
	}
	if slices.ContainsFunc(strings.Split(p, "/"), isGitFolder) {
		return refuse("the path %q is inside a Git folder", p)
	}
	return nil
}

func isASCII(name string) bool {
	return !strings.ContainsFunc(name, func(r rune) bool { return r > unicode.MaxASCII })
}

// sameNames returns a function that gives every path the disk takes for the same
// file the same key. It knows the names in the given paths. Which names beyond
// ASCII are the same is the disk's own rule, so it asks the disk, in a new folder.
func sameNames(folder string, paths ...[]string) (key func(string) string, err error) {
	names := map[string]string{} // each name's key
	plain := true
	for _, list := range paths {
		for _, p := range list {
			for name := range strings.SplitSeq(p, "/") {
				names[name] = fold(name)
				plain = plain && isASCII(name)
			}
		}
	}
	key = func(p string) string {
		parts := strings.Split(p, "/")
		for i, name := range parts {
			if same, ok := names[name]; ok {
				parts[i] = same
			} else {
				parts[i] = fold(name)
			}
		}
		return strings.Join(parts, "/")
	}
	if plain {
		return key, nil
	}
	if err := os.Mkdir(folder, 0o700); err != nil {
		return nil, err
	}
	// The first file of a name holds the key for all names that lead to it. Names
	// in ASCII come last and make none: fold has compared them with each other.
	inOrder := slices.SortedFunc(maps.Keys(names), func(a, b string) int {
		if isASCII(a) != isASCII(b) {
			if isASCII(b) {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	for _, name := range inOrder {
		if name == "" || name == "." || name == ".." {
			continue
		}
		file := filepath.Join(folder, name)
		if held, err := os.ReadFile(file); err == nil {
			names[name] = string(held)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("this disk cannot hold the name %q: %w", name, err)
		} else if isASCII(name) {
			continue
		} else if err := os.WriteFile(file, []byte(names[name]), 0o600); err != nil {
			return nil, fmt.Errorf("this disk cannot hold the name %q: %w", name, err)
		}
	}
	return key, nil
}

// tree is every file of one version of a project, by path.
type tree map[string]entry

func (t tree) paths() []string { return slices.Collect(maps.Keys(t)) }

// with returns the files after the changes.
func (t tree) with(changes []change) tree {
	after := maps.Clone(t)
	for _, c := range changes {
		if c.new == (entry{}) {
			delete(after, c.path)
		} else {
			after[c.path] = c.new
		}
	}
	return after
}

// clashes finds files and folders that key takes for the same, and pairs each
// with the first of that name.
func (t tree) clashes(key func(string) string) map[string]string {
	first := map[string]string{}
	found := map[string]string{}
	for _, file := range slices.Sorted(maps.Keys(t)) {
		for name := file; name != "."; name = path.Dir(name) {
			same := key(name)
			if other, ok := first[same]; !ok {
				first[same] = name
			} else if other != name {
				found[name] = other
			}
		}
	}
	return found
}

// links lists the paths of all links.
func (t tree) links() []string {
	var found []string
	for p, e := range t {
		if e.mode == linkMode {
			found = append(found, p)
		}
	}
	slices.Sort(found)
	return found
}

// checkChanges holds the changes to the rules that need the whole project.
// key comes from sameNames, target gives a link's text, and oldContent a file's
// before the change.
func checkChanges(before, after tree, changes []change, key func(string) string, target func(entry) string, oldContent func(entry) ([]byte, error)) error {
	// CopyIn takes no project that has such names already.
	for name, other := range after.clashes(key) {
		return refuse("a Mac cannot hold both %q and %q", name, other)
	}
	changed := map[string]bool{}
	for _, c := range changes {
		changed[c.path] = true
		switch fold(path.Base(c.path)) {
		case ".gitmodules":
			return refuse("it changes the submodules in %q", c.path)
		case ".gitattributes":
			if err := checkAttributes(c, oldContent); err != nil {
				return err
			}
		}
	}
	// A link can also be sent elsewhere by a change to a folder on its way, so
	// all of them are followed. The project's own may already lead outside.
	was, is := follower(before, key, target), follower(after, key, target)
	for _, link := range after.links() {
		end := is.follow(link)
		if leaves(end) && (changed[link] || was.follow(link) != end) {
			return refuse("the link %q leads out of the project, to %q", link, end)
		}
	}
	return nil
}

// checkTarget holds one new link to a form that means the same everywhere: up
// first, then down. After a name, ".." depends on what that name is.
func checkTarget(link, to string) error {
	if to == "" || strings.ContainsFunc(to, unicode.IsControl) {
		return refuse("the link %q has an unusable target", link)
	}
	down := false
	for _, name := range strings.Split(to, "/") {
		if name == ".." && down {
			return refuse("the link %q goes up again on its way, in %q", link, to)
		}
		down = down || name != ".." && name != "."
	}
	return nil
}

// linkTargets is the text of every link, by the key of its path.
type linkTargets struct {
	key  func(string) string
	text map[string]string
}

func follower(t tree, key func(string) string, target func(entry) string) linkTargets {
	l := linkTargets{key, map[string]string{}}
	for _, p := range t.links() {
		l.text[key(p)] = target(t[p])
	}
	return l
}

// follow returns where a link ends, as a path from the project's folder. One
// that leaves the project starts with ".." or "/".
func (l linkTargets) follow(link string) string {
	var done []string
	todo := strings.Split(link, "/")
	for hops := 0; len(todo) > 0; {
		name := todo[0]
		todo = todo[1:]
		if name == "" || name == "." {
			continue
		}
		if name == ".." {
			if len(done) == 0 {
				return path.Join("..", strings.Join(todo, "/"))
			}
			done = done[:len(done)-1]
			continue
		}
		done = append(done, name)
		to, ok := l.text[l.key(strings.Join(done, "/"))]
		if !ok {
			continue
		}
		if strings.HasPrefix(to, "/") {
			return path.Join(to, strings.Join(todo, "/"))
		}
		// macOS gives up after 32, so a longer way leads nowhere.
		if hops++; hops > 32 {
			break
		}
		done = done[:len(done)-1]
		todo = append(strings.Split(to, "/"), todo...)
	}
	return strings.Join(done, "/")
}

// leaves reports whether where a link ends is no place for one: outside the
// project, or in its Git folder.
func leaves(end string) bool {
	return end == ".." || strings.HasPrefix(end, "../") || strings.HasPrefix(end, "/") ||
		slices.ContainsFunc(strings.Split(end, "/"), isGitFolder)
}

// plainAttributes are the ones that start no program. Any other name may be a
// macro for one that does.
var plainAttributes = []string{
	"text", "eol", "crlf", "binary", "whitespace", "ident", "delta", "encoding",
	"working-tree-encoding", "conflict-marker-size", "export-ignore", "export-subst",
	"diff", "merge",
}

// programLines returns the lines of a .gitattributes that may have Git start a
// program from the owner's settings: a filter, or a diff or merge driver.
func programLines(content []byte) []string {
	var found []string
	for line := range strings.Lines(string(content)) {
		// Git splits at these four only. To it a no-break space is part of a name.
		fields := strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(" \t\r\n", r) })
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		// A quoted first word may spell a macro in escapes.
		macro := strings.Contains(fields[0], "[attr]") || strings.Contains(fields[0], `"`)
		if macro || slices.ContainsFunc(fields[1:], func(attribute string) bool {
			name, value, _ := strings.Cut(strings.TrimLeft(attribute, "-!"), "=")
			driver := (name == "diff" || name == "merge") && value != ""
			return driver || !slices.Contains(plainAttributes, name) && !strings.HasPrefix(name, "linguist-")
		}) {
			found = append(found, strings.TrimRight(line, "\r\n"))
		}
	}
	return found
}

func checkAttributes(c change, oldContent func(entry) ([]byte, error)) error {
	if c.new.mode == linkMode {
		return refuse("it makes %q a link", c.path)
	}
	if c.content == nil && c.new != (entry{}) {
		return nil // only the mode changes
	}
	var old []byte
	if c.old.id != "" {
		var err error
		if old, err = oldContent(c.old); err != nil {
			return err
		}
	}
	if !slices.Equal(programLines(old), programLines(c.content)) {
		return refuse("it changes which filters or other programs Git runs, in %q", c.path)
	}
	return nil
}

// The kinds of change that review shows first, in this order: what can run by
// itself, and what decides how the rest is read.
var kinds = []string{"hook", "CI", "script", "build", "Git settings", "link"}

var (
	hookFolders = []string{"hooks", ".husky", ".githooks", ".git-hooks", ".lefthook", ".claude", ".codex", ".cursor", ".vscode", ".idea", ".devcontainer"}
	hookFiles   = []string{".pre-commit-config.yaml", "lefthook.yml", "lefthook.yaml", ".lefthook.yml", ".lintstagedrc", ".envrc", ".mise.toml", "mise.toml", ".mcp.json"}
	ciFolders   = []string{".github", ".gitlab", ".circleci", ".buildkite", ".woodpecker", ".teamcity", ".azure-pipelines"}
	ciFiles     = []string{".gitlab-ci.yml", ".travis.yml", ".drone.yml", ".woodpecker.yml", ".cirrus.yml", "azure-pipelines.yml", "bitbucket-pipelines.yml", "jenkinsfile", "appveyor.yml", "codeowners"}
	scriptDirs  = []string{"scripts", "script", "bin"}
	scriptEnds  = []string{".sh", ".bash", ".zsh", ".fish", ".command", ".ps1", ".bat", ".cmd", ".applescript"}
	buildFiles  = []string{"makefile", "gnumakefile", "justfile", "taskfile.yml", "rakefile", "gemfile", "dockerfile", "containerfile", "package.json", ".npmrc", "setup.py", "pyproject.toml", "conftest.py", "tox.ini", "noxfile.py", "build.rs", "build.gradle", "build.gradle.kts", "cmakelists.txt", "binding.gyp", "podfile", "fastfile"}
	buildDirs   = []string{".bulkhead"} // names the programs the next guest gets
	buildEnds   = []string{".mk", ".dockerfile", ".gemspec", ".podspec"}
)

// kind returns which of kinds a change is, or "" for none.
func (c change) kind() string {
	name := fold(path.Base(c.path))
	folders := strings.Split(fold(path.Dir(c.path)), "/")
	in := func(list []string) bool {
		return slices.ContainsFunc(folders, func(f string) bool { return slices.Contains(list, f) })
	}
	ends := func(list []string) bool { return slices.Contains(list, path.Ext(name)) }
	switch {
	case in(hookFolders) || slices.Contains(hookFiles, name):
		return "hook"
	case in(ciFolders) || slices.Contains(ciFiles, name):
		return "CI"
	case c.old.mode == executableMode || c.new.mode == executableMode || in(scriptDirs) || ends(scriptEnds) || strings.HasPrefix(string(c.content), "#!"):
		return "script"
	case slices.Contains(buildFiles, name) || ends(buildEnds) || in(buildDirs):
		return "build"
	case name == ".gitattributes" || name == ".gitignore":
		return "Git settings"
	case c.old.mode == linkMode || c.new.mode == linkMode:
		return "link"
	}
	return ""
}

// rank is where review puts a change: the kinds first, content it hides last.
func (c change) rank() int {
	if at := slices.Index(kinds, c.kind()); at >= 0 {
		return at
	}
	if c.hides() {
		return len(kinds) + 1
	}
	return len(kinds)
}

func order(changes []change) {
	slices.SortStableFunc(changes, func(a, b change) int {
		return cmp.Or(cmp.Compare(a.rank(), b.rank()), strings.Compare(a.path, b.path))
	})
}
