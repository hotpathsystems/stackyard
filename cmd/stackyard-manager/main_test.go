package main

import "testing"

func TestCheckGitHubURL(t *testing.T) {
	for _, tc := range []struct {
		url      string
		insecure bool
		wantErr  bool
	}{
		{"https://api.github.com", false, false},
		{"http://fakegithub.stackyard-system.svc", false, true},
		{"http://fakegithub.stackyard-system.svc", true, false},
		{"ftp://example.com", true, true},
		{"api.github.com", true, true},
		{"", false, true},
	} {
		if err := checkGitHubURL(tc.url, tc.insecure); (err != nil) != tc.wantErr {
			t.Errorf("checkGitHubURL(%q, %t) = %v, wantErr %t", tc.url, tc.insecure, err, tc.wantErr)
		}
	}
}
