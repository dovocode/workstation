package resources

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

func isFullCommitSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func effectiveGitCommit(res ir.Resource) string {
	if isFullCommitSHA(res.Ref) {
		return strings.ToLower(res.Ref)
	}
	if isFullCommitSHA(res.LockedVersion) {
		return strings.ToLower(res.LockedVersion)
	}
	return ""
}

// ResolveGitRepoRef resolves res.Ref against res.URL into a concrete 40-char commit SHA for workstation.lock.
func ResolveGitRepoRef(ctx context.Context, res ir.Resource, runner Runner) (string, error) {
	if isFullCommitSHA(res.Ref) {
		return strings.ToLower(res.Ref), nil
	}
	ref := strings.TrimSpace(res.Ref)
	if ref == "" {
		ref = "HEAD"
	}
	args := []string{"ls-remote", res.URL, ref}
	out, err := RequireSuccess(ctx, runner, "git", args, RunOptions{})
	if err != nil {
		return "", err
	}
	// Prefer exact match, or peeled tag ^{} when present.
	var commit string
	for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !isFullCommitSHA(fields[0]) {
			continue
		}
		sha := strings.ToLower(fields[0])
		name := fields[1]
		if strings.HasSuffix(name, "^{}") {
			return sha, nil
		}
		if commit == "" {
			commit = sha
		}
	}
	if commit == "" {
		return "", fmt.Errorf("git ref %q not found in %s", ref, res.URL)
	}
	return commit, nil
}

// InspectGitRepo checks clone presence, clean working tree, origin URL, and pinned commit SHA.
func InspectGitRepo(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	info, err := os.Lstat(res.Target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Inspection{Present: false, Matches: false}, nil
		}
		return Inspection{}, err
	}
	if !info.IsDir() {
		return Inspection{Present: true, Matches: false, Conflict: fmt.Sprintf("%s exists and is not a directory", res.Target)}, nil
	}
	if _, err := os.Stat(filepath.Join(res.Target, ".git")); err != nil {
		entries, readErr := os.ReadDir(res.Target)
		if readErr == nil && len(entries) == 0 {
			return Inspection{Present: false, Matches: false}, nil
		}
		return Inspection{Present: true, Matches: false, Conflict: fmt.Sprintf("%s exists and is not a git repository", res.Target)}, nil
	}

	statusRes, err := runner.Run(ctx, "git", []string{"-C", res.Target, "status", "--porcelain"}, RunOptions{})
	if err != nil || statusRes.ExitCode != 0 {
		return Inspection{}, fmt.Errorf("git status failed in %s", res.Target)
	}
	if strings.TrimSpace(statusRes.Stdout) != "" {
		return Inspection{Present: true, Matches: false, Conflict: fmt.Sprintf("%s has uncommitted local changes", res.Target)}, nil
	}

	originRes, err := runner.Run(ctx, "git", []string{"-C", res.Target, "remote", "get-url", "origin"}, RunOptions{})
	if err != nil || originRes.ExitCode != 0 {
		return Inspection{Present: true, Matches: false, Conflict: fmt.Sprintf("%s has no origin remote", res.Target)}, nil
	}
	if strings.TrimSpace(originRes.Stdout) != strings.TrimSpace(res.URL) {
		return Inspection{Present: true, Matches: false, Conflict: fmt.Sprintf("%s origin is %q, expected %q", res.Target, strings.TrimSpace(originRes.Stdout), res.URL)}, nil
	}

	headRes, err := runner.Run(ctx, "git", []string{"-C", res.Target, "rev-parse", "HEAD"}, RunOptions{})
	if err != nil || headRes.ExitCode != 0 {
		return Inspection{Present: true, Matches: false}, nil
	}
	headSHA := strings.ToLower(strings.TrimSpace(headRes.Stdout))
	wantCommit := effectiveGitCommit(res)
	if wantCommit != "" {
		return Inspection{
			Present:          true,
			Matches:          headSHA == wantCommit,
			InstalledVersion: headSHA,
			InstalledHash:    headSHA,
		}, nil
	}
	// No explicit commit pin yet: check if local ref matches HEAD.
	if res.Ref != "" {
		refRes, err := runner.Run(ctx, "git", []string{"-C", res.Target, "rev-parse", "--verify", res.Ref + "^{commit}"}, RunOptions{})
		if err == nil && refRes.ExitCode == 0 {
			want := strings.ToLower(strings.TrimSpace(refRes.Stdout))
			return Inspection{Present: true, Matches: headSHA == want, InstalledVersion: headSHA, InstalledHash: headSHA}, nil
		}
		return Inspection{Present: true, Matches: false, InstalledVersion: headSHA, InstalledHash: headSHA}, nil
	}
	return Inspection{Present: true, Matches: true, InstalledVersion: headSHA, InstalledHash: headSHA}, nil
}

// InstallGitRepo clones or updates a clean git checkout to the requested ref/commit.
func InstallGitRepo(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	insp, err := InspectGitRepo(ctx, res, runner)
	if err != nil {
		return Inspection{}, err
	}
	if insp.Matches {
		return insp, nil
	}
	if insp.Conflict != "" {
		return Inspection{}, fmt.Errorf("refusing to modify git_repo %s: %s", res.Name, insp.Conflict)
	}

	wantCommit := effectiveGitCommit(res)
	if !insp.Present {
		if err := os.MkdirAll(filepath.Dir(res.Target), 0o755); err != nil {
			return Inspection{}, err
		}
		cloneArgs := []string{"clone"}
		if res.Depth > 0 && wantCommit == "" {
			cloneArgs = append(cloneArgs, "--depth", fmt.Sprintf("%d", res.Depth))
		}
		if res.Ref != "" && !isFullCommitSHA(res.Ref) && wantCommit == "" {
			cloneArgs = append(cloneArgs, "--branch", res.Ref)
		}
		if res.Submodules {
			cloneArgs = append(cloneArgs, "--recurse-submodules")
		}
		cloneArgs = append(cloneArgs, res.URL, res.Target)
		if _, err := RequireSuccess(ctx, runner, "git", cloneArgs, RunOptions{}); err != nil {
			return Inspection{}, err
		}
	} else {
		fetchArgs := []string{"-C", res.Target, "fetch", "--tags", "origin"}
		if res.Ref != "" && !isFullCommitSHA(res.Ref) {
			fetchArgs = append(fetchArgs, res.Ref)
		}
		if _, err := RequireSuccess(ctx, runner, "git", fetchArgs, RunOptions{}); err != nil {
			return Inspection{}, err
		}
	}

	checkoutTarget := wantCommit
	if checkoutTarget == "" && res.Ref != "" {
		checkoutTarget = res.Ref
	}
	if checkoutTarget != "" {
		checkoutArgs := []string{"-C", res.Target, "checkout"}
		if wantCommit != "" {
			checkoutArgs = append(checkoutArgs, "--detach", wantCommit)
		} else {
			checkoutArgs = append(checkoutArgs, checkoutTarget)
		}
		if _, err := RequireSuccess(ctx, runner, "git", checkoutArgs, RunOptions{}); err != nil {
			// Try fetching exact commit if not already present (shallow or unadvertised ref).
			if wantCommit != "" {
				if _, fErr := RequireSuccess(ctx, runner, "git", []string{"-C", res.Target, "fetch", "origin", wantCommit}, RunOptions{}); fErr == nil {
					if _, cErr := RequireSuccess(ctx, runner, "git", checkoutArgs, RunOptions{}); cErr == nil {
						goto checkedOut
					}
				}
			}
			return Inspection{}, err
		}
	}
checkedOut:
	if res.Submodules {
		if _, err := RequireSuccess(ctx, runner, "git", []string{"-C", res.Target, "submodule", "update", "--init", "--recursive"}, RunOptions{}); err != nil {
			return Inspection{}, err
		}
	}
	return InspectGitRepo(ctx, res, runner)
}

// RemoveGitRepo deletes a managed git repository only if the working tree is clean.
func RemoveGitRepo(ctx context.Context, res ir.Resource, runner Runner) error {
	insp, err := InspectGitRepo(ctx, res, runner)
	if err != nil {
		return err
	}
	if !insp.Present {
		return nil
	}
	if insp.Conflict != "" {
		return fmt.Errorf("refusing to remove git_repo %s: %s", res.Name, insp.Conflict)
	}
	return os.RemoveAll(res.Target)
}
