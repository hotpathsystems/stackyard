package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

const sha1x = "0123456789abcdef0123456789abcdef01234567"

func TestCommitSHA(t *testing.T) {
	var hits, notModified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Accept") != "application/vnd.github.sha" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("headers: %v", r.Header)
		}
		if r.URL.Path != "/repos/acme/web/commits/feature/x" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-RateLimit-Remaining", "4999")
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(sha1x))
	}))
	defer srv.Close()
	var remaining int
	now := time.Now()
	c := &RefClient{BaseURL: srv.URL, Token: StaticToken("tok"), HTTP: testHTTP, Now: func() time.Time { return now }, RateLimitRemaining: func(n int) { remaining = n }}

	for range 3 {
		now = now.Add(time.Minute) // past the freshness window: forces a conditional request
		got, err := c.CommitSHA(t.Context(), "acme/web", "feature/x")
		if err != nil || got != sha1x {
			t.Fatalf("got %q, %v", got, err)
		}
	}
	if hits.Load() != 3 || notModified.Load() != 2 {
		t.Errorf("hits = %d, 304s = %d, want 3 and 2 (conditional requests after the first)", hits.Load(), notModified.Load())
	}
	if remaining != 4999 {
		t.Errorf("remaining = %d", remaining)
	}
	if _, err := c.CommitSHA(t.Context(), "acme/web", "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestCommitSHAErrors(t *testing.T) {
	reset := time.Now().Add(90 * time.Second).Truncate(time.Second)
	tests := []struct {
		name      string
		handler   http.HandlerFunc
		wantReset time.Time // zero: not a rate limit
		wantErr   error
	}{
		{"403 primary limit", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
		}, reset, nil},
		{"429 retry-after", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		}, time.Now().Add(30 * time.Second), nil},
		{"429 without headers waits a minute", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		}, time.Now().Add(time.Minute), nil},
		{"403 without headers is not a limit", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, time.Time{}, nil},
		{"5xx", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, time.Time{}, nil},
		{"not a sha", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("main")) }, time.Time{}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP}
			_, err := c.CommitSHA(t.Context(), "acme/web", "main")
			if err == nil {
				t.Fatal("want an error")
			}
			var rl *RateLimitedError
			switch {
			case !tc.wantReset.IsZero():
				if !errors.As(err, &rl) || rl.Reset.Sub(tc.wantReset).Abs() > 2*time.Second {
					t.Fatalf("err = %v, want RateLimitedError with Reset near %v", err, tc.wantReset)
				}
			case errors.As(err, &rl):
				t.Fatalf("err = %v, must not be a rate limit", err)
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestCommitSHAInvalidInput(t *testing.T) {
	c := &RefClient{BaseURL: "http://unused.invalid", HTTP: testHTTP}
	for _, tc := range [][2]string{{"acme", "main"}, {"acme/web", ""}, {"acme/web", "../x"}, {"acme/web", "a//b"}, {"acme/web", "-x"}} {
		if _, err := c.CommitSHA(t.Context(), tc[0], tc[1]); !errors.Is(err, ErrInvalidRef) {
			t.Errorf("%v: err = %v, want ErrInvalidRef", tc, err)
		}
	}
}

func TestCommitSHASingleflight(t *testing.T) {
	var hits atomic.Int32
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		arrived <- struct{}{}
		<-release
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(sha1x))
	}))
	defer srv.Close()
	now := time.Now()
	c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP, Now: func() time.Time { return now }}
	errs := make(chan error, 5)
	for range 5 {
		go func() { _, err := c.CommitSHA(context.Background(), "acme/web", "main"); errs <- err }()
	}
	<-arrived // one request is in flight; callers that join it share it, and
	// any that arrive after it finished are served from the fresh cache.
	close(release)
	for range 5 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1", hits.Load())
	}
}

func TestPullRequestHead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/web/pulls/7":
			_, _ = w.Write([]byte(`{"head":{"sha":"` + sha1x + `","repo":{"full_name":"acme/web"}}}`))
		case "/repos/acme/web/pulls/8":
			_, _ = w.Write([]byte(`{"head":{"sha":"` + sha1x + `","repo":{"full_name":"mallory/web"}}}`))
		case "/repos/acme/web/pulls/9": // fork deleted
			_, _ = w.Write([]byte(`{"head":{"sha":"` + sha1x + `","repo":null}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP}
	for n, want := range map[int32]string{7: "acme/web", 8: "mallory/web", 9: ""} {
		got, err := c.PullRequestHead(t.Context(), "acme/web", n)
		if err != nil || got.SHA != sha1x || got.HeadRepo != want {
			t.Errorf("PR %d: got %+v, %v; want repo %q", n, got, err, want)
		}
	}
	if _, err := c.PullRequestHead(t.Context(), "acme/web", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

// Real GitHub answers an unknown ref on the commits endpoint with 422, not 404.
func TestCommitSHAUnknownRef422(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"No commit found for SHA: nope","documentation_url":"https://docs.github.com/rest/commits/commits#get-a-commit"}`))
	}))
	defer srv.Close()
	c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP}
	if _, err := c.CommitSHA(t.Context(), "acme/web", "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("commits 422: err = %v, want ErrNotFound", err)
	}
	var se *StatusError
	if _, err := c.PullRequestHead(t.Context(), "acme/web", 1); !errors.As(err, &se) || se.Code != 422 || errors.Is(err, ErrNotFound) {
		t.Errorf("pulls 422: err = %v, want a 422 StatusError", err)
	}
}

func TestCommitSHAOther422AndRefNamedCommits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/web/commits/x/commits/y" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Validation Failed"}`))
	}))
	defer srv.Close()
	c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP}
	var se *StatusError
	if _, err := c.CommitSHA(t.Context(), "acme/web", "v1"); errors.Is(err, ErrNotFound) || !errors.As(err, &se) || se.Code != 422 {
		t.Errorf("other 422: err = %v, want a 422 StatusError", err)
	}
	if _, err := c.CommitSHA(t.Context(), "acme/web", "x/commits/y"); !errors.Is(err, ErrNotFound) {
		t.Errorf("404 for ref x/commits/y: err = %v, want ErrNotFound", err)
	}
}
