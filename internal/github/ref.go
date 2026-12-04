package github

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// maxCacheEntries bounds the response cache.
	maxCacheEntries = 256
	defaultFreshFor = 30 * time.Second
)

var (
	// ErrNotFound means the repository, ref or pull request does not exist (or
	// is not visible to the token).
	ErrNotFound = errors.New("github: not found")
	// ErrInvalidRef wraps a repository, ref or pull request that can never be
	// resolved, so retrying cannot help.
	ErrInvalidRef = errors.New("invalid repository, ref or pull request")

	// pullRefRE matches refs into GitHub's pull namespace, which also holds
	// fork pull requests' heads.
	pullRefRE = regexp.MustCompile(`^(refs/)?pull/`)
)

// ValidRepo reports whether repo is owner/name with neither part "." or "..".
func ValidRepo(repo string) bool {
	if !repoRE.MatchString(repo) {
		return false
	}
	return !slices.ContainsFunc(strings.Split(repo, "/"), func(s string) bool { return s == "." || s == ".." })
}

// RateLimitedError is returned when GitHub's rate limit is hit; retry after Reset.
type RateLimitedError struct{ Reset time.Time }

func (e *RateLimitedError) Error() string {
	return "github: rate limited until " + e.Reset.UTC().Format(time.RFC3339)
}

// PRHead is the head of a pull request.
type PRHead struct {
	SHA      string
	HeadRepo string // full_name of the head repository; differs from the base for forks
}

// RefClient resolves refs and pull requests to commits. Results are cached:
// for FreshFor without any request, then by ETag, so an unchanged ref costs a
// conditional request that GitHub does not count against the rate limit.
type RefClient struct {
	BaseURL string
	Token   TokenSource // optional
	// HTTP is required and must have a Timeout (it bounds shared fetches).
	HTTP *http.Client
	// RateLimitRemaining, if set, receives X-RateLimit-Remaining from every response.
	RateLimitRemaining func(int)
	// Now defaults to time.Now.
	Now func() time.Time
	// FreshFor is how long a result is served without asking GitHub; 30s when zero.
	FreshFor time.Duration

	mu    sync.Mutex
	cache map[string]cacheEntry
	group singleflight.Group
}

type result struct{ sha, headRepo string }

type cacheEntry struct {
	etag    string
	res     result
	fetched time.Time
}

func (c *RefClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// CommitSHA returns the 40-hex commit that ref (branch, tag or SHA) points at.
func (c *RefClient) CommitSHA(ctx context.Context, repo, ref string) (string, error) {
	segs := strings.Split(ref, "/")
	switch {
	case !ValidRepo(repo):
		return "", fmt.Errorf("%w: repo %q", ErrInvalidRef, repo)
	case ref == "" || strings.HasPrefix(ref, "-") || slices.ContainsFunc(segs, func(s string) bool { return s == "" || s == "." || s == ".." }):
		return "", fmt.Errorf("%w: ref %q", ErrInvalidRef, ref)
	case pullRefRE.MatchString(ref):
		// Fork pull request heads live under pull/: they must go through
		// pullRequest, where the head repository is checked.
		return "", fmt.Errorf("%w: ref %q is in the pull namespace; use pullRequest", ErrInvalidRef, ref)
	}
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	res, err := c.get(ctx, "/repos/"+repo+"/commits/"+strings.Join(segs, "/"), "application/vnd.github.sha", true, func(body []byte) (result, error) {
		sha := strings.TrimSpace(string(body))
		if !commitRE.MatchString(sha) {
			return result{}, errors.New("response is not a commit SHA")
		}
		return result{sha: sha}, nil
	})
	if err != nil {
		return "", fmt.Errorf("resolve %s@%s: %w", repo, ref, err)
	}
	return res.sha, nil
}

// PullRequestHead returns the head commit and head repository of pull request n.
func (c *RefClient) PullRequestHead(ctx context.Context, repo string, n int32) (PRHead, error) {
	if !ValidRepo(repo) || n < 1 {
		return PRHead{}, fmt.Errorf("%w: repo %q or pull request %d", ErrInvalidRef, repo, n)
	}
	res, err := c.get(ctx, "/repos/"+repo+"/pulls/"+strconv.Itoa(int(n)), "application/vnd.github+json", false, func(body []byte) (result, error) {
		var pr struct {
			Head struct {
				SHA  string `json:"sha"`
				Repo *struct {
					FullName string `json:"full_name"` //nolint:tagliatelle // GitHub API field
				} `json:"repo"`
			} `json:"head"`
		}
		if err := json.Unmarshal(body, &pr); err != nil {
			return result{}, fmt.Errorf("decode: %w", err)
		}
		if !commitRE.MatchString(pr.Head.SHA) {
			return result{}, errors.New("head.sha is not a commit SHA")
		}
		// A deleted fork has a null head repo: HeadRepo stays empty, i.e. foreign.
		r := result{sha: pr.Head.SHA}
		if pr.Head.Repo != nil {
			r.headRepo = pr.Head.Repo.FullName
		}
		return r, nil
	})
	if err != nil {
		return PRHead{}, fmt.Errorf("resolve %s#%d: %w", repo, n, err)
	}
	return PRHead{SHA: res.sha, HeadRepo: res.headRepo}, nil
}

// get returns the parsed response for apiPath. Concurrent calls for the same
// request share one round trip, which outlives a cancelled caller (the HTTP
// client's Timeout bounds it); each caller still returns on its own ctx.
func (c *RefClient) get(ctx context.Context, apiPath, accept string, commits bool, parse func([]byte) (result, error)) (result, error) {
	if c.HTTP == nil || c.HTTP.Timeout <= 0 {
		return result{}, errors.New("github: RefClient.HTTP must be set with a Timeout")
	}
	key := accept + " " + apiPath
	c.mu.Lock()
	e, ok := c.cache[key]
	c.mu.Unlock()
	if ok && c.now().Sub(e.fetched) < cmp.Or(c.FreshFor, defaultFreshFor) {
		return e.res, nil
	}
	ch := c.group.DoChan(key, func() (any, error) {
		return c.fetch(context.WithoutCancel(ctx), key, apiPath, accept, commits, parse)
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return result{}, r.Err
		}
		return r.Val.(result), nil
	case <-ctx.Done():
		return result{}, fmt.Errorf("github request: %w", ctx.Err())
	}
}

func (c *RefClient) fetch(ctx context.Context, key, apiPath, accept string, commits bool, parse func([]byte) (result, error)) (result, error) {
	c.mu.Lock()
	cached, have := c.cache[key]
	c.mu.Unlock()

	req, err := newRequest(ctx, c.BaseURL, c.Token, apiPath, accept)
	if err != nil {
		return result{}, err
	}
	if have {
		req.Header.Set("If-None-Match", cached.etag)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return result{}, fmt.Errorf("github request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	observeRateLimit(resp.Header, c.RateLimitRemaining)
	switch {
	case resp.StatusCode == http.StatusNotModified && have:
		cached.fetched = c.now()
		c.store(key, cached)
		return cached.res, nil
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound:
		return result{}, ErrNotFound
	default:
		var detail string
		if commits && resp.StatusCode == http.StatusUnprocessableEntity {
			// The commits endpoint answers an unknown ref with 422 "No commit found for SHA: <ref>".
			b, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			if rerr != nil {
				slog.Warn("reading a GitHub 422 response body failed", "path", apiPath, "err", rerr)
			}
			if strings.Contains(string(b), "No commit found") {
				return result{}, ErrNotFound
			}
			detail = errorMessage(b)
		}
		se := statusError(resp, c.now())
		se.Message = detail
		if !se.RateLimited && resp.StatusCode == http.StatusForbidden {
			// Secondary limits answer 403 with the reason in the body only.
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			se.RateLimited = strings.Contains(strings.ToLower(string(b)), "rate limit")
		}
		if se.RateLimited {
			// Secondary limits may carry no reset information: wait a minute.
			return result{}, &RateLimitedError{Reset: c.now().Add(cmp.Or(se.RetryAfter, time.Minute))}
		}
		return result{}, se
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return result{}, fmt.Errorf("read response: %w", err)
	}
	res, err := parse(body)
	if err != nil {
		return result{}, err
	}
	if etag := resp.Header.Get("ETag"); etag != "" {
		c.store(key, cacheEntry{etag: etag, res: res, fetched: c.now()})
	}
	return res, nil
}

// errorMessage is the "message" of a GitHub error body, trimmed; "" if the
// body is anything else (it is never echoed whole: only GitHub's own sentence).
func errorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	m := strings.TrimSpace(e.Message)
	if len(m) > 200 {
		m = m[:200] + "..."
	}
	return m
}

func (c *RefClient) store(key string, e cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = map[string]cacheEntry{}
	}
	if _, ok := c.cache[key]; !ok && len(c.cache) >= maxCacheEntries {
		for k := range c.cache { // ponytail: arbitrary eviction, not LRU
			delete(c.cache, k)
			break
		}
	}
	c.cache[key] = e
}
