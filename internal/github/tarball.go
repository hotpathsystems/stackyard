// Package github fetches chart sources from GitHub's tarball API.
package github

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultMaxBytes caps the total size of the files kept from a tarball.
	DefaultMaxBytes = 20 << 20
	maxFiles        = 2000
	maxFileBytes    = 5 << 20
)

var (
	repoRE   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

var (
	// ErrInvalid wraps a repo, commit or path that can never be fetched.
	ErrInvalid = errors.New("invalid chart reference")
	// ErrNoChart means the commit has no files under the chart path.
	ErrNoChart = errors.New("no files under chart path")
)

// StatusError is returned when GitHub answers with a non-200 status.
type StatusError struct {
	Method string
	Path   string // URL path only: never the query or the token
	Code   int
	// RateLimited is set for 429 and for 403 responses that carry rate-limit
	// headers; RetryAfter says how long to wait (zero if unknown).
	RateLimited bool
	RetryAfter  time.Duration
	// Message is GitHub's own error sentence, when it gave one (trimmed).
	Message string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("github: %s %s: unexpected status %d (rate limited: %t)", e.Method, e.Path, e.Code, e.RateLimited)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

func statusError(resp *http.Response, now time.Time) *StatusError {
	e := &StatusError{Code: resp.StatusCode}
	if req := resp.Request; req != nil && req.URL != nil {
		e.Method, e.Path = req.Method, req.URL.Path
	}
	h := resp.Header
	if secs, err := strconv.Atoi(h.Get("Retry-After")); err == nil {
		e.RetryAfter = time.Duration(secs) * time.Second
	}
	if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && e.RetryAfter == 0 && h.Get("X-RateLimit-Remaining") == "0" {
		e.RetryAfter = max(time.Unix(reset, 0).Sub(now), 0)
	}
	e.RateLimited = resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && (h.Get("Retry-After") != "" || h.Get("X-RateLimit-Remaining") == "0"))
	return e
}

// observeRateLimit passes X-RateLimit-Remaining to f. An absent header is
// ignored; an unparsable one is skipped (and logged at debug), so a gauge
// never shows a made-up value.
func observeRateLimit(h http.Header, f func(int)) {
	v := h.Get("X-RateLimit-Remaining")
	if f == nil || v == "" {
		return
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		slog.Debug("ignoring unparsable X-RateLimit-Remaining", "value", v)
		return
	}
	f(n)
}

// newRequest builds a GET for an API path, authenticated when tokens is set.
func newRequest(ctx context.Context, baseURL string, tokens TokenSource, apiPath, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(baseURL, "/")+apiPath, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if tokens != nil {
		token, err := tokens(ctx)
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	req.Header.Set("Accept", accept)
	return req, nil
}

// TarballClient downloads a repository at a commit and extracts one directory.
type TarballClient struct {
	BaseURL  string      // e.g. https://api.github.com
	Token    TokenSource // optional
	HTTP     *http.Client
	MaxBytes int64 // cap on the files kept from the tarball; DefaultMaxBytes when zero
	// RateLimitRemaining, if set, receives X-RateLimit-Remaining from every response.
	RateLimitRemaining func(int)
}

// FetchChart returns the regular files under dir at repo@commit, keyed by
// their path relative to dir. Symlinks, hardlinks, absolute paths and ".."
// are rejected, as are tarballs over the size or file-count caps.
func (c *TarballClient) FetchChart(ctx context.Context, repo, commit, dir string) (map[string][]byte, error) {
	if !ValidRepo(repo) || !commitRE.MatchString(commit) {
		return nil, fmt.Errorf("%w: repo %q or commit %q", ErrInvalid, repo, commit)
	}
	prefix := path.Clean(dir)
	if path.IsAbs(dir) || prefix == ".." || strings.HasPrefix(prefix, "../") {
		return nil, fmt.Errorf("%w: chart path %q", ErrInvalid, dir)
	}
	if prefix == "." {
		prefix = ""
	}

	req, err := newRequest(ctx, c.BaseURL, c.Token, "/repos/"+repo+"/tarball/"+commit, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	resp, err := cmp.Or(c.HTTP, http.DefaultClient).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch tarball: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	observeRateLimit(resp.Header, c.RateLimitRemaining)
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp, time.Now())
	}
	files, err := extract(resp.Body, prefix, cmp.Or(c.MaxBytes, DefaultMaxBytes), repoStreamBytes)
	if err != nil {
		return nil, fmt.Errorf("extract %s@%s: %w", repo, commit, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: %q in %s@%s", ErrNoChart, dir, repo, commit)
	}
	return files, nil
}

// ErrBadArchive wraps a tarball that breaks the extraction rules; it is a
// property of the commit, so retrying cannot help.
var ErrBadArchive = errors.New("unacceptable chart archive")

// repoStreamBytes caps every decompressed byte of a repository tarball, kept or
// skipped, so a gzip bomb costs bounded work. It sits far above MaxBytes
// because a monorepo holds much more than the chart directory taken from it.
const repoStreamBytes = 1 << 30

// capReader fails once more than limit bytes have been read (bounds gzip bombs).
type capReader struct {
	r        io.Reader
	n, limit int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, fmt.Errorf("%w: decompressed stream exceeds the %d-byte stream size cap", ErrBadArchive, c.limit)
	}
	if int64(len(p)) > c.n {
		p = p[:c.n]
	}
	n, err := c.r.Read(p)
	c.n -= int64(n)
	return n, err
}

// extract returns the regular files under prefix. maxBytes is the budget for
// the files kept, spent file by file; maxStream caps all decompressed bytes,
// including the entries skipped because they sit outside prefix.
func extract(r io.Reader, prefix string, maxBytes, maxStream int64) (map[string][]byte, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}
	cr := &capReader{r: gz, n: maxStream, limit: maxStream}
	tr := tar.NewReader(cr)
	files := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// Drain so gzip verifies its CRC and length trailer.
			if _, err := io.Copy(io.Discard, cr); err != nil {
				return nil, fmt.Errorf("gzip trailer: %w", err)
			}
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("tar: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := h.Name
		if strings.HasPrefix(name, "/") || slices.Contains(strings.Split(name, "/"), "..") {
			return nil, fmt.Errorf("%w: unsafe path %q", ErrBadArchive, name)
		}
		// Strip GitHub's <owner>-<repo>-<sha>/ top-level directory.
		_, rel, ok := strings.Cut(path.Clean(name), "/")
		if !ok {
			continue
		}
		if prefix != "" {
			if rel != prefix && !strings.HasPrefix(rel, prefix+"/") {
				continue
			}
			rel = strings.TrimPrefix(strings.TrimPrefix(rel, prefix), "/")
		}
		switch h.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg:
		default: // symlink, hardlink, device, fifo, GNU sparse
			return nil, fmt.Errorf("%w: %q: unsupported entry type %q", ErrBadArchive, name, string(h.Typeflag))
		}
		for k := range h.PAXRecords {
			if strings.HasPrefix(k, "GNU.sparse") {
				return nil, fmt.Errorf("%w: %q: sparse files are not allowed", ErrBadArchive, name)
			}
		}
		if ext := strings.ToLower(path.Ext(rel)); ext == ".tgz" || ext == ".tar" || strings.HasSuffix(strings.ToLower(rel), ".tar.gz") {
			return nil, fmt.Errorf("%w: %q: packaged archives are not allowed", ErrBadArchive, name)
		}
		if h.Size > maxFileBytes {
			return nil, fmt.Errorf("%w: %q is %d bytes, over the %d-byte per-file size cap", ErrBadArchive, name, h.Size, maxFileBytes)
		}
		if h.Size > maxBytes {
			return nil, fmt.Errorf("%w: %q (%d bytes) takes the kept files over the MaxBytes size cap (%d bytes left)", ErrBadArchive, name, h.Size, maxBytes)
		}
		maxBytes -= h.Size
		if len(files) >= maxFiles {
			return nil, fmt.Errorf("%w: more than %d files", ErrBadArchive, maxFiles)
		}
		b, err := io.ReadAll(io.LimitReader(tr, h.Size))
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", name, err)
		}
		files[rel] = b
	}
}
