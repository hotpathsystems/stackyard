package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

var testHTTP = &http.Client{Timeout: 5 * time.Second}

func TestCommitSHAFreshWindowSkipsRequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(sha1x))
	}))
	defer srv.Close()
	now := time.Now()
	c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP, Now: func() time.Time { return now }}
	for range 4 {
		if _, err := c.CommitSHA(t.Context(), "acme/web", "main"); err != nil {
			t.Fatal(err)
		}
		now = now.Add(10 * time.Second)
	}
	if hits.Load() != 2 { // at +0s and +30s
		t.Errorf("hits = %d, want 2 (requests only outside the 30s freshness window)", hits.Load())
	}
}

func TestCommitSHARejectsPullNamespaceAndDotRepos(t *testing.T) {
	c := &RefClient{BaseURL: "http://unused.invalid", HTTP: testHTTP}
	for _, tc := range [][2]string{{"acme/web", "pull/5/head"}, {"acme/web", "refs/pull/5/merge"}, {"../web", "main"}, {"acme/..", "main"}, {"./x", "main"}} {
		if _, err := c.CommitSHA(t.Context(), tc[0], tc[1]); !errors.Is(err, ErrInvalidRef) {
			t.Errorf("%v: err = %v, want ErrInvalidRef", tc, err)
		}
	}
	if _, err := (&TarballClient{BaseURL: "x"}).FetchChart(t.Context(), "acme/..", sha1x, "d"); !errors.Is(err, ErrInvalid) {
		t.Errorf("tarball with .. repo: err = %v, want ErrInvalid", err)
	}
}

func TestSecondaryRateLimitBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
	}))
	defer srv.Close()
	c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP}
	var rl *RateLimitedError
	if _, err := c.CommitSHA(t.Context(), "acme/web", "main"); !errors.As(err, &rl) || time.Until(rl.Reset) < 50*time.Second {
		t.Fatalf("err = %v, want RateLimitedError about a minute out", err)
	}
}

func TestRefClientRequiresTimeout(t *testing.T) {
	for _, h := range []*http.Client{nil, {}} {
		c := &RefClient{BaseURL: "http://unused.invalid", HTTP: h}
		if _, err := c.CommitSHA(t.Context(), "acme/web", "main"); err == nil {
			t.Errorf("HTTP %+v: want an error", h)
		}
	}
}

// A caller that gives up must not cancel the round trip other callers share.
func TestSingleflightSurvivesCancelledCaller(t *testing.T) {
	arrived := make(chan struct{}, 8)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		_, _ = w.Write([]byte(sha1x))
	}))
	defer srv.Close()
	c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP}
	first, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() { _, err := c.CommitSHA(first, "acme/web", "main"); gone <- err }()
	<-arrived // the shared round trip is in flight
	stay := make(chan error, 1)
	go func() { _, err := c.CommitSHA(context.Background(), "acme/web", "main"); stay <- err }()
	cancel()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: err = %v", err)
	}
	// Whether the second caller joined the flight or started its own after
	// release, it must succeed: the cancelled caller did not abort the trip.
	close(release)
	if err := <-stay; err != nil {
		t.Fatalf("surviving caller: %v", err)
	}
}
