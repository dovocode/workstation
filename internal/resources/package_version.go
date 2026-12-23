package resources

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

var (
	aptCandidateRe  = regexp.MustCompile(`(?m)^\s*Candidate:\s*(\S+)\s*$`)
	goPseudoVerRe   = regexp.MustCompile(`^0\.0\.0-\d{14}-[a-f0-9]{12}$`)
)

// ResolvePackageVersion resolves a package, download, or git_repo selector to a concrete lock pin.
// Returns "" for non-lockable resources, mas apps, and rolling "latest" Homebrew casks.
func ResolvePackageVersion(ctx context.Context, res ir.Resource, runner Runner) (string, error) {
	switch res.Kind {
	case ir.KindDownload:
		return ResolveDownloadSHA256(ctx, res)
	case ir.KindGitRepo:
		return ResolveGitRepoRef(ctx, res, runner)
	case ir.KindPackage:
	default:
		return "", nil
	}
	switch res.Manager {
	case ir.ManagerMise:
		return resolveMiseVersion(ctx, res, runner)
	case ir.ManagerApt:
		if qc := QueryCacheFromContext(ctx); qc != nil {
			if cand, ok := qc.AptCandidate(res.Name); ok {
				return cand, nil
			}
		}
		out, err := RequireSuccess(ctx, runner, "apt-cache", []string{"policy", res.Name}, RunOptions{})
		if err != nil {
			return "", err
		}
		m := aptCandidateRe.FindStringSubmatch(out.Stdout)
		if m == nil || m[1] == "(none)" {
			return "", fmt.Errorf("apt has no installation candidate for %s", res.Name)
		}
		return m[1], nil
	case ir.ManagerBrew, ir.ManagerBrewCask:
		ver, err := ReadAvailableBrewVersion(ctx, res, runner)
		if err != nil {
			return "", err
		}
		if ver == "latest" {
			return "", nil
		}
		return ver, nil
	case ir.ManagerDnf, ir.ManagerYum:
		return ResolveRpmVersion(ctx, res, runner)
	case ir.ManagerPacman:
		return ResolvePacmanVersion(ctx, res, runner)
	case ir.ManagerFlatpak:
		return ResolveFlatpakVersion(ctx, res, runner)
	case ir.ManagerMas:
		return "", nil
	case ir.ManagerSystem:
		return "", fmt.Errorf("system package manager must be resolved before locking")
	default:
		return "", fmt.Errorf("unsupported package manager: %s", res.Manager)
	}
}

func resolveMiseVersion(ctx context.Context, res ir.Resource, runner Runner) (string, error) {
	if npmSpec := NpmDistTagSpec(res); npmSpec != "" {
		return ResolveNpmDistTag(ctx, npmSpec, runner)
	}
	selector := res.Version
	if selector == "" {
		selector = "latest"
	}
	if strings.HasPrefix(res.Name, "go:") && goPseudoVerRe.MatchString(selector) {
		return selector, nil
	}
	spec := res.Name + "@" + selector
	out, err := RequireSuccess(ctx, runner, "mise", []string{"latest", spec}, RunOptions{Environment: MiseRunEnvironment(ctx, runner)})
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out.Stdout)
	if len(fields) == 0 {
		return "", fmt.Errorf("mise latest %s did not report a version", spec)
	}
	return fields[len(fields)-1], nil
}
