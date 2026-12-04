package github

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	// maxArchiveBytes caps a chart archive download (compressed).
	maxArchiveBytes = 10 << 20
	// digestTTL is how long Digest reuses a URL's digest before fetching again,
	// so resolving on every reconcile does not re-download the archive.
	digestTTL = 5 * time.Minute
	// maxRedirects caps the redirects one fetch follows; each hop must be allowed.
	maxRedirects = 5
)

type digestAt struct {
	digest string
	at     time.Time
}

// ArchiveClient fetches packaged charts (.tgz) over https, such as Helm
// repository entries. Only URLs under an Allowed prefix are fetched: the URL
// comes from a System, so without the list a team could aim the manager at
// any endpoint it can reach.
type ArchiveClient struct {
	HTTP     *http.Client // required, with a Timeout
	Allowed  []string     // URL prefixes; empty refuses every URL
	MaxBytes int64        // cap on the extracted files; DefaultMaxBytes when zero

	mu      sync.Mutex
	cache   map[string]map[string][]byte // digest -> files
	digests map[string]digestAt          // url -> last digest seen
}

// Digest fetches the archive at u and returns "sha256:<hex>" of its bytes.
func (c *ArchiveClient) Digest(ctx context.Context, u string) (string, error) {
	if err := c.allowed(u); err != nil {
		return "", err
	}
	c.mu.Lock()
	d, ok := c.digests[u]
	c.mu.Unlock()
	if ok && time.Since(d.at) < digestTTL {
		return d.digest, nil
	}
	digest, _, err := c.get(ctx, u)
	return digest, err
}

// Fetch returns the chart files of the archive at u, keyed by their path
// below the archive's top-level directory, if its bytes still hash to digest.
func (c *ArchiveClient) Fetch(ctx context.Context, u, digest string) (map[string][]byte, error) {
	if err := c.allowed(u); err != nil {
		return nil, err
	}
	c.mu.Lock()
	files, ok := c.cache[digest]
	c.mu.Unlock()
	if ok {
		return files, nil
	}
	got, files, err := c.get(ctx, u)
	if err != nil {
		return nil, err
	}
	if got != digest {
		return nil, fmt.Errorf("%w: %s now has digest %s, the revision pinned %s", ErrBadArchive, u, got, digest)
	}
	return files, nil
}

// get checks the URL and every redirect hop against the allowlist. Digest and
// Fetch also check before their cache lookups; this check keeps any new caller safe.
func (c *ArchiveClient) get(ctx context.Context, u string) (string, map[string][]byte, error) {
	if err := c.allowed(u); err != nil {
		return "", nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return "", nil, fmt.Errorf("build request: %w", err)
	}
	// Every redirect hop must be allowed too, or one 302 from an allowed host
	// would aim the manager at any endpoint it can reach.
	hc := *c.HTTP
	hc.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("%w: chart URL %q redirects more than %d times", ErrInvalidRef, u, maxRedirects)
		}
		return c.allowed(r.URL.String())
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("fetch chart archive: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", nil, statusError(resp, time.Now())
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxArchiveBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("read chart archive: %w", err)
	}
	if len(raw) > maxArchiveBytes {
		return "", nil, fmt.Errorf("%w: %s is over the %d-byte download size cap", ErrBadArchive, u, maxArchiveBytes)
	}
	sum := sha256.Sum256(raw)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	// Every file here is kept, so the stream needs only MaxBytes plus tar
	// headers and padding; twice MaxBytes bounds a gzip bomb with room for those.
	maxBytes := cmp.Or(c.MaxBytes, DefaultMaxBytes)
	files, err := extract(bytes.NewReader(raw), "", maxBytes, 2*maxBytes)
	if err != nil {
		return "", nil, fmt.Errorf("extract %s: %w", u, err)
	}
	if len(files) == 0 {
		return "", nil, fmt.Errorf("%w: %s holds no files", ErrNoChart, u)
	}
	c.mu.Lock()
	// ponytail: a moving URL (a +master chart) adds a digest now and then;
	// dropping everything past 16 keeps memory bounded without an LRU.
	if c.cache == nil || len(c.cache) >= 16 {
		c.cache = map[string]map[string][]byte{}
	}
	c.cache[digest] = files
	if c.digests == nil || len(c.digests) >= 64 {
		c.digests = map[string]digestAt{}
	}
	c.digests[u] = digestAt{digest, time.Now()}
	c.mu.Unlock()
	return digest, files, nil
}

// allowed refuses URLs that are not https or not under an Allowed prefix.
// Prefixes are matched on the parsed URL so "https://a.example" cannot be
// satisfied by "https://a.example.evil".
func (c *ArchiveClient) allowed(u string) error {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" || p.Host == "" || p.User != nil {
		return fmt.Errorf("%w: chart URL %q must be an https URL without credentials", ErrInvalidRef, u)
	}
	if path.Clean("/"+p.Path) != "/"+strings.TrimPrefix(p.Path, "/") {
		return fmt.Errorf("%w: chart URL %q has . or .. segments", ErrInvalidRef, u)
	}
	for _, a := range c.Allowed {
		ap, err := url.Parse(a)
		if err != nil || ap.Scheme != p.Scheme || !strings.EqualFold(ap.Host, p.Host) {
			continue
		}
		if dir := strings.TrimSuffix(ap.Path, "/"); p.Path == dir || strings.HasPrefix(p.Path, dir+"/") {
			return nil
		}
	}
	return fmt.Errorf("%w: chart URL %q is not under any --chart-url-prefix", ErrInvalidRef, u)
}
