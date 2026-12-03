package github

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An unrecognised 422 says what GitHub said (its error message only, trimmed),
// so a person can tell a validation failure from an outage.
func TestUnknown422CarriesGitHubsMessage(t *testing.T) {
	long := strings.Repeat("x", 1000)
	for name, tc := range map[string]struct{ body, want, notWant string }{
		"message":         {`{"message":"Validation Failed","documentation_url":"https://docs.github.com/x"}`, "Validation Failed", "docs.github.com"},
		"long message":    {`{"message":"` + long + `"}`, strings.Repeat("x", 100), long},
		"not json":        {"<html>secret-token-page</html>", "", "secret-token-page"},
		"message missing": {`{"errors":["secret-detail"]}`, "", "secret-detail"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP}
			var se *StatusError
			_, err := c.CommitSHA(t.Context(), "acme/web", "v1")
			if !errors.As(err, &se) || se.Code != 422 {
				t.Fatalf("err = %v, want a 422 StatusError", err)
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.notWant) {
				t.Errorf("err = %q, want %q in it and not %q", err, tc.want, tc.notWant)
			}
		})
	}
}

// A body that cannot be read is logged, and the 422 is still reported.
func TestUnreadable422BodyIsLogged(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100") // promise more than is sent
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"mess`))
	}))
	defer srv.Close()
	c := &RefClient{BaseURL: srv.URL, HTTP: testHTTP}
	var se *StatusError
	if _, err := c.CommitSHA(t.Context(), "acme/web", "v1"); !errors.As(err, &se) || se.Code != 422 {
		t.Fatalf("err = %v, want a 422 StatusError", err)
	}
	if !strings.Contains(logs.String(), "422") || !strings.Contains(logs.String(), "unexpected EOF") {
		t.Errorf("log = %q, want the read error", logs.String())
	}
}
