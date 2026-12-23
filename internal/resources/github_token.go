package resources

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const ghTokenTimeout = 5 * time.Second

var (
	ghTokenMu      sync.Mutex
	ghTokenChecked bool
	ghTokenCached  string
	ghTokenLookup  = defaultGHTokenLookup
)

func defaultGHTokenLookup(ctx context.Context) string {
	tctx, cancel := context.WithTimeout(ctx, ghTokenTimeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, "gh", "auth", "token")
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ResolveGitHubToken returns GITHUB_TOKEN, GH_TOKEN, or a cached token from `gh auth token`.
// Returns "" silently when no token is configured or gh is unavailable.
func ResolveGitHubToken(ctx context.Context) string {
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		return tok
	}
	if tok := strings.TrimSpace(os.Getenv("GH_TOKEN")); tok != "" {
		return tok
	}
	ghTokenMu.Lock()
	defer ghTokenMu.Unlock()
	if !ghTokenChecked {
		ghTokenChecked = true
		ghTokenCached = ghTokenLookup(ctx)
	}
	return ghTokenCached
}

// MiseRunEnvironment returns an Environment map carrying GITHUB_TOKEN for real ProcessRunner
// invocations when GITHUB_TOKEN/GH_TOKEN is unset and `gh auth token` returns a token.
func MiseRunEnvironment(ctx context.Context, runner Runner) map[string]string {
	if strings.TrimSpace(os.Getenv("GITHUB_TOKEN")) != "" || strings.TrimSpace(os.Getenv("GH_TOKEN")) != "" {
		return nil
	}
	if _, isProcess := runner.(*ProcessRunner); !isProcess {
		return nil
	}
	tok := ResolveGitHubToken(ctx)
	if tok == "" {
		return nil
	}
	return map[string]string{"GITHUB_TOKEN": tok}
}
