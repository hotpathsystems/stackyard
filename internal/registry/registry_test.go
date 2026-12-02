package registry

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// newRegistry serves an in-process registry and counts requests.
func newRegistry(t *testing.T) (host string, hits *atomic.Int32) {
	t.Helper()
	hits = new(atomic.Int32)
	h := ggcrregistry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host, hits
}

// pushIndex pushes a two-platform index and returns its digest.
func pushIndex(t *testing.T, ref string) string {
	t.Helper()
	var idx v1.ImageIndex = empty.Index
	idx = mutate.IndexMediaType(idx, types.OCIImageIndex)
	for _, arch := range []string{"amd64", "arm64"} {
		img, err := random.Image(256, 1)
		if err != nil {
			t.Fatal(err)
		}
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}},
		})
	}
	tag, err := name.NewTag(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, idx); err != nil {
		t.Fatal(err)
	}
	d, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d.String()
}

func TestDigestReturnsIndexDigest(t *testing.T) {
	host, _ := newRegistry(t)
	want := pushIndex(t, host+"/acme/web:sha-0123456")
	var observed int
	c := &Client{Allowed: []string{host}, Transport: http.DefaultTransport, Observe: func(time.Duration) { observed++ }}
	got, err := c.Digest(t.Context(), host+"/acme/web:sha-0123456")
	if err != nil || got != want {
		t.Fatalf("got %q, %v; want index digest %q", got, err, want)
	}
	if observed != 1 {
		t.Errorf("observed = %d, want 1", observed)
	}
}

func TestDigestNotFound(t *testing.T) {
	host, _ := newRegistry(t)
	pushIndex(t, host+"/acme/web:other")
	c := &Client{Allowed: []string{host}, Transport: http.DefaultTransport}
	for _, ref := range []string{host + "/acme/web:sha-abcdef0", host + "/acme/missing:sha-abcdef0"} {
		if _, err := c.Digest(t.Context(), ref); !errors.Is(err, ErrImageNotFound) {
			t.Errorf("%s: err = %v, want ErrImageNotFound", ref, err)
		}
	}
}

func TestDigestInvalidRef(t *testing.T) {
	c := &Client{Allowed: []string{"ghcr.io"}}
	for _, ref := range []string{"", "ghcr.io/acme/web@sha256:abc", "Not A Ref"} {
		if _, err := c.Digest(t.Context(), ref); err == nil || errors.Is(err, ErrImageNotFound) {
			t.Errorf("%q: err = %v, want a parse error", ref, err)
		}
	}
}

func TestDigestCache(t *testing.T) {
	host, hits := newRegistry(t)
	pushIndex(t, host+"/acme/web:sha-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	pushIndex(t, host+"/acme/web:latest")
	now := time.Now()
	c := &Client{Allowed: []string{host}, Transport: http.DefaultTransport, TTL: time.Minute, Now: func() time.Time { return now }}

	lookup := func(tag string) {
		t.Helper()
		if _, err := c.Digest(t.Context(), host+"/acme/web:"+tag); err != nil {
			t.Fatal(err)
		}
	}
	count := func(tag string) int32 {
		before := hits.Load()
		lookup(tag)
		return hits.Load() - before
	}
	lookup("sha-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	lookup("latest")
	if n := count("sha-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); n != 0 {
		t.Errorf("commit tag served from registry again (%d requests)", n)
	}
	if n := count("latest"); n != 0 {
		t.Errorf("mutable tag looked up again within TTL (%d requests)", n)
	}
	now = now.Add(61 * time.Second)
	if n := count("latest"); n == 0 {
		t.Error("mutable tag not refreshed after TTL")
	}
	if n := count("sha-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); n != 0 {
		t.Errorf("commit tag must stay cached after TTL (%d requests)", n)
	}
}

func TestDigestNotFoundNotCached(t *testing.T) {
	host, _ := newRegistry(t)
	c := &Client{Allowed: []string{host}, Transport: http.DefaultTransport}
	if _, err := c.Digest(t.Context(), host+"/acme/web:sha-0123456"); !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("err = %v", err)
	}
	want := pushIndex(t, host+"/acme/web:sha-0123456") // CI catches up
	if got, err := c.Digest(t.Context(), host+"/acme/web:sha-0123456"); err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
}

func TestDigestTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	c := &Client{Allowed: []string{u.Host}, Transport: http.DefaultTransport, Timeout: 100 * time.Millisecond}
	_, err := c.Digest(t.Context(), u.Host+"/acme/web:main")
	if err == nil || errors.Is(err, ErrImageNotFound) {
		t.Fatalf("err = %v, want a timeout error", err)
	}
}

func TestKeychainFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	// "alice:s3cret" base64.
	if err := os.WriteFile(path, []byte(`{"auths":{"https://ghcr.io/v2/":{"auth":"YWxpY2U6czNjcmV0"},"quay.io":{"username":"bob","password":"pw"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	kc, _, err := KeychainFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{"ghcr.io": "alice", "quay.io": "bob", "docker.io": ""} {
		reg, _ := name.NewRegistry(host)
		a, err := kc.Resolve(reg)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := a.Authorization()
		if err != nil || cfg.Username != want {
			t.Errorf("%s: username %q, %v; want %q", host, cfg.Username, err, want)
		}
		if want == "" && a != authn.Anonymous {
			t.Errorf("%s: want anonymous", host)
		}
	}
	for _, bad := range []string{"{", `{"auths":{"x":{"auth":"!!!"}}}`} {
		p := filepath.Join(dir, "bad.json")
		_ = os.WriteFile(p, []byte(bad), 0o600)
		if _, _, err := KeychainFromFile(p); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
	if _, _, err := KeychainFromFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file: want error")
	}
}
