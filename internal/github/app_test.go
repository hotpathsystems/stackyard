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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAppToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var mints atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/42/access_tokens" {
			http.Error(w, `{"message":"wrong endpoint"}`, http.StatusNotFound)
			return
		}
		jwt := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(jwt, ".")
		if len(parts) != 3 {
			t.Errorf("JWT has %d parts", len(parts))
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
			t.Errorf("JWT signature: %v", err)
		}
		raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var c struct {
			Iat int64  `json:"iat"`
			Exp int64  `json:"exp"`
			Iss string `json:"iss"`
		}
		_ = json.Unmarshal(raw, &c)
		if c.Iss != "7" || c.Exp-c.Iat != 600 {
			t.Errorf("claims = %+v", c)
		}
		if body, _ := io.ReadAll(r.Body); string(body) != tokenScope {
			t.Errorf("token request body = %s, want the read-only scope", body)
		}
		n := mints.Add(1)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("ghs_%d", n), "expires_at": now.Add(time.Hour)})
	}))
	defer srv.Close()

	a := &App{BaseURL: srv.URL, AppID: 7, InstallationID: 42, Key: key, HTTP: srv.Client(), Now: func() time.Time { return now }}
	for range 3 {
		if tok, err := a.Token(context.Background()); err != nil || tok != "ghs_1" {
			t.Fatalf("Token = %q, %v; want ghs_1 (cached)", tok, err)
		}
	}
	now = now.Add(56 * time.Minute) // inside the 5-minute renewal window
	if tok, err := a.Token(context.Background()); err != nil || tok != "ghs_2" {
		t.Fatalf("Token = %q, %v; want a fresh ghs_2", tok, err)
	}

	a.InstallationID = 1 // the server 404s
	a.token = ""
	if _, err := a.Token(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 404: wrong endpoint") {
		t.Fatalf("err = %v, want the HTTP status and GitHub's message", err)
	}
}

func TestParseAppKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	for name, block := range map[string]*pem.Block{
		"pkcs1": {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)},
		"pkcs8": {Type: "PRIVATE KEY", Bytes: pkcs8},
	} {
		got, err := ParseAppKey(pem.EncodeToMemory(block))
		if err != nil || !got.Equal(key) {
			t.Errorf("%s: ParseAppKey = %v", name, err)
		}
	}
	if _, err := ParseAppKey([]byte("not pem")); err == nil {
		t.Error("ParseAppKey accepted garbage")
	}
}
