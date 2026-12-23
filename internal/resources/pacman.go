package resources

import (
	"context"
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

var pacmanEnv = map[string]string{"LC_ALL": "C"}

// ResolvePacmanVersion resolves the named package from pacman's existing sync database.
func ResolvePacmanVersion(ctx context.Context, res ir.Resource, runner Runner) (string, error) {
	if qc := QueryCacheFromContext(ctx); qc != nil {
		if v, ok := qc.PacmanCandidate(res.Name); ok {
			return v, nil
		}
	}
	out, err := RequireSuccess(ctx, runner, "pacman", []string{"-Sp", "--print-format", "%n\t%v", res.Name}, RunOptions{Environment: pacmanEnv})
	if err != nil {
		return "", err
	}
	var versions []string
	for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == res.Name && fields[1] != "" {
			versions = append(versions, fields[1])
		}
	}
	if len(versions) != 1 {
		return "", fmt.Errorf("pacman did not report a unique version for %s", res.Name)
	}
	return versions[0], nil
}

// InspectPacman queries one installed package, distinguishing absence from database/permission errors.
func InspectPacman(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	if qc := QueryCacheFromContext(ctx); qc != nil {
		if ver, present, cached := qc.PacmanInstalled(res.Name); cached {
			if !present {
				return Inspection{Present: false, Matches: false}, nil
			}
			matches := res.LockedVersion == "" || res.LockedVersion == ver
			return Inspection{Present: true, Matches: matches, InstalledVersion: ver}, nil
		}
	}
	out, err := runner.Run(ctx, "pacman", []string{"-Q", res.Name}, RunOptions{Environment: pacmanEnv})
	if err != nil {
		return Inspection{}, err
	}
	if out.ExitCode != 0 {
		if out.ExitCode == 1 && strings.TrimSpace(out.Stdout) == "" && strings.TrimSpace(out.Stderr) == fmt.Sprintf("error: package '%s' was not found", res.Name) {
			return Inspection{Present: false, Matches: false}, nil
		}
		msg := strings.TrimSpace(out.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(out.Stdout)
		}
		return Inspection{}, fmt.Errorf("pacman query failed for %s (%d): %s", res.Name, out.ExitCode, msg)
	}
	fields := strings.Fields(out.Stdout)
	if len(fields) != 2 || fields[0] != res.Name || fields[1] == "" {
		return Inspection{}, fmt.Errorf("pacman returned invalid installed information for %s", res.Name)
	}
	installedVersion := fields[1]
	matches := res.LockedVersion == "" || res.LockedVersion == installedVersion
	return Inspection{Present: true, Matches: matches, InstalledVersion: installedVersion}, nil
}

// PreparePacman verifies the sync-database pin before preparing a batchable pacman install.
func PreparePacman(ctx context.Context, res ir.Resource, runner Runner, before *Inspection) (*PackageCommand, error) {
	var insp Inspection
	if before != nil {
		insp = *before
	} else {
		var err error
		insp, err = InspectPacman(ctx, res, runner)
		if err != nil {
			return nil, err
		}
	}
	if insp.Matches {
		return nil, nil
	}
	available, err := ResolvePacmanVersion(ctx, res, runner)
	if err != nil {
		return nil, err
	}
	if res.LockedVersion != "" && available != res.LockedVersion {
		return nil, fmt.Errorf("pacman offers %s %s, but workstation.lock pins %s. Refresh the pin after your normal full system upgrade; Workstation does not fetch archived packages", res.Name, available, res.LockedVersion)
	}
	return &PackageCommand{
		Command: "sudo",
		Args:    []string{"pacman", "-S", "--needed", "--noconfirm"},
		Targets: []string{res.Name},
	}, nil
}
