// Package fetch downloads files that are pinned by their SHA-256.
package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/vinhyard/bulkhead/internal/public"
)

// client reaches public addresses only, over HTTPS only, also after a redirect.
// A project names the tools it wants, and a project may be somebody else's: it
// must not make the Mac knock on doors in its own network.
var client = &http.Client{
	Transport: &http.Transport{
		ForceAttemptHTTP2: true, TLSHandshakeTimeout: 20 * time.Second, ResponseHeaderTimeout: time.Minute,
		DialContext: (&net.Dialer{Timeout: 20 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			to, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			ok, err := public.Is(to.Addr())
			if err == nil && !ok {
				err = fmt.Errorf("%s is not a public address", to.Addr())
			}
			return err
		}}).DialContext,
	},
	CheckRedirect: func(q *http.Request, before []*http.Request) error {
		if q.URL.Scheme != "https" || len(before) > 5 {
			return fmt.Errorf("refused a redirect to %s", q.URL.Redacted())
		}
		return nil
	},
}

// Get sends a request with package fetch's rules on where it may go.
func Get(q *http.Request) (*http.Response, error) {
	if q.URL.Scheme != "https" {
		return nil, fmt.Errorf("%s is not https", q.URL.Redacted())
	}
	return client.Do(q)
}

// File puts the file at url into path, unless path already holds it. It fails
// if the file is over limit bytes or its SHA-256 is not sum, and leaves nothing
// at path then. header may be nil; a redirect to another site does not get its
// Authorization.
func File(ctx context.Context, url string, header http.Header, sum string, limit int64, path string) (err error) {
	if have, err := Sum(path); err == nil && have == sum {
		return nil
	}
	q, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if header != nil {
		q.Header = header
	}
	r, err := Get(q)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, r.Status)
	}
	part, err := os.CreateTemp(filepath.Dir(path), ".download-")
	if err != nil {
		return err
	}
	defer func() {
		part.Close()
		if err != nil {
			os.Remove(part.Name())
		}
	}()
	digest := sha256.New()
	n, err := io.Copy(io.MultiWriter(part, digest), io.LimitReader(r.Body, limit+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	if n > limit {
		return fmt.Errorf("download %s: it is over %d bytes", url, limit)
	}
	if got := hex.EncodeToString(digest.Sum(nil)); got != sum {
		return fmt.Errorf("download %s: its SHA-256 is %s, not %s", url, got, sum)
	}
	return errors.Join(part.Close(), os.Rename(part.Name(), path))
}

// Sum returns a file's SHA-256 in hexadecimal.
func Sum(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
