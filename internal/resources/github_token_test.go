package resources

import (
	"context"
	"slices"
	"testing"

	"github.com/dovocode/workstation/internal/ir"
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

func TestRefreshPackageMetadataRunsMiseSelfUpdateBestEffort(t *testing.T) {
	var calls []string
	runner := &FakeRunner{
		Handler: func(_ context.Context, cmd string, args []string, _ RunOptions) (CommandResult, error) {
			calls = append(calls, cmd+" "+args[0])
			if cmd == "mise" && args[0] == "self-update" {
				// Simulate Homebrew/apt-managed mise refusing self-update.
				return CommandResult{ExitCode: 1, Stderr: "managed by brew"}, nil
			}
			return CommandResult{ExitCode: 0}, nil
		},
	}

	resList := []ir.Resource{
		{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "grok", Version: "latest"},
		{Kind: ir.KindPackage, Manager: ir.ManagerBrew, Name: "jq"},
	}

	if err := RefreshPackageMetadata(context.Background(), resList, true, nil, runner); err != nil {
		t.Fatalf("expected best-effort mise self-update not to fail refresh: %v", err)
	}
	if !slices.Contains(calls, "brew update") || !slices.Contains(calls, "mise self-update") {
		t.Fatalf("expected brew update and mise self-update calls, got %v", calls)
	}

	// Selecting only brew must not run mise self-update.
	calls = nil
	if err := RefreshPackageMetadata(context.Background(), resList, false, []string{"package:brew:jq"}, runner); err != nil {
		t.Fatalf("expected targeted brew refresh to succeed: %v", err)
	}
	if slices.Contains(calls, "mise self-update") {
		t.Fatalf("did not expect mise self-update when only brew is selected, got %v", calls)
	}
}
