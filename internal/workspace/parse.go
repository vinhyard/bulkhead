package workspace

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/vinhyard/bulkhead/internal/engine"
)

// Limits on a patch.
const (
	// MaxPatch is the most bytes a patch may have.
	MaxPatch = 16 << 20
	// MaxFiles is the most files a patch may change.
	MaxFiles = 2000
	// MaxContent is the most bytes all changed files may have together. A small
	// patch can unpack into a large file.
	MaxContent = 64 << 20
	// maxPath and maxDepth bound each path and link target, in bytes and in names.
	// macOS opens no longer path. Following links gets slow with the depth.
	maxPath  = 1024
	maxDepth = 64
	// maxNames is the most names in all paths and targets together. Each may
	// become a file in sameNames and a folder object in store.
	maxNames = 20_000
)

// ErrRefused means a patch broke a rule, or the guest could not make one. Nothing of
// it reached the project, and the guest may know why.
var ErrRefused = errors.New("patch refused")

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRefused}, args...)...)
}

// Git's modes for what a patch may hold.
const (
	fileMode       = "100644"
	executableMode = "100755"
	linkMode       = "120000"
	submoduleMode  = "160000"
)

// entry is one file as Git stores it. The zero entry is no file.
type entry struct{ mode, id string }

// change is what a patch does to one file.
type change struct {
	path     string
	old, new entry
	// content is the new file's, and nil if there is none or only the mode
	// changes. For a link it is the target.
	content []byte
	// hidden means review does not show the content, because Git takes it for
	// binary. A file that was text before is always shown.
	hidden bool
}

// isBinary is Git's own test.
func isBinary(content []byte) bool {
	return bytes.IndexByte(content[:min(len(content), 8000)], 0) >= 0
}

// parse reads a patch in the one form takeOut asks for, and applies it to the
// files it started from. It checks each change against the IDs in the patch, and
// refuses anything that git diff would not have written that way.
func parse(patch []byte, base tree, read func(id string) ([]byte, error)) ([]change, error) {
	if len(patch) > MaxPatch {
		return nil, refuse("it is over %d bytes: %w", MaxPatch, engine.ErrTooLarge)
	}
	p := &parser{rest: patch, base: base, read: read, room: MaxContent, at: map[string]int{}}
	for len(p.rest) > 0 {
		if err := p.file(); err != nil {
			return nil, fmt.Errorf("%w (patch line %d)", err, p.line)
		}
		if len(p.changes) > MaxFiles {
			return nil, refuse("it changes over %d files: %w", MaxFiles, engine.ErrTooLarge)
		}
	}
	return p.changes, nil
}

type parser struct {
	rest    []byte
	line    int
	base    tree
	read    func(id string) ([]byte, error)
	room    int // bytes of content still allowed
	names   int // names read so far
	changes []change
	at      map[string]int // where in changes a path is
}

// peek returns the next line with its line end, or nothing at the end.
func (p *parser) peek() []byte {
	if end := bytes.IndexByte(p.rest, '\n'); end >= 0 {
		return p.rest[:end+1]
	}
	return p.rest
}

func (p *parser) next() []byte {
	line := p.peek()
	p.rest = p.rest[len(line):]
	p.line++
	return line
}

// take returns what follows prefix on the next line, if the line starts so.
func (p *parser) take(prefix string) (string, bool) {
	if !bytes.HasPrefix(p.rest, []byte(prefix)) {
		return "", false
	}
	return strings.TrimSuffix(string(p.next()[len(prefix):]), "\n"), true
}

func (p *parser) unexpected() error {
	line := p.next()
	return refuse("unexpected line %.80q", line)
}

// bound holds one path or link target to the limits on them.
func (p *parser) bound(path string) error {
	n := strings.Count(path, "/") + 1
	if len(path) > maxPath || n > maxDepth {
		return refuse("the path %.80q... is over %d bytes or %d folders: %w", path, maxPath, maxDepth, engine.ErrTooLarge)
	}
	if p.names += n; p.names > maxNames {
		return refuse("its paths hold over %d names: %w", maxNames, engine.ErrTooLarge)
	}
	return nil
}

var indexLine = regexp.MustCompile(`^([0-9a-f]{40,64})\.\.([0-9a-f]{40,64})(?: [0-7]{6})?$`)

// file reads everything about one file.
func (p *parser) file() error {
	names, ok := p.take("diff --git ")
	if !ok {
		return p.unexpected()
	}
	path, err := headerPath(names)
	if err == nil {
		err = p.bound(path)
	}
	if err == nil {
		err = checkPath(path)
	}
	if err != nil {
		return err
	}
	c := change{path: path, old: p.base[path]}
	was := c.old
	at, again := p.at[path]
	if again {
		// Git writes a file that turns into a link as removed and then made.
		if p.changes[at].new != (entry{}) || was == (entry{}) {
			return refuse("it changes %q twice", path)
		}
		was = entry{}
	}
	c.new = was

	made, removed := false, false
	var ids []string
	for ids == nil {
		if mode, ok := p.take("new file mode "); ok {
			made, c.new.mode = true, mode
		} else if mode, ok := p.take("deleted file mode "); ok {
			removed = true
			if mode != was.mode {
				return refuse("%q does not have mode %q", path, mode)
			}
		} else if mode, ok := p.take("old mode "); ok {
			if mode != was.mode {
				return refuse("%q does not have mode %q", path, mode)
			}
		} else if mode, ok := p.take("new mode "); ok {
			c.new.mode = mode
		} else if index, ok := p.take("index "); ok {
			if ids = indexLine.FindStringSubmatch(index); ids == nil {
				return refuse("it does not name whole file IDs for %q", path)
			}
		} else {
			break
		}
	}
	switch {
	case c.new.mode == submoduleMode || was.mode == submoduleMode:
		return refuse("it adds or changes a submodule at %q", path)
	case made && removed || made != (was == entry{}):
		return refuse("it does not fit the project: %q is there already, or is not", path)
	case c.new.mode != fileMode && c.new.mode != executableMode && c.new.mode != linkMode:
		return refuse("%q gets the mode %q", path, c.new.mode)
	case !made && !removed && (c.new.mode == linkMode) != (was.mode == linkMode):
		return refuse("it turns %q into a link, or back, without its content", path)
	case ids == nil && (made || removed || c.new.mode == was.mode):
		return refuse("it does not say what happens to %q", path)
	}
	if ids != nil {
		from := was.id
		if made {
			from = strings.Repeat("0", len(ids[1]))
		}
		if ids[1] != from {
			return refuse("it was made from another version of %q", path)
		}
		old := []byte{}
		if !made {
			if old, err = p.read(was.id); err != nil {
				return err
			}
		}
		if c.content, err = p.content(old); err != nil {
			return fmt.Errorf("%w in %q", err, path)
		}
		c.hidden = isBinary(old) || made && isBinary(c.content)
		c.new.id = ids[2]
	}
	if removed {
		if len(c.content) > 0 {
			return refuse("it removes only a part of %q", path)
		}
		c.new, c.content = entry{}, nil
	}
	if p.room -= len(c.content); p.room < 0 {
		return refuse("its files are over %d bytes: %w", MaxContent, engine.ErrTooLarge)
	}
	if c.new.mode == linkMode {
		if err := p.bound(string(c.content)); err != nil {
			return err
		}
		if err := checkTarget(path, string(c.content)); err != nil {
			return err
		}
	}
	if again {
		first := &p.changes[at]
		first.new, first.content, first.hidden = c.new, c.content, first.hidden || c.hidden
		return nil
	}
	p.at[path] = len(p.changes)
	p.changes = append(p.changes, c)
	return nil
}

// headerPath reads the path from "a/PATH b/PATH". Without renames both are the
// same, so the middle is known even if the path holds spaces.
func headerPath(names string) (string, error) {
	half := len(names) / 2
	if len(names)%2 == 0 || names[half] != ' ' {
		return "", refuse("it renames a file, or names none: %.200q", names)
	}
	from, to := names[:half], names[half+1:]
	if strings.HasPrefix(from, `"`) {
		var errFrom, errTo error
		from, errFrom = strconv.Unquote(from)
		to, errTo = strconv.Unquote(to)
		if errFrom != nil || errTo != nil {
			return "", refuse("unreadable file name %.200q", names)
		}
	}
	path, okFrom := strings.CutPrefix(from, "a/")
	other, okTo := strings.CutPrefix(to, "b/")
	if !okFrom || !okTo || path != other {
		return "", refuse("it renames a file, or names none: %.200q", names)
	}
	return path, nil
}

// content applies what follows a file's header to the old file.
func (p *parser) content(old []byte) ([]byte, error) {
	if _, ok := p.take("GIT binary patch"); ok {
		return p.binary(old)
	}
	// The names on these two lines are not used: the header has named the file.
	if _, ok := p.take("--- "); !ok {
		return old, nil
	}
	if _, ok := p.take("+++ "); !ok {
		return nil, p.unexpected()
	}
	return p.hunks(old)
}

var hunkLine = regexp.MustCompile(`^@@ -(\d{1,9})(?:,(\d{1,9}))? \+\d{1,9}(?:,(\d{1,9}))? @@`)

// hunks applies the text changes. Each must fit at exactly the line it names.
func (p *parser) hunks(old []byte) ([]byte, error) {
	lines := bytes.SplitAfter(old, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	new := []byte{}
	pos := 0
	for bytes.HasPrefix(p.rest, []byte("@@ ")) {
		head := hunkLine.FindSubmatch(p.next())
		if head == nil {
			return nil, refuse("unreadable line numbers")
		}
		start, _ := strconv.Atoi(string(head[1]))
		oldLeft, newLeft := count(head[2]), count(head[3])
		// A hunk that removes nothing names the line before it.
		if oldLeft > 0 {
			start--
		}
		if start < pos || start > len(lines) {
			return nil, refuse("a change is out of order or past the end")
		}
		for _, line := range lines[pos:start] {
			new = append(new, line...)
		}
		pos = start
		for oldLeft > 0 || newLeft > 0 {
			line := p.next()
			if len(line) == 0 {
				return nil, refuse("a change is cut off")
			}
			kind, text := line[0], line[1:]
			if bytes.HasPrefix(p.rest, []byte(`\ `)) {
				p.next()
				text = bytes.TrimSuffix(text, []byte("\n"))
			}
			if kind != ' ' && kind != '-' && kind != '+' {
				return nil, refuse("unexpected line %.80q", line)
			}
			if kind != '+' {
				if pos >= len(lines) || !bytes.Equal(lines[pos], text) {
					return nil, refuse("a change does not fit the file")
				}
				pos++
				oldLeft--
			}
			if kind != '-' {
				new = append(new, text...)
				newLeft--
			}
		}
		if oldLeft < 0 || newLeft < 0 {
			return nil, refuse("a change has more lines than it says")
		}
	}
	for _, line := range lines[pos:] {
		new = append(new, line...)
	}
	return new, nil
}

// count reads the number of lines in a hunk, which is left out when it is 1.
func count(digits []byte) int {
	if digits == nil {
		return 1
	}
	n, _ := strconv.Atoi(string(digits))
	return n
}

var binaryLine = regexp.MustCompile(`^(literal|delta) (0|[1-9][0-9]{0,8})\n$`)

// binary applies a binary change. A second one follows, which would undo it and
// is not needed.
func (p *parser) binary(old []byte) ([]byte, error) {
	head := binaryLine.FindSubmatch(p.next())
	if head == nil {
		return nil, refuse("unreadable binary change")
	}
	size, _ := strconv.Atoi(string(head[2]))
	if size > p.room {
		return nil, refuse("its files are over %d bytes: %w", MaxContent, engine.ErrTooLarge)
	}
	packed, err := p.base85()
	if err != nil {
		return nil, err
	}
	data, err := unpack(packed, size)
	if err != nil {
		return nil, err
	}
	if string(head[1]) == "delta" {
		if data, err = applyDelta(old, data, p.room); err != nil {
			return nil, err
		}
	}
	if !binaryLine.Match(p.next()) {
		return nil, refuse("a binary change is cut off")
	}
	for {
		switch line := p.next(); {
		case len(line) == 0:
			return nil, refuse("a binary change is cut off")
		case len(line) == 1:
			return data, nil
		}
	}
}

func unpack(packed []byte, size int) ([]byte, error) {
	r, err := zlib.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, refuse("unreadable binary change: %v", err)
	}
	// Reading one byte more also reaches the checksum at the end.
	data, err := io.ReadAll(io.LimitReader(r, int64(size)+1))
	if err != nil {
		return nil, refuse("unreadable binary change: %v", err)
	}
	if len(data) != size {
		return nil, refuse("a binary change is not the size it says")
	}
	return data, nil
}

// Git's own order of the 85 characters; encoding/ascii85 has another.
const base85Digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"

// base85 reads lines up to an empty one. Each starts with a letter for its
// number of bytes, and every 5 characters after it hold 4 of them.
func (p *parser) base85() ([]byte, error) {
	var data []byte
	for {
		line := p.next()
		if len(line) == 0 {
			return nil, refuse("a binary change is cut off")
		}
		if len(line) == 1 {
			return data, nil
		}
		size := 0
		switch first := line[0]; {
		case 'A' <= first && first <= 'Z':
			size = int(first-'A') + 1
		case 'a' <= first && first <= 'z':
			size = int(first-'a') + 27
		}
		text := bytes.TrimSuffix(line[1:], []byte("\n"))
		if size == 0 || len(text) != (size+3)/4*5 {
			return nil, refuse("unreadable binary change")
		}
		for ; len(text) > 0; text = text[5:] {
			var word uint64
			for _, digit := range text[:5] {
				value := strings.IndexByte(base85Digits, digit)
				if value < 0 {
					return nil, refuse("unreadable binary change")
				}
				word = word*85 + uint64(value)
			}
			if word > 1<<32-1 {
				return nil, refuse("unreadable binary change")
			}
			four := []byte{byte(word >> 24), byte(word >> 16), byte(word >> 8), byte(word)}
			data = append(data, four[:min(size, 4)]...)
			size -= 4
		}
	}
}

// applyDelta builds a file of at most limit bytes from pieces of old and new
// bytes, in the form Git's packs use.
func applyDelta(old, delta []byte, limit int) ([]byte, error) {
	broken := refuse("unreadable binary change")
	size := func() (n int) {
		for shift := 0; len(delta) > 0 && shift < 35; shift += 7 {
			b := delta[0]
			delta = delta[1:]
			n |= int(b&0x7f) << shift
			if b < 0x80 {
				return n
			}
		}
		return -1
	}
	if size() != len(old) {
		return nil, broken
	}
	want := size()
	if want > limit {
		return nil, refuse("its files are over %d bytes: %w", MaxContent, engine.ErrTooLarge)
	}
	new := []byte{}
	for len(delta) > 0 {
		op := delta[0]
		delta = delta[1:]
		var piece []byte
		if op&0x80 == 0 {
			if op == 0 || int(op) > len(delta) {
				return nil, broken
			}
			piece, delta = delta[:op], delta[op:]
		} else {
			// Bits 0 to 3 say which bytes of the offset follow, 4 to 6 which of the
			// length.
			var where [7]int
			for bit := range where {
				if op&(1<<bit) == 0 {
					continue
				}
				if len(delta) == 0 {
					return nil, broken
				}
				where[bit] = int(delta[0])
				delta = delta[1:]
			}
			from := where[0] | where[1]<<8 | where[2]<<16 | where[3]<<24
			length := where[4] | where[5]<<8 | where[6]<<16
			if length == 0 {
				length = 0x10000
			}
			if from+length > len(old) {
				return nil, broken
			}
			piece = old[from : from+length]
		}
		if len(new)+len(piece) > want {
			return nil, broken
		}
		new = append(new, piece...)
	}
	if len(new) != want {
		return nil, broken
	}
	return new, nil
}
