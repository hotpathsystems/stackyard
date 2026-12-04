package github

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

type entry struct {
	name, body string
	typ        byte
	pax        map[string]string
}

func tarball(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header"}); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: cmpTyp(e.typ), Mode: 0o644, PAXRecords: e.pax}
		switch h.Typeflag {
		case tar.TypeReg:
			h.Size = int64(len(e.body))
		case tar.TypeSymlink, tar.TypeLink:
			h.Linkname = e.body
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func cmpTyp(b byte) byte {
	if b == 0 {
		return tar.TypeReg
	}
	return b
}

func TestFetchChart(t *testing.T) {
	good := []entry{
		{name: "o-r-abc/", typ: tar.TypeDir},
		{name: "o-r-abc/README.md", body: "readme"},
		{name: "o-r-abc/deploy/chart/Chart.yaml", body: "name: x"},
		{name: "o-r-abc/deploy/chart/templates/a.yaml", body: "a"},
		{name: "o-r-abc/deploy/chartx/other.yaml", body: "no"},
	}
	tests := []struct {
		name     string
		entries  []entry
		dir      string
		maxBytes int64
		want     map[string]string
		wantErr  string
	}{
		{name: "extracts only path", entries: good, dir: "deploy/chart",
			want: map[string]string{"Chart.yaml": "name: x", "templates/a.yaml": "a"}},
		{name: "root path", entries: good, dir: ".",
			want: map[string]string{"README.md": "readme", "deploy/chart/Chart.yaml": "name: x", "deploy/chart/templates/a.yaml": "a", "deploy/chartx/other.yaml": "no"}},
		{name: "symlink in path", dir: "deploy/chart", wantErr: "unsupported entry type",
			entries: append([]entry{{name: "o-r-abc/deploy/chart/l", typ: tar.TypeSymlink, body: "/etc/passwd"}}, good...)},
		{name: "symlink outside path ignored", dir: "deploy/chart",
			entries: append([]entry{{name: "o-r-abc/other/l", typ: tar.TypeSymlink, body: "x"}}, good...),
			want:    map[string]string{"Chart.yaml": "name: x", "templates/a.yaml": "a"}},
		{name: "hardlink", dir: "deploy/chart", wantErr: "unsupported entry type",
			entries: []entry{{name: "o-r-abc/deploy/chart/h", typ: tar.TypeLink, body: "x"}}},
		{name: "traversal", dir: "deploy/chart", wantErr: "unsafe path",
			entries: []entry{{name: "o-r-abc/deploy/chart/../../../evil", body: "x"}}},
		{name: "absolute", dir: "deploy/chart", wantErr: "unsafe path",
			entries: []entry{{name: "/etc/evil", body: "x"}}},
		{name: "packaged subchart", dir: "deploy/chart", wantErr: "packaged archives",
			entries: []entry{{name: "o-r-abc/deploy/chart/charts/dep-1.0.0.tgz", body: "x"}}},
		{name: "file over budget", entries: []entry{{name: "o-r-abc/deploy/chart/big", body: strings.Repeat("x", 4000)}}, dir: "deploy/chart", maxBytes: 3000, wantErr: "size cap"},
		{name: "kept files exactly at budget", dir: "deploy/chart", maxBytes: 3000,
			entries: []entry{{name: "o-r-abc/deploy/chart/a", body: strings.Repeat("x", 1500)}, {name: "o-r-abc/deploy/chart/b", body: strings.Repeat("y", 1500)}},
			want:    map[string]string{"a": strings.Repeat("x", 1500), "b": strings.Repeat("y", 1500)}},
		{name: "kept files one byte over budget", dir: "deploy/chart", maxBytes: 3000, wantErr: "MaxBytes size cap",
			entries: []entry{{name: "o-r-abc/deploy/chart/a", body: strings.Repeat("x", 1500)}, {name: "o-r-abc/deploy/chart/b", body: strings.Repeat("y", 1501)}}},
		{name: "skipped files do not count", dir: "deploy/chart", maxBytes: 600,
			entries: append([]entry{{name: "o-r-abc/other/big", body: strings.Repeat("x", 4000)}}, good...),
			want:    map[string]string{"Chart.yaml": "name: x", "templates/a.yaml": "a"}},
		{name: "missing path", entries: good, dir: "nope", wantErr: "no files under"},
		{name: "bad dir", entries: good, dir: "../x", wantErr: "chart path"},
		{name: "absolute dir", entries: good, dir: "/x", wantErr: "chart path"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := tarball(t, tc.entries...)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/o/r/tarball/"+sha || r.Header.Get("Authorization") != "Bearer tok" {
					http.Error(w, "bad request "+r.URL.Path, http.StatusBadRequest)
					return
				}
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			c := &TarballClient{BaseURL: srv.URL, Token: StaticToken("tok"), MaxBytes: tc.maxBytes}
			got, err := c.FetchChart(t.Context(), "o/r", sha, tc.dir)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			gs := map[string]string{}
			for k, v := range got {
				gs[k] = string(v)
			}
			if !maps.Equal(gs, tc.want) {
				t.Fatalf("got %v, want %v", gs, tc.want)
			}
		})
	}
}

func TestFetchChartErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	c := &TarballClient{BaseURL: srv.URL}
	_, err := c.FetchChart(t.Context(), "o/r", sha, "x")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 403 {
		t.Fatalf("err = %v, want StatusError 403", err)
	}
	for _, tc := range []struct{ repo, commit string }{{"o", sha}, {"o/r", "main"}, {"o/r/../x", sha}} {
		if _, err := c.FetchChart(t.Context(), tc.repo, tc.commit, "x"); err == nil {
			t.Errorf("FetchChart(%q,%q) accepted", tc.repo, tc.commit)
		}
	}
}

func TestFetchChartCorruptGzipTrailer(t *testing.T) {
	body := tarball(t, entry{name: "o-r-abc/deploy/chart/Chart.yaml", body: "name: x"})
	body[len(body)-8] ^= 0xff // CRC32 of the uncompressed data
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()
	c := &TarballClient{BaseURL: srv.URL}
	if _, err := c.FetchChart(t.Context(), "o/r", sha, "deploy/chart"); err == nil {
		t.Fatal("corrupt gzip trailer accepted")
	}
}

func TestFetchChartClassifiesErrors(t *testing.T) {
	reset := strconv.FormatInt(time.Now().Add(90*time.Second).Unix(), 10)
	tests := []struct {
		name        string
		code        int
		headers     map[string]string
		rateLimited bool
		minRetry    time.Duration
	}{
		{"429 retry-after", 429, map[string]string{"Retry-After": "30"}, true, 30 * time.Second},
		{"403 exhausted", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, true, 60 * time.Second},
		{"403 plain", 403, nil, false, 0},
		{"404", 404, nil, false, 0},
		{"502", 502, nil, false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var remaining = -1
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.code)
			}))
			defer srv.Close()
			c := &TarballClient{BaseURL: srv.URL, RateLimitRemaining: func(n int) { remaining = n }}
			_, err := c.FetchChart(t.Context(), "o/r", sha, "x")
			var se *StatusError
			if !errors.As(err, &se) || se.Code != tc.code || se.RateLimited != tc.rateLimited || se.RetryAfter < tc.minRetry {
				t.Fatalf("err = %#v, want code %d rateLimited %v retry >= %v", se, tc.code, tc.rateLimited, tc.minRetry)
			}
			if _, has := tc.headers["X-RateLimit-Remaining"]; has && remaining != 0 {
				t.Errorf("RateLimitRemaining not reported: %d", remaining)
			}
		})
	}
}

func TestFetchChartSentinels(t *testing.T) {
	body := tarball(t, entry{name: "o-r-abc/other/f", body: "x"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()
	c := &TarballClient{BaseURL: srv.URL}
	if _, err := c.FetchChart(t.Context(), "o/r", sha, "deploy"); !errors.Is(err, ErrNoChart) {
		t.Errorf("err = %v, want ErrNoChart", err)
	}
	if _, err := c.FetchChart(t.Context(), "o/r", "main", "deploy"); !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
}
