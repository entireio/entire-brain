package cli

import (
	"reflect"
	"testing"
)

func TestNormalizeRepoHostKeepsIPv6Intact(t *testing.T) {
	tests := map[string]string{
		"[2001:db8::1]:8443": "2001:db8::1",
		"[2001:db8::1]":      "2001:db8::1",
		"2001:db8::1":        "2001:db8::1",
		"::1":                "::1",
		"[::1]:3000":         "::1",
		"github.com:443":     "github.com",
		"GitHub.com":         "github.com",
		"github.com":         "github.com",
	}
	for in, want := range tests {
		if got := normalizeRepoHost(in); got != want {
			t.Errorf("normalizeRepoHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseRepoRemoteIPv6(t *testing.T) {
	repo := []string{"org", "repo"}
	tests := map[string]string{
		"https://[2001:db8::1]/org/repo.git":        "2001:db8::1",
		"ssh://git@[2001:db8::2]:2222/org/repo.git": "2001:db8::2",
		"https://[2001:db9::1]:8443/org/repo":       "2001:db9::1",
		"http://[::1]:3000/org/repo.git":            "::1",
		"git@[2001:db8::1]:org/repo.git":            "2001:db8::1",
		"git@[::1]:org/repo.git":                    "::1",
		"[2001:db8::3]:org/repo.git":                "2001:db8::3",
	}
	for remote, wantHost := range tests {
		host, path, ok := parseRepoRemote(remote)
		if !ok || host != wantHost || !reflect.DeepEqual(path, repo) {
			t.Errorf("parseRepoRemote(%q) = %q, %v, %v; want %q, %v, true", remote, host, path, ok, wantHost, repo)
		}
	}
}

func TestParseRepoRemoteKeepsNonIPv6Remotes(t *testing.T) {
	repo := []string{"org", "repo"}
	tests := map[string]string{
		"https://github.com/org/repo.git":          "github.com",
		"https://git.example.test:8443/org/repo":   "git.example.test",
		"ssh://git@git.example.test:2222/org/repo": "git.example.test",
		"https://192.0.2.7/org/repo.git":           "192.0.2.7",
		"git@github.com:org/repo.git":              "github.com",
		"g:org/repo.git":                           "g",
		"git.example.test/org/repo":                "git.example.test",
	}
	for remote, wantHost := range tests {
		host, path, ok := parseRepoRemote(remote)
		if !ok || host != wantHost || !reflect.DeepEqual(path, repo) {
			t.Errorf("parseRepoRemote(%q) = %q, %v, %v; want %q, %v, true", remote, host, path, ok, wantHost, repo)
		}
	}
}

func TestRepoKeyFromRemoteSeparatesIPv6Hosts(t *testing.T) {
	configDir := t.TempDir()
	remotes := []string{
		"https://[2001:db8::1]/org/repo",
		"https://[2001:db8::2]/org/repo",
		"git@[2001:db8::3]:org/repo.git",
		"http://[::1]:3000/org/repo.git",
	}
	seen := map[string]string{}
	for _, remote := range remotes {
		key, ok, err := repoKeyFromRemote(configDir, remote)
		if err != nil || !ok {
			t.Fatalf("repoKeyFromRemote(%q) = %q, %v, %v; want a key", remote, key, ok, err)
		}
		if prev, dup := seen[key]; dup {
			t.Fatalf("repoKeyFromRemote(%q) = %q, same as %q", remote, key, prev)
		}
		seen[key] = remote
	}
}
