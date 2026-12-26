// Package tools gives a guest the programs its project needs.
//
// A project lists them in File, each pinned by its SHA-256. The Mac downloads
// them, because a guest reaches no website; it only hands the files on. They
// are unpacked in the guest, where a hostile archive can do no harm.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/vinhyard/bulkhead/internal/engine"
	"github.com/vinhyard/bulkhead/internal/fetch"
)

// File is where a project lists its tools.
const File = ".bulkhead/tools.json"

const (
	maxTools = 50
	maxSize  = 1 << 30
)

// Tool is one download with programs in it.
type Tool struct {
	Name string `json:"name"`
	// URL names an archive (.zip or .tar with a usual compression) or a single
	// program.
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	// Bin lists the programs in the archive, by their paths in it. A single
	// program gets the tool's name and needs no Bin.
	Bin []string `json:"bin,omitempty"`
}

var (
	validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	validSum  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	isTar     = regexp.MustCompile(`\.(tar(\.(gz|xz|bz2))?|tgz|txz)$`)
)

// kind is how the guest unpacks the tool: zip, tar or file.
func (t Tool) kind() string {
	from, err := url.Parse(t.URL)
	switch {
	case err != nil:
		return ""
	case strings.HasSuffix(from.Path, ".zip"):
		return "zip"
	case isTar.MatchString(from.Path):
		return "tar"
	}
	return "file"
}

// Parse reads the contents of a project's File.
func Parse(data []byte) ([]Tool, error) {
	var listed struct {
		Tools []Tool `json:"tools"`
	}
	in := json.NewDecoder(bytes.NewReader(data))
	in.DisallowUnknownFields()
	if err := in.Decode(&listed); err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	if len(listed.Tools) > maxTools {
		return nil, fmt.Errorf("%s: over %d tools", File, maxTools)
	}
	// Tools share one folder of programs, and each has a folder of its own there.
	names, programs := map[string]bool{"bin": true}, map[string]bool{}
	for _, t := range listed.Tools {
		if err := t.check(); err != nil {
			return nil, fmt.Errorf("%s: tool %q: %w", File, t.Name, err)
		}
		if names[t.Name] {
			return nil, fmt.Errorf("%s: two tools are named %q, or one is named bin", File, t.Name)
		}
		names[t.Name] = true
		for _, bin := range t.programs() {
			if programs[path.Base(bin)] {
				return nil, fmt.Errorf("%s: two programs are named %q", File, path.Base(bin))
			}
			programs[path.Base(bin)] = true
		}
	}
	return listed.Tools, nil
}

func (t Tool) check() error {
	from, err := url.Parse(t.URL)
	switch {
	case !validName.MatchString(t.Name):
		return errors.New("a name is up to 64 lowercase letters, digits, dots, hyphens and underscores")
	case err != nil || from.Scheme != "https" || from.Host == "" || from.User != nil:
		return errors.New("url must be an https address without a sign-in")
	case !validSum.MatchString(t.SHA256):
		return errors.New("sha256 must be 64 lowercase hexadecimal digits")
	case t.kind() == "file" && len(t.Bin) > 0:
		return errors.New("a single program needs no bin")
	case t.kind() != "file" && len(t.Bin) == 0:
		return errors.New("bin must list the programs in the archive")
	}
	for _, bin := range t.Bin {
		if bin == "." || !filepath.IsLocal(bin) || path.Clean(bin) != bin || strings.HasPrefix(bin, "-") {
			return fmt.Errorf("bin %q must be a plain path in the archive", bin)
		}
	}
	return nil
}

func (t Tool) programs() []string {
	if len(t.Bin) == 0 {
		return []string{t.Name}
	}
	return t.Bin
}

// Fetch downloads the tools into the folder cache on this computer.
func Fetch(ctx context.Context, all []Tool, cache string) error {
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return err
	}
	for _, t := range all {
		if err := fetch.File(ctx, t.URL, nil, t.SHA256, maxSize, filepath.Join(cache, t.SHA256)); err != nil {
			return fmt.Errorf("tool %s: %w", t.Name, err)
		}
	}
	return nil
}

// install unpacks a download at $1 into a new folder $2, as $3 says, and links
// the programs named after that into the folder $4.
const install = `set -e
from=$1 to=$2 kind=$3 bin=$4
shift 4
mkdir -p "$to" "$bin"
case $kind in
zip) unzip -q "$from" -d "$to" ;;
tar) tar -xf "$from" -C "$to" ;;
file) cp "$from" "$to/$1" ;;
esac
rm "$from"
for program; do
	[ -f "$to/$program" ] || { echo "it holds no file $program" >&2; exit 1; }
	chmod +x "$to/$program"
	ln -s "$to/$program" "$bin/$(basename "$program")"
done`

// Install puts fetched tools into a guest. The programs are then in folder/bin.
func Install(ctx context.Context, e engine.Engine, guest string, all []Tool, cache, folder string) error {
	for _, t := range all {
		in := folder + "/" + t.Name + ".download"
		if err := e.CopyIn(ctx, guest, filepath.Join(cache, t.SHA256), in); err != nil {
			return fmt.Errorf("tool %s: %w", t.Name, err)
		}
		said := &engine.Head{Room: 64 << 10}
		args := append([]string{"/bin/sh", "-c", install, "sh", in, folder + "/" + t.Name, t.kind(), folder + "/bin"}, t.programs()...)
		status, err := e.Exec(ctx, guest, engine.Command{Args: args, Stdout: io.Discard, Stderr: said})
		if err == nil && status != 0 {
			err = fmt.Errorf("cannot unpack it: %.300q", said.Bytes())
		}
		if err != nil {
			return fmt.Errorf("tool %s: %w", t.Name, err)
		}
	}
	return nil
}
