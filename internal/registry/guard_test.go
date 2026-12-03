package registry

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

func TestRegistryAllowlist(t *testing.T) {
	c := &Client{Allowed: []string{"docker.io", "ghcr.io"}}
	for _, ref := range []string{"evil.example.com/a/b:v1", "169.254.169.254/a/b:v1", "quay.io/a/b:v1"} {
		if _, err := c.Digest(t.Context(), ref); !errors.Is(err, ErrRegistryNotAllowed) {
			t.Errorf("%s: err = %v, want ErrRegistryNotAllowed", ref, err)
		}
	}
	// Aliases normalise: library/nginx is on index.docker.io, allowed via docker.io.
	ref, _ := name.NewTag("nginx:1")
	if !c.allowedHost(NormalizeHost(ref.Context().RegistryStr())) {
		t.Error("docker.io allowlist entry must cover Docker Hub images")
	}
}

func (c *Client) allowedHost(h string) bool { c.init(); return c.allow[h] }

func TestGuardedTransportRefusesInternalAddresses(t *testing.T) {
	// Allowlisted by name, yet loopback must stay refused; the dial check sees the real address.
	rt := guardedTransport(map[string]bool{"127.0.0.1:1": true, "localhost:1": true})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, u := range []string{"http://127.0.0.1:1/v2/", "http://localhost:1/v2/", "http://169.254.169.254/latest", "http://[::1]:1/"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
		_, err := rt.RoundTrip(req)
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%s: err = %v, want a refused connection", u, err)
		}
	}
}

func TestBlockedIP(t *testing.T) {
	tests := []struct {
		ip           string
		allowPrivate bool
		want         bool
	}{
		{"127.0.0.1", true, true},
		{"::1", true, true},
		{"169.254.169.254", true, true},
		{"fe80::1", true, true},
		{"0.0.0.0", true, true},
		{"::ffff:127.0.0.1", true, true},
		{"224.0.0.1", true, true},
		{"10.1.2.3", false, true},
		{"192.168.0.1", false, true},
		{"172.16.0.1", false, true},
		{"100.64.0.1", false, true},
		{"10.1.2.3", true, false},
		{"8.8.8.8", false, false},
		{"2606:4700::1111", false, false},
	}
	for _, tc := range tests {
		if got := blockedIP(netip.MustParseAddr(tc.ip), tc.allowPrivate); got != tc.want {
			t.Errorf("blockedIP(%s, private ok=%t) = %t, want %t", tc.ip, tc.allowPrivate, got, tc.want)
		}
	}
}

func TestImmutableOnlyFullSHAs(t *testing.T) {
	full := strings.Repeat("a", 40)
	for tag, want := range map[string]bool{"sha-" + full: true, full: true, "sha-0123456": false, "sha-" + full[:39]: false, "latest": false, "v1": false} {
		if got := immutableRE.MatchString(tag); got != want {
			t.Errorf("immutable(%q) = %t, want %t", tag, got, want)
		}
	}
}

func TestPutEvictsExpiredThenMutableNeverImmutableFirst(t *testing.T) {
	now := time.Now()
	c := &Client{Now: func() time.Time { return now }}
	for i := range maxCacheSize {
		c.put(string(rune('a'+i%26))+strings.Repeat("x", i), entry{digest: "d", expires: now.Add(time.Hour)})
	}
	c.put("immutable", entry{digest: "i"}) // evicts one mutable entry, not a flush
	if len(c.cache) != maxCacheSize || c.cache["immutable"].digest != "i" {
		t.Fatalf("size = %d, want %d with the new entry present", len(c.cache), maxCacheSize)
	}
	now = now.Add(2 * time.Hour) // everything mutable expires
	c.put("another", entry{digest: "a"})
	if len(c.cache) != 2 || c.cache["immutable"].digest != "i" {
		t.Errorf("after expiry: %d entries, want only the immutable one and the new one", len(c.cache))
	}
}

func TestKeychainDockerHubAndWarnings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	// "u:p" base64 = dTpw
	if err := os.WriteFile(p, []byte(`{"auths":{"https://index.docker.io/v1/":{"auth":"dTpw"}},"credsStore":"desktop"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	kc, warnings, err := KeychainFromFile(p)
	if err != nil || len(warnings) != 1 {
		t.Fatalf("warnings = %v, err = %v; want one warning", warnings, err)
	}
	for _, host := range []string{"docker.io", "index.docker.io", "registry-1.docker.io"} {
		reg, _ := name.NewRegistry(host)
		a, _ := kc.Resolve(reg)
		cfg, _ := a.Authorization()
		if cfg.Username != "u" {
			t.Errorf("%s: username %q, want u (Docker Hub aliases share credentials)", host, cfg.Username)
		}
	}
}

func TestLookupErrorHidesDetail(t *testing.T) {
	cause := errors.New(`GET https://internal.example/v2/: body {"secret":"x"}`)
	err := classify("ghcr.io/a/b:v1", cause)
	if strings.Contains(err.Error(), "internal.example") || strings.Contains(err.Error(), "secret") {
		t.Errorf("error %q leaks the cause", err)
	}
	if !errors.Is(err, cause) {
		t.Error("the cause must stay reachable for logs")
	}
}
