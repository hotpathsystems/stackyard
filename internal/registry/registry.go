// Package registry resolves image tags to digests.
package registry

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"golang.org/x/sync/singleflight"
)

const (
	defaultTTL     = time.Minute
	defaultTimeout = 15 * time.Second
	maxCacheSize   = 4096
	dockerHub      = "index.docker.io"
)

var (
	// ErrImageNotFound means the registry has no such repository or tag.
	ErrImageNotFound = errors.New("image not found")
	// ErrRegistryNotAllowed means the image's registry is not in the allowlist.
	ErrRegistryNotAllowed = errors.New("registry not allowed")

	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// immutableRE matches tags that are a full commit SHA, which CI never
	// moves. Short-SHA tags are mutable enough to get the TTL.
	immutableRE = regexp.MustCompile(`^(sha-)?[0-9a-f]{40}$`)
)

// NormalizeHost lower-cases a registry host and maps Docker Hub's aliases to
// index.docker.io, the name go-containerregistry uses.
func NormalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	switch h {
	case "docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		return dockerHub
	}
	return h
}

// Client looks up manifest digests.
type Client struct {
	// Allowed lists the registry hosts (host or host:port) images may come
	// from; empty allows none.
	Allowed  []string
	Keychain authn.Keychain // anonymous when nil
	TTL      time.Duration  // lifetime of mutable-tag entries; 1m when zero
	Timeout  time.Duration  // per lookup; 15s when zero
	// Transport replaces the SSRF-guarded default (tests only).
	Transport http.RoundTripper
	// Observe, if set, receives the duration of every registry round trip.
	Observe func(time.Duration)
	// Now defaults to time.Now.
	Now func() time.Time

	once  sync.Once
	rt    http.RoundTripper
	allow map[string]bool
	mu    sync.Mutex
	cache map[string]entry
	group singleflight.Group
}

type entry struct {
	digest  string
	expires time.Time // zero: immutable
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) init() {
	c.once.Do(func() {
		c.allow = map[string]bool{}
		for _, h := range c.Allowed {
			c.allow[NormalizeHost(h)] = true
		}
		c.rt = c.Transport
		if c.rt == nil {
			c.rt = guardedTransport(c.allow)
		}
	})
}

// Digest returns the digest of the manifest imageRef (repository:tag) points
// at. For a multi-arch image that is the index digest: no platform is chosen.
func (c *Client) Digest(ctx context.Context, imageRef string) (string, error) {
	c.init()
	ref, err := name.NewTag(imageRef)
	if err != nil {
		return "", fmt.Errorf("parse image %q: %w", imageRef, err)
	}
	if host := NormalizeHost(ref.Context().RegistryStr()); !c.allow[host] {
		return "", fmt.Errorf("%w: %s", ErrRegistryNotAllowed, host)
	}
	key := ref.String()

	c.mu.Lock()
	e, hit := c.cache[key]
	c.mu.Unlock()
	if hit && (e.expires.IsZero() || c.now().Before(e.expires)) {
		return e.digest, nil
	}

	// The shared lookup outlives a cancelled caller; its own timeout bounds it.
	ch := c.group.DoChan(key, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cmp.Or(c.Timeout, defaultTimeout))
		defer cancel()
		opts := []remote.Option{remote.WithContext(ctx), remote.WithTransport(c.rt)}
		if c.Keychain != nil {
			opts = append(opts, remote.WithAuthFromKeychain(c.Keychain))
		}
		start := time.Now()
		desc, err := remote.Head(ref, opts...)
		if c.Observe != nil {
			c.Observe(time.Since(start))
		}
		if err != nil {
			return "", classify(imageRef, err)
		}
		d := desc.Digest.String()
		if !digestRE.MatchString(d) {
			return "", fmt.Errorf("image %q: registry returned an invalid digest", imageRef)
		}
		return d, nil
	})
	var d string
	select {
	case r := <-ch:
		if r.Err != nil {
			return "", r.Err
		}
		d = r.Val.(string)
	case <-ctx.Done():
		return "", fmt.Errorf("look up %s: %w", imageRef, ctx.Err())
	}
	e = entry{digest: d}
	if !immutableRE.MatchString(ref.TagStr()) {
		e.expires = c.now().Add(cmp.Or(c.TTL, defaultTTL))
	}
	c.put(key, e)
	return d, nil
}

// put stores e, first making room: expired entries go, then one arbitrary
// mutable entry, then (only if everything is immutable) one arbitrary entry.
func (c *Client) put(key string, e entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = map[string]entry{}
	}
	if _, ok := c.cache[key]; !ok && len(c.cache) >= maxCacheSize {
		now := c.now()
		for k, old := range c.cache {
			if !old.expires.IsZero() && !now.Before(old.expires) {
				delete(c.cache, k)
			}
		}
	}
	if _, ok := c.cache[key]; !ok && len(c.cache) >= maxCacheSize {
		victim := ""
		for k, old := range c.cache {
			victim = k
			if !old.expires.IsZero() {
				break
			}
		}
		delete(c.cache, victim)
	}
	c.cache[key] = e
}

// classify maps a registry failure to ErrImageNotFound, or to a generic error
// that never embeds the transport error (which carries URLs and response bodies).
func classify(imageRef string, err error) error {
	var te *transport.Error
	if errors.As(err, &te) {
		missing := te.StatusCode == http.StatusNotFound
		for _, d := range te.Errors {
			missing = missing || d.Code == transport.ManifestUnknownErrorCode || d.Code == transport.NameUnknownErrorCode
		}
		if missing {
			return fmt.Errorf("%w: %s", ErrImageNotFound, imageRef)
		}
		return &LookupError{Image: imageRef, Status: te.StatusCode, cause: err}
	}
	return &LookupError{Image: imageRef, cause: err}
}

// LookupError is a registry failure other than a missing image. Error()
// is safe to show to users; Unwrap gives the detailed cause for logs.
type LookupError struct {
	Image  string
	Status int // HTTP status, zero for transport failures
	cause  error
}

func (e *LookupError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("registry error %d looking up %s", e.Status, e.Image)
	}
	return "registry unreachable looking up " + e.Image
}

func (e *LookupError) Unwrap() error { return e.cause }

// guardedTransport refuses to connect to loopback, link-local and other
// non-routable addresses, and to private ones unless the host is explicitly
// allowlisted. The check runs on the address actually dialed, so DNS tricks
// (rebinding, redirects, token realms) cannot reach internal services. Proxies
// are not honoured: they would bypass it.
func guardedTransport(allow map[string]bool) http.RoundTripper {
	return guardedTransportWith(allow, nil)
}

// guardedTransportWith is guardedTransport with a DNS resolver (nil: the
// system's), so a test can make a hostname resolve to a chosen address.
func guardedTransportWith(allow map[string]bool, resolver *net.Resolver) http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("dial %q: %w", addr, err)
		}
		explicit := allow[NormalizeHost(host)] || allow[NormalizeHost(addr)]
		d := &net.Dialer{Timeout: 10 * time.Second, Resolver: resolver, Control: dialControl(explicit)}
		return d.DialContext(ctx, network, addr)
	}
	return t
}

// dialControl is the net.Dialer Control hook: it sees the address actually
// about to be connected to (after DNS, for every candidate), and refuses it if
// blockedIP says so. explicit says the host was allowlisted by name.
func dialControl(explicit bool) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		h, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if ip, err := netip.ParseAddr(h); err != nil || blockedIP(ip, explicit) {
			return fmt.Errorf("connection to %s refused", h)
		}
		return nil
	}
}

// blockedIP reports whether ip is off limits: always for loopback, link-local,
// unspecified and multicast; for private and shared (CGNAT) ranges unless the
// host was explicitly allowlisted.
func blockedIP(ip netip.Addr, allowPrivate bool) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	return !allowPrivate && (ip.IsPrivate() || cgnat.Contains(ip))
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// KeychainFromFile reads a Docker config JSON ({"auths": {...}}) holding
// static credentials; hosts it does not list are accessed anonymously.
// Credential helpers are not supported; warnings says so if the file uses them.
func KeychainFromFile(path string) (kc authn.Keychain, warnings []string, err error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the operator supplies this path by flag
	if err != nil {
		return nil, nil, fmt.Errorf("read registry auth file: %w", err)
	}
	var cfg struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			IdentityToken string `json:"identitytoken"`
		} `json:"auths"`
		CredsStore  string         `json:"credsStore"`
		CredHelpers map[string]any `json:"credHelpers"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, nil, fmt.Errorf("parse registry auth file: %w", err)
	}
	if cfg.CredsStore != "" || len(cfg.CredHelpers) > 0 {
		warnings = append(warnings, "registry auth file uses credsStore/credHelpers, which are not supported; only static auths are used")
	}
	fk := fileKeychain{}
	for host, a := range cfg.Auths {
		ac := authn.AuthConfig{Auth: a.Auth, Username: a.Username, Password: a.Password, IdentityToken: a.IdentityToken}
		if a.Auth != "" && a.Username == "" {
			raw, err := base64.StdEncoding.DecodeString(a.Auth)
			user, pass, ok := strings.Cut(string(raw), ":")
			if err != nil || !ok {
				return nil, nil, fmt.Errorf("registry auth file: bad auth for %q", host)
			}
			ac.Username, ac.Password = user, pass
		}
		h := strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
		h, _, _ = strings.Cut(h, "/")
		fk[NormalizeHost(h)] = ac
	}
	return fk, warnings, nil
}

type fileKeychain map[string]authn.AuthConfig

func (k fileKeychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	if ac, ok := k[NormalizeHost(r.RegistryStr())]; ok {
		return authn.FromConfig(ac), nil
	}
	return authn.Anonymous, nil
}
