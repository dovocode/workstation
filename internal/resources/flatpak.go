package resources

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

var (
	flatpakCommitRe       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	errInvalidFlatpakList = fmt.Errorf("flatpak returned an invalid application list")
)

type flatpakTarget struct {
	scope  string
	branch string
	flag   string
	remote string
	ref    string
}

func resolveFlatpakTarget(res ir.Resource) flatpakTarget {
	scope := "user"
	branch := "stable"
	remote := "flathub"
	if res.Flatpak != nil {
		if res.Flatpak.Scope != "" {
			scope = res.Flatpak.Scope
		}
		if res.Flatpak.Branch != "" {
			branch = res.Flatpak.Branch
		}
		if res.Flatpak.Remote != "" {
			remote = res.Flatpak.Remote
		}
	}
	return flatpakTarget{
		scope:  scope,
		branch: branch,
		flag:   "--" + scope,
		remote: remote,
		ref:    fmt.Sprintf("app/%s//%s", res.Name, branch),
	}
}

func validateFlatpakCommit(value string) (string, error) {
	hash := strings.TrimSpace(value)
	if !flatpakCommitRe.MatchString(hash) {
		return "", fmt.Errorf("flatpak did not report a full commit ID: %s", hash)
	}
	return hash, nil
}

// ResolveFlatpakVersion locks the app commit from the configured remote and branch.
func ResolveFlatpakVersion(ctx context.Context, res ir.Resource, runner Runner) (string, error) {
	t := resolveFlatpakTarget(res)
	out, err := RequireSuccess(ctx, runner, "flatpak", []string{"remote-info", t.flag, "--show-commit", t.remote, t.ref}, RunOptions{})
	if err != nil {
		return "", err
	}
	return validateFlatpakCommit(out.Stdout)
}

// InspectFlatpak inspects the exact app/branch and rejects origin conflicts.
func InspectFlatpak(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	t := resolveFlatpakTarget(res)
	var matchedOrigin string
	found := false
	if qc := QueryCacheFromContext(ctx); qc != nil {
		origins, err := qc.FlatpakList(ctx, runner, t.flag)
		if err != nil {
			return Inspection{}, err
		}
		matchedOrigin, found = origins[res.Name+"\x00"+t.branch]
	} else {
		out, err := RequireSuccess(ctx, runner, "flatpak", []string{"list", t.flag, "--app", "--columns=application,branch,origin"}, RunOptions{})
		if err != nil {
			return Inspection{}, err
		}
		trimmed := strings.TrimSpace(out.Stdout)
		if trimmed != "" {
			for _, line := range strings.Split(trimmed, "\n") {
				cols := strings.Split(line, "\t")
				if len(cols) != 3 || cols[0] == "" || cols[1] == "" || cols[2] == "" {
					return Inspection{}, errInvalidFlatpakList
				}
				if cols[0] == res.Name && cols[1] == t.branch {
					found = true
					matchedOrigin = cols[2]
				}
			}
		}
	}
	if !found {
		return Inspection{Present: false, Matches: false}, nil
	}
	if matchedOrigin != t.remote {
		return Inspection{
			Present:  true,
			Matches:  false,
			Conflict: fmt.Sprintf("%s is installed from %s, but the configuration requests %s. Migrate its remote explicitly.", res.Name, matchedOrigin, t.remote),
		}, nil
	}
	infoOut, err := RequireSuccess(ctx, runner, "flatpak", []string{"info", t.flag, "--show-commit", t.ref}, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	commitHash, err := validateFlatpakCommit(infoOut.Stdout)
	if err != nil {
		return Inspection{}, err
	}
	matches := res.LockedVersion == "" || commitHash == res.LockedVersion
	return Inspection{Present: true, Matches: matches, InstalledVersion: commitHash}, nil
}

// PrepareFlatpak prepares a scope/remote-specific Flatpak install or commit update.
func PrepareFlatpak(ctx context.Context, res ir.Resource, runner Runner, before *Inspection) (*PackageCommand, error) {
	var insp Inspection
	if before != nil {
		insp = *before
	} else {
		var err error
		insp, err = InspectFlatpak(ctx, res, runner)
		if err != nil {
			return nil, err
		}
	}
	if insp.Conflict != "" {
		return nil, fmt.Errorf("%s", insp.Conflict)
	}
	if insp.Matches {
		return nil, nil
	}
	t := resolveFlatpakTarget(res)
	if res.LockedVersion != "" {
		if _, err := validateFlatpakCommit(res.LockedVersion); err != nil {
			return nil, err
		}
	}
	if !insp.Present && res.LockedVersion != "" {
		currentCommit, err := ResolveFlatpakVersion(ctx, res, runner)
		if err != nil {
			return nil, err
		}
		if currentCommit != res.LockedVersion {
			return nil, fmt.Errorf("flatpak's current %s commit differs from workstation.lock. Refresh its pin before a fresh install; existing installations can update to retained historical commits", res.Name)
		}
	}
	var args []string
	if insp.Present {
		args = []string{"update", t.flag, "--noninteractive", "--assumeyes"}
		if res.LockedVersion != "" {
			args = append(args, "--commit="+res.LockedVersion)
		}
	} else {
		args = []string{"install", t.flag, "--noninteractive", "--assumeyes", "--app", t.remote}
	}
	cmd := "flatpak"
	if t.scope == "system" {
		cmd = "sudo"
		args = append([]string{"flatpak"}, args...)
	}
	return &PackageCommand{
		Command: cmd,
		Args:    args,
		Targets: []string{t.ref},
		Single:  insp.Present && res.LockedVersion != "",
	}, nil
}

// PrepareFlatpakRemoval prepares uninstall of declared refs grouped by installation scope.
func PrepareFlatpakRemoval(res ir.Resource) *PackageCommand {
	t := resolveFlatpakTarget(res)
	args := []string{"uninstall", t.flag, "--noninteractive", "--assumeyes", "--app"}
	cmd := "flatpak"
	if t.scope == "system" {
		cmd = "sudo"
		args = append([]string{"flatpak"}, args...)
	}
	return &PackageCommand{
		Command: cmd,
		Args:    args,
		Targets: []string{t.ref},
	}
}
