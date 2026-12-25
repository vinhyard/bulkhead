// Package image builds the disk every guest starts from: a pinned public Debian
// with common build tools, a pinned Claude Code and a user that is not root.
//
// It writes one plain tar file, so it needs no container program on the Mac.
package image

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/vinhyard/bulkhead/internal/fetch"
)

const (
	repository = "library/buildpack-deps"
	// Debian 13 (trixie) for arm64.
	base = "a556c52e488a47b88cdde6468674482a942fdfa64fe73c759999e62ec7e021e7"

	// ClaudeCode is the version in the image.
	ClaudeCode = "2.1.355"
	claudeURL  = "https://registry.npmjs.org/@anthropic-ai/claude-code-linux-arm64/-/claude-code-linux-arm64-" + ClaudeCode + ".tgz"
	claudeSum  = "eae57362424a75a9fea45cbaa5fa3f932f88e512c9b36296136be90abb3ef4e2"

	maxPart = 1 << 30
)

// User is the account that runs everything in a guest, and Home its folder.
// OpenShell 0.1.12 looks for an account of this name and keeps this folder.
const (
	User = "sandbox"
	Home = "/sandbox"

	userID = 1000
)

// Any change to this file makes a new image.
//
//go:embed image.go
var recipe []byte

// Build returns the path of the image in folder, and makes it first if it is
// not there. extra maps more files for the image, by their guest path without
// the first slash, to files on this computer; the VM checks use it.
func Build(ctx context.Context, folder string, extra map[string]string) (string, error) {
	digest := sha256.New()
	digest.Write(recipe)
	for _, name := range slices.Sorted(maps.Keys(extra)) {
		sum, err := fetch.Sum(extra[name])
		if err != nil {
			return "", err
		}
		fmt.Fprintln(digest, name, sum)
	}
	image := filepath.Join(folder, fmt.Sprintf("guest-%x.tar", digest.Sum(nil)[:8]))
	if _, err := os.Stat(image); err == nil {
		return image, nil
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	old, err := filepath.Glob(filepath.Join(folder, "guest-*"))
	if err != nil {
		return "", err
	}
	for _, file := range old {
		if err := os.Remove(file); err != nil {
			return "", err
		}
	}
	layers, claude, err := parts(ctx, folder)
	if err != nil {
		return "", fmt.Errorf("guest image: %w", err)
	}
	if err := write(image+".new", layers, claude, extra); err != nil {
		return "", fmt.Errorf("guest image: %w", errors.Join(err, os.Remove(image+".new")))
	}
	if err := os.Rename(image+".new", image); err != nil {
		return "", err
	}
	// What the image was made of is over half a gigabyte, and in the image now.
	var errs []error
	for _, part := range append(layers, claude) {
		errs = append(errs, os.Remove(part))
	}
	return image, errors.Join(errs...)
}

// parts downloads what the image is made of.
func parts(ctx context.Context, folder string) (layers []string, claude string, err error) {
	header, err := registry(ctx)
	if err != nil {
		return nil, "", err
	}
	from := "https://registry-1.docker.io/v2/" + repository
	manifest := filepath.Join(folder, base)
	if err := fetch.File(ctx, from+"/manifests/sha256:"+base, header.Clone(), base, 1<<20, manifest); err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		return nil, "", err
	}
	var listed struct{ Layers []struct{ Digest string } }
	if err := json.Unmarshal(data, &listed); err != nil {
		return nil, "", err
	}
	claude = filepath.Join(folder, "claude-"+ClaudeCode+".tgz")
	errs := make([]error, len(listed.Layers)+1)
	var all sync.WaitGroup
	all.Go(func() { errs[len(listed.Layers)] = fetch.File(ctx, claudeURL, nil, claudeSum, maxPart, claude) })
	for i, layer := range listed.Layers {
		sum := strings.TrimPrefix(layer.Digest, "sha256:")
		layers = append(layers, filepath.Join(folder, sum))
		all.Go(func() {
			errs[i] = fetch.File(ctx, from+"/blobs/"+layer.Digest, header.Clone(), sum, maxPart, layers[i])
		})
	}
	all.Wait()
	return layers, claude, errors.Join(errs...)
}

var asked = regexp.MustCompile(`(\w+)="([^"]*)"`)

// registry returns the headers that read one public repository without an
// account.
func registry(ctx context.Context) (http.Header, error) {
	get := func(url string) (*http.Response, error) {
		q, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		return fetch.Get(q)
	}
	r, err := get("https://registry-1.docker.io/v2/")
	if err != nil {
		return nil, err
	}
	r.Body.Close()
	ask := map[string]string{}
	for _, m := range asked.FindAllStringSubmatch(r.Header.Get("WWW-Authenticate"), -1) {
		ask[m[1]] = m[2]
	}
	r, err = get(ask["realm"] + "?" + url.Values{"service": {ask["service"]}, "scope": {"repository:" + repository + ":pull"}}.Encode())
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	var answer struct{ Token string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&answer); err != nil {
		return nil, fmt.Errorf("ask the registry for a token: %s: %w", r.Status, err)
	}
	return http.Header{"Authorization": {"Bearer " + answer.Token},
		"Accept": {"application/vnd.oci.image.manifest.v1+json, */*"}}, nil
}

// each reads the entries of a compressed tar file, with plain names.
func each(file string, do func(*tar.Header, io.Reader) error) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	unzipped, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	for t := tar.NewReader(unzipped); ; {
		h, err := t.Next()
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		h.Name = strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if err := do(h, t); err != nil {
			return err
		}
	}
}

// visible maps each file to the layer it is seen from: later layers replace and
// delete files of earlier ones.
func visible(layers []string) (map[string]int, error) {
	seen := map[string]int{}
	for i, layer := range layers {
		err := each(layer, func(h *tar.Header, _ io.Reader) error {
			folder, name := path.Split(h.Name)
			gone, deleted := strings.CutPrefix(name, ".wh.")
			if !deleted {
				seen[h.Name] = i
				return nil
			}
			all := gone == ".wh..opq" // the folder starts empty in this layer
			maps.DeleteFunc(seen, func(other string, at int) bool {
				if all {
					return at < i && strings.HasPrefix(other, folder)
				}
				return other == folder+gone || strings.HasPrefix(other, folder+gone+"/")
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return seen, nil
}

// accounts are the lines that make User an account like any other.
var accounts = map[string]string{
	"etc/passwd": fmt.Sprintf("%s:x:%d:%d::%s:/bin/bash\n", User, userID, userID, Home),
	"etc/group":  fmt.Sprintf("%s:x:%d:\n", User, userID),
	"etc/shadow": fmt.Sprintf("%s:!:20000::::::\n", User),
}

func write(image string, layers []string, claude string, extra map[string]string) error {
	seen, err := visible(layers)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(image, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	t := tar.NewWriter(out)
	add := func(h *tar.Header, from io.Reader) error {
		if err := t.WriteHeader(h); err != nil {
			return fmt.Errorf("%s: %w", h.Name, err)
		}
		_, err := io.Copy(t, from)
		return err
	}
	for i, layer := range layers {
		err := each(layer, func(h *tar.Header, from io.Reader) error {
			if at, ok := seen[h.Name]; !ok || at != i || h.Name == "" {
				return nil
			}
			if line := accounts[h.Name]; line != "" {
				h.Size += int64(len(line))
				from = io.MultiReader(from, strings.NewReader(line))
			}
			return add(h, from)
		})
		if err != nil {
			return err
		}
	}
	found := false
	err = each(claude, func(h *tar.Header, from io.Reader) error {
		if h.Name != "package/claude" {
			return nil
		}
		found = true
		return add(&tar.Header{Typeflag: tar.TypeReg, Name: "usr/local/bin/claude", Mode: 0o755, Size: h.Size}, from)
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("the Claude Code package holds no program")
	}
	home := &tar.Header{Typeflag: tar.TypeDir, Name: strings.TrimPrefix(Home, "/") + "/", Mode: 0o755, Uid: userID, Gid: userID}
	if err := add(home, strings.NewReader("")); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(extra)) {
		data, err := os.ReadFile(extra[name])
		if err != nil {
			return err
		}
		h := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(data))}
		if err := add(h, strings.NewReader(string(data))); err != nil {
			return err
		}
	}
	return errors.Join(t.Close(), out.Close())
}
