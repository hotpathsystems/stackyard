package github

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func chartTgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArchiveClient(t *testing.T) {
	body := chartTgz(t, map[string]string{"common/Chart.yaml": "name: common\n", "common/templates/a.yaml": "kind: ConfigMap\n"})
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/charts/common-1.0.0.tgz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	c := &ArchiveClient{HTTP: srv.Client(), Allowed: []string{srv.URL + "/charts/"}}
	ctx := context.Background()
	u := srv.URL + "/charts/common-1.0.0.tgz"

	digest, err := c.Digest(ctx, u)
	if err != nil || len(digest) != len("sha256:")+64 {
		t.Fatalf("Digest = %q, %v", digest, err)
	}
	files, err := c.Fetch(ctx, u, digest)
	if err != nil || string(files["Chart.yaml"]) != "name: common\n" || files["templates/a.yaml"] == nil {
		t.Fatalf("Fetch = %v, %v; want the files below the top directory", files, err)
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1: Fetch of a known digest is served from the cache", hits.Load())
	}

	c.cache = nil
	if _, err := c.Fetch(ctx, u, "sha256:"+strings.Repeat("0", 64)); !errors.Is(err, ErrBadArchive) {
		t.Errorf("Fetch with a stale digest: err = %v, want ErrBadArchive", err)
	}

	host := srv.Listener.Addr().String()
	for _, bad := range []string{
		"http://" + host + "/charts/common-1.0.0.tgz", // not https
		srv.URL + "/other/common-1.0.0.tgz",           // outside the prefix
		srv.URL + "/charts/../other/x.tgz",            // escapes it
		srv.URL + "/chartsevil/x.tgz",                 // shares only a string prefix
		"https://user:pw@" + host + "/charts/x.tgz",   // credentials
	} {
		if _, err := c.Digest(ctx, bad); !errors.Is(err, ErrInvalidRef) {
			t.Errorf("Digest(%q): err = %v, want ErrInvalidRef", bad, err)
		}
	}
	var se *StatusError
	if _, err := c.Digest(ctx, srv.URL+"/charts/missing.tgz"); !errors.As(err, &se) || se.Code != http.StatusNotFound {
		t.Errorf("missing archive: err = %v, want a 404 StatusError", err)
	}
	if _, err := (&ArchiveClient{HTTP: srv.Client()}).Digest(ctx, u); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("no prefixes: err = %v, want every URL refused", err)
	}

	before := hits.Load()
	if d, err := c.Digest(ctx, u); err != nil || d != digest || hits.Load() != before {
		t.Errorf("repeat Digest = %q, %v, hits +%d; want the cached digest without a fetch", d, err, hits.Load()-before)
	}
	c.Allowed = []string{srv.URL + "/elsewhere/"}
	if _, err := c.Fetch(ctx, u, digest); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("Fetch after the prefix was removed: err = %v, want ErrInvalidRef even from the cache", err)
	}
}

func TestArchiveClientRedirects(t *testing.T) {
	body := chartTgz(t, map[string]string{"c/Chart.yaml": "name: c\n"})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/charts/inside.tgz":
			http.Redirect(w, r, "/charts/real.tgz", http.StatusFound)
		case "/charts/outside.tgz":
			http.Redirect(w, r, "/private/real.tgz", http.StatusFound)
		case "/charts/real.tgz", "/private/real.tgz":
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &ArchiveClient{HTTP: srv.Client(), Allowed: []string{srv.URL + "/charts/"}}
	if _, err := c.Digest(context.Background(), srv.URL+"/charts/inside.tgz"); err != nil {
		t.Errorf("redirect within the prefix: %v", err)
	}
	if _, err := c.Digest(context.Background(), srv.URL+"/charts/outside.tgz"); !errors.Is(err, ErrInvalidRef) {
		t.Errorf("redirect out of the prefix: err = %v, want ErrInvalidRef", err)
	}
}

func TestArchiveClientCaps(t *testing.T) {
	fetch := func(body []byte, maxBytes int64) error {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
		defer srv.Close()
		c := &ArchiveClient{HTTP: srv.Client(), Allowed: []string{srv.URL + "/"}, MaxBytes: maxBytes}
		_, err := c.Digest(context.Background(), srv.URL+"/c.tgz")
		return err
	}
	two := chartTgz(t, map[string]string{"c/a": strings.Repeat("x", 2000), "c/b": strings.Repeat("y", 2000)})
	if err := fetch(two, 3000); !errors.Is(err, ErrBadArchive) || !strings.Contains(err.Error(), "MaxBytes size cap") {
		t.Fatalf("kept files over MaxBytes: err = %v", err)
	}
	if err := fetch(two, 5000); err != nil {
		t.Fatalf("kept files under MaxBytes: %v", err)
	}
	// A top-level entry is skipped, not kept, so only the stream cap
	// (twice MaxBytes here) stops a bomb hidden in one.
	bomb := chartTgz(t, map[string]string{"junk": strings.Repeat("\x00", 64<<10), "c/Chart.yaml": "name: c\n"})
	if err := fetch(bomb, 4096); !errors.Is(err, ErrBadArchive) || !strings.Contains(err.Error(), "stream size cap") {
		t.Fatalf("skipped bomb: err = %v", err)
	}
}
