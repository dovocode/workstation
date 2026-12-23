package resources

import (
	"context"
	"testing"
)

func resetGHTokenCacheForTest(t *testing.T, lookup func(context.Context) string) {
	t.Helper()
	ghTokenMu.Lock()
	origChecked := ghTokenChecked
	origCached := ghTokenCached
	origLookup := ghTokenLookup
	ghTokenChecked = false
	ghTokenCached = ""
	ghTokenLookup = lookup
	ghTokenMu.Unlock()
	t.Cleanup(func() {
		ghTokenMu.Lock()
		ghTokenChecked = origChecked
		ghTokenCached = origCached
		ghTokenLookup = origLookup
		ghTokenMu.Unlock()
	})
}

func TestResolveGitHubTokenAndMiseRunEnvironment(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	calls := 0
	resetGHTokenCacheForTest(t, func(context.Context) string {
		calls++
		return "gho_cached_token"
	})

	// FakeRunner does not trigger host gh lookup.
	if env := MiseRunEnvironment(context.Background(), &FakeRunner{}); env != nil {
		t.Fatalf("expected nil env for FakeRunner, got %v", env)
	}
	if calls != 0 {
		t.Fatalf("expected 0 gh lookups for FakeRunner, got %d", calls)
	}

	// ProcessRunner resolves and caches the token once.
	env1 := MiseRunEnvironment(context.Background(), &ProcessRunner{})
	env2 := MiseRunEnvironment(context.Background(), &ProcessRunner{})
	if env1["GITHUB_TOKEN"] != "gho_cached_token" || env2["GITHUB_TOKEN"] != "gho_cached_token" {
		t.Fatalf("expected cached GITHUB_TOKEN, got %v and %v", env1, env2)
	}
	if calls != 1 {
		t.Fatalf("expected gh lookup to run once and cache, got %d", calls)
	}

	// Existing GITHUB_TOKEN takes precedence and avoids overriding env.
	t.Setenv("GITHUB_TOKEN", "env_token")
	if got := ResolveGitHubToken(context.Background()); got != "env_token" {
		t.Fatalf("expected env_token, got %q", got)
	}
	if env := MiseRunEnvironment(context.Background(), &ProcessRunner{}); env != nil {
		t.Fatalf("expected nil override env when GITHUB_TOKEN is already set, got %v", env)
	}
}
