package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name     string
		path     string
		wantTok  string
		wantWarn string // substring of the warning; "" = no warning
		wantErr  bool
	}{
		{"not asked for", "", "", "", false},
		{"token with whitespace", write("tok", "  ghp_x\n"), "ghp_x", "", false},
		{"missing file", filepath.Join(dir, "absent"), "", "does not exist", false},
		{"empty file", write("empty", ""), "", "is empty", false},
		{"whitespace-only file", write("blank", " \n\t\n"), "", "is empty", false},
		{"unreadable (a directory)", dir, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })

			tok, err := loadToken(tc.path)
			if (err != nil) != tc.wantErr || tok != tc.wantTok {
				t.Fatalf("loadToken = %q, %v; want %q, wantErr %t", tok, err, tc.wantTok, tc.wantErr)
			}
			switch {
			case tc.wantWarn == "" && logs.Len() != 0:
				t.Errorf("unexpected log output: %s", logs.String())
			case tc.wantWarn != "" && !strings.Contains(logs.String(), tc.wantWarn):
				t.Errorf("log %q does not contain %q", logs.String(), tc.wantWarn)
			}
			if strings.Contains(logs.String(), "ghp_") {
				t.Error("the token must never be logged")
			}
		})
	}
}
