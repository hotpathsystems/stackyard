package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TokenSource returns the token for one API request ("" means unauthenticated).
type TokenSource func(context.Context) (string, error)

// tokenScope is the permission set of every installation token App mints.
const tokenScope = `{"permissions":{"contents":"read","pull_requests":"read"}}`

// StaticToken always returns token.
func StaticToken(token string) TokenSource {
	return func(context.Context) (string, error) { return token, nil }
}

// App mints GitHub App installation tokens. Each token lives an hour; App
// keeps one and replaces it five minutes before it expires.
type App struct {
	BaseURL        string // e.g. https://api.github.com
	AppID          int64
	InstallationID int64
	Key            *rsa.PrivateKey
	HTTP           *http.Client // required, with a Timeout
	Now            func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// ParseAppKey reads the PEM private key GitHub issues for an App (PKCS#1,
// or PKCS#8 if it was converted).
func ParseAppKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("github app key: no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github app key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github app key: not an RSA key")
	}
	return rk, nil
}

// Token returns a valid installation token, minting one when needed.
func (a *App) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock() // held across the mint so concurrent callers share one request
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	if a.token != "" && now().Before(a.expires.Add(-5*time.Minute)) {
		return a.token, nil
	}
	jwt, err := a.jwt(now())
	if err != nil {
		return "", err
	}
	u := strings.TrimSuffix(a.BaseURL, "/") + "/app/installations/" + strconv.FormatInt(a.InstallationID, 10) + "/access_tokens"
	// Ask for read-only contents and pull requests even if the App holds more:
	// that is all stackyard reads, so a leaked token can do no more.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(tokenScope))
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("github app: mint installation token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", fmt.Errorf("github app: read token response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &e)
		return "", fmt.Errorf("github app: mint installation token: HTTP %d: %s", resp.StatusCode, e.Message)
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"` //nolint:tagliatelle // GitHub API field
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", errors.New("github app: token response has no token")
	}
	a.token, a.expires = out.Token, out.ExpiresAt
	return a.token, nil
}

// jwt signs the RS256 App JWT GitHub exchanges for an installation token:
// backdated a minute for clock skew, valid for nine (GitHub's cap is ten).
func (a *App) jwt(now time.Time) (string, error) {
	enc := base64.RawURLEncoding.EncodeToString
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": strconv.FormatInt(a.AppID, 10),
	})
	if err != nil {
		return "", fmt.Errorf("github app: encode JWT claims: %w", err)
	}
	signed := enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("github app: sign JWT: %w", err)
	}
	return signed + "." + enc(sig), nil
}
