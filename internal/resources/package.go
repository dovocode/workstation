package resources

import (
	"context"
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

// ReconcilePackage installs or upgrades one package, then verifies convergence.
func ReconcilePackage(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	before, err := InspectPackage(ctx, res, runner)
	if err != nil {
		return Inspection{}, err
	}
	if before.Conflict != "" {
		return Inspection{}, fmt.Errorf("%s", before.Conflict)
	}
	if before.Migration == "mise-cask" {
		if err := assertBrewVersionAvailable(ctx, res, runner); err != nil {
			return Inspection{}, err
		}
		mise, err := InspectMiseCask(ctx, res, runner)
		if err != nil {
			return Inspection{}, err
		}
		if mise == nil {
			return Inspection{}, fmt.Errorf("mise installation changed during inspection: %s", res.Name)
		}
		if err := MigrateMiseCask(ctx, res, mise, runner); err != nil {
			return Inspection{}, err
		}
	} else {
		cmd, err := PreparePackageInstallation(ctx, res, runner, before)
		if err != nil {
			return Inspection{}, err
		}
		if err := RunPackageCommand(ctx, cmd, runner); err != nil {
			return Inspection{}, err
		}
	}

	after, err := InspectPackage(ctx, res, runner)
	if err != nil {
		return Inspection{}, err
	}
	if !after.Matches {
		if after.Conflict != "" {
			return Inspection{}, fmt.Errorf("%s", after.Conflict)
		}
		expected := res.LockedVersion
		if expected == "" {
			expected = res.Version
		}
		if expected == "" {
			expected = "no available upgrades"
		}
		installed := after.InstalledVersion
		if installed == "" {
			if after.Present {
				installed = "version unknown"
			} else {
				installed = "not present"
			}
		}
		return Inspection{}, fmt.Errorf("%s reported success but %s did not converge: expected %s; installed %s. Check the package manager output above for skipped upgrades or warnings", res.Manager, res.Name, expected, installed)
	}
	return after, nil
}

// InspectPackage queries the concrete package manager backend for presence and version match.
func InspectPackage(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	switch res.Manager {
	case ir.ManagerMise:
		return inspectMise(ctx, res, runner)
	case ir.ManagerBrew, ir.ManagerBrewCask:
		return inspectBrewCask(ctx, res, runner)
	case ir.ManagerApt:
		return inspectApt(ctx, res, runner)
	case ir.ManagerDnf, ir.ManagerYum:
		return InspectRpmPackage(ctx, res, runner)
	case ir.ManagerPacman:
		return InspectPacman(ctx, res, runner)
	case ir.ManagerFlatpak:
		return InspectFlatpak(ctx, res, runner)
	case ir.ManagerMas:
		return InspectMas(ctx, res, runner)
	case ir.ManagerSystem:
		return Inspection{}, fmt.Errorf("system package manager must be resolved before inspection")
	default:
		return Inspection{}, fmt.Errorf("unsupported package manager: %s", res.Manager)
	}
}

// PreparePackageInstallation validates an install/upgrade and exposes compatible flags for native batching.
func PreparePackageInstallation(ctx context.Context, res ir.Resource, runner Runner, before Inspection) (*PackageCommand, error) {
	if before.Conflict != "" {
		return nil, fmt.Errorf("%s", before.Conflict)
	}
	if before.Migration != "" {
		return nil, fmt.Errorf("cask migration must run separately: %s", res.Name)
	}
	if before.Matches {
		return nil, nil
	}
	switch res.Manager {
	case ir.ManagerMise:
		ver := res.LockedVersion
		if ver == "" {
			ver = res.Version
		}
		if ver == "" {
			ver = "latest"
		}
		return &PackageCommand{
			Command: "mise",
			Args:    []string{"install"},
			Targets: []string{res.Name + "@" + ver},
			Options: RunOptions{
				Environment:  MiseRunEnvironment(ctx, runner),
				StreamOutput: true,
			},
		}, nil
	case ir.ManagerDnf, ir.ManagerYum:
		return PrepareRpmPackage(ctx, res, runner, &before)
	case ir.ManagerPacman:
		return PreparePacman(ctx, res, runner, &before)
	case ir.ManagerFlatpak:
		return PrepareFlatpak(ctx, res, runner, &before)
	case ir.ManagerMas:
		return PrepareMas(ctx, res, runner, &before)
	case ir.ManagerBrew, ir.ManagerBrewCask:
		return prepareBrewInstallation(ctx, res, runner, before)
	case ir.ManagerApt:
		args := []string{"apt-get", "install", "-y"}
		spec := res.Name
		if res.LockedVersion != "" {
			args = append(args, "--allow-downgrades")
			spec = res.Name + "=" + res.LockedVersion
		}
		return &PackageCommand{
			Command: "sudo",
			Args:    args,
			Targets: []string{spec},
			Options: RunOptions{StreamOutput: true},
		}, nil
	case ir.ManagerSystem:
		return nil, fmt.Errorf("system package manager must be resolved before installation")
	default:
		return nil, fmt.Errorf("unsupported package manager: %s", res.Manager)
	}
}

// RemovePackage uninstalls one declared package, using installedVersion for exact mise removal.
func RemovePackage(ctx context.Context, res ir.Resource, runner Runner, installedVersion string) error {
	cmd, err := PreparePackageRemoval(res, installedVersion)
	if err != nil {
		return err
	}
	return RunPackageCommand(ctx, cmd, runner)
}

// PreparePackageRemoval prepares a native uninstall command for one package.
func PreparePackageRemoval(res ir.Resource, installedVersion string) (*PackageCommand, error) {
	switch res.Manager {
	case ir.ManagerMise:
		ver := installedVersion
		if ver == "" {
			ver = res.LockedVersion
		}
		if ver == "" {
			ver = res.Version
		}
		if ver == "" {
			ver = "latest"
		}
		return &PackageCommand{
			Command: "mise",
			Args:    []string{"uninstall", "--yes"},
			Targets: []string{res.Name + "@" + ver},
		}, nil
	case ir.ManagerBrew:
		return &PackageCommand{Command: "brew", Args: []string{"uninstall"}, Targets: []string{res.Name}}, nil
	case ir.ManagerBrewCask:
		return &PackageCommand{Command: "brew", Args: []string{"uninstall", "--cask"}, Targets: []string{res.Name}}, nil
	case ir.ManagerApt:
		return &PackageCommand{Command: "sudo", Args: []string{"apt-get", "remove", "-y"}, Targets: []string{res.Name}}, nil
	case ir.ManagerDnf, ir.ManagerYum:
		return &PackageCommand{Command: "sudo", Args: []string{string(res.Manager), "remove", "-y"}, Targets: []string{res.Name}}, nil
	case ir.ManagerPacman:
		return &PackageCommand{Command: "sudo", Args: []string{"pacman", "-R", "--noconfirm"}, Targets: []string{res.Name}}, nil
	case ir.ManagerFlatpak:
		return PrepareFlatpakRemoval(res), nil
	case ir.ManagerMas:
		return &PackageCommand{Command: "mas", Args: []string{"uninstall"}, Targets: []string{res.Name}}, nil
	case ir.ManagerSystem:
		return nil, fmt.Errorf("system package manager must be resolved before removal")
	default:
		return nil, fmt.Errorf("unsupported package manager: %s", res.Manager)
	}
}

func brewMutationOptions(res ir.Resource) RunOptions {
	opts := RunOptions{StreamOutput: true}
	if (res.Manager == ir.ManagerBrew || res.Manager == ir.ManagerBrewCask) && res.LockedVersion != "" {
		opts.Environment = map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1"}
	}
	return opts
}

func assertBrewVersionAvailable(ctx context.Context, res ir.Resource, runner Runner) error {
	if res.LockedVersion == "" {
		return nil
	}
	available, err := ReadAvailableBrewVersion(ctx, res, runner)
	if err != nil {
		return err
	}
	if available != res.LockedVersion {
		return fmt.Errorf("homebrew currently offers %s %s, but workstation.lock pins %s. Change its declaration to refresh the lock pin", res.Name, available, res.LockedVersion)
	}
	return nil
}

func inspectMise(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	ver := res.LockedVersion
	if ver == "" {
		ver = res.Version
	}
	if ver == "" {
		ver = "latest"
	}
	if qc := QueryCacheFromContext(ctx); qc != nil {
		if insp, ok := qc.MiseLookup(res.Name, ver, res.LockedVersion != ""); ok {
			return insp, nil
		}
	}
	spec := res.Name + "@" + ver
	out, err := runner.Run(ctx, "mise", []string{"where", spec}, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	if out.ExitCode != 0 {
		return Inspection{Present: false, Matches: false}, nil
	}
	trimmed := strings.TrimSpace(out.Stdout)
	parts := strings.Split(trimmed, "/")
	installedVersion := ""
	if len(parts) > 0 {
		installedVersion = parts[len(parts)-1]
	}
	return Inspection{Present: true, Matches: true, InstalledVersion: installedVersion}, nil
}

func inspectBrewCask(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	flag := "--formula"
	if res.Manager == ir.ManagerBrewCask {
		flag = "--cask"
	}
	qc := QueryCacheFromContext(ctx)
	if insp, ok := qc.BrewFastInspection(res); ok {
		return insp, nil
	}
	installed, cached := qc.BrewIsInstalled(res.Manager, res.Name)
	if !cached {
		out, err := runner.Run(ctx, "brew", []string{"list", flag, res.Name}, RunOptions{})
		if err != nil {
			return Inspection{}, err
		}
		installed = out.ExitCode == 0
	}
	if installed && res.LockedVersion != "" {
		return inspectPinnedBrew(ctx, res, runner, flag)
	}
	if !installed || res.Manager != ir.ManagerBrewCask || res.Upgrade == nil {
		return Inspection{Present: installed, Matches: installed}, nil
	}
	greedy := res.Upgrade.Greedy != nil && *res.Upgrade.Greedy
	if qc != nil {
		outdatedSet, err := qc.BrewCaskOutdated(ctx, runner, greedy)
		if err != nil {
			return Inspection{}, err
		}
		shortName := res.Name
		if item, ok := qc.BrewInfoItem(res.Manager, res.Name); ok {
			if tok, ok := item["token"].(string); ok && tok != "" {
				shortName = tok
			}
		}
		return Inspection{Present: true, Matches: !outdatedSet[res.Name] && !outdatedSet[shortName]}, nil
	}
	args := []string{"outdated", "--quiet", "--cask"}
	if greedy {
		args = append(args, "--greedy")
	}
	args = append(args, res.Name)
	outdated, err := RequireSuccess(ctx, runner, "brew", args, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	return Inspection{Present: true, Matches: strings.TrimSpace(outdated.Stdout) == ""}, nil
}

func inspectPinnedBrew(ctx context.Context, res ir.Resource, runner Runner, flag string) (Inspection, error) {
	installedVersion, err := ReadInstalledBrewVersion(ctx, res, runner)
	if err != nil {
		return Inspection{}, err
	}
	if installedVersion == "" && res.Manager == ir.ManagerBrewCask {
		mise, err := InspectMiseCask(ctx, res, runner)
		if err != nil {
			return Inspection{}, err
		}
		if mise != nil {
			return Inspection{Present: true, Matches: false, InstalledVersion: mise.Version, Migration: "mise-cask"}, nil
		}
	}
	if installedVersion == "" {
		return Inspection{
			Present:  true,
			Matches:  false,
			Conflict: fmt.Sprintf("Homebrew lists %s but reports no installed version. Its installation metadata may be incomplete; inspect brew info --json=v2 %s %s and repair the Homebrew installation before retrying.", res.Name, flag, res.Name),
		}, nil
	}
	return Inspection{
		Present:          true,
		Matches:          installedVersion == res.LockedVersion,
		InstalledVersion: installedVersion,
	}, nil
}

func prepareBrewInstallation(ctx context.Context, res ir.Resource, runner Runner, before Inspection) (*PackageCommand, error) {
	if err := assertBrewVersionAvailable(ctx, res, runner); err != nil {
		return nil, err
	}
	op := "install"
	if before.Present {
		op = "upgrade"
	}
	args := []string{op}
	if res.Manager == ir.ManagerBrewCask {
		args = append(args, "--cask")
		if before.Present {
			args = append(args, "--no-ask")
			if res.LockedVersion != "" || (res.Upgrade != nil && res.Upgrade.Greedy != nil && *res.Upgrade.Greedy) {
				args = append(args, "--greedy")
			}
			if res.Upgrade != nil && res.Upgrade.Force != nil && *res.Upgrade.Force {
				args = append(args, "--force")
			}
		}
	}
	return &PackageCommand{
		Command: "brew",
		Args:    args,
		Targets: []string{res.Name},
		Options: brewMutationOptions(res),
	}, nil
}

func inspectApt(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	if qc := QueryCacheFromContext(ctx); qc != nil {
		if entry, ok := qc.AptInstalled(res.Name); ok {
			installed := entry.status == "install ok installed"
			matches := installed && (res.LockedVersion == "" || entry.version == res.LockedVersion)
			return Inspection{Present: installed, Matches: matches, InstalledVersion: entry.version}, nil
		}
	}
	format := "-f=${Status}"
	if res.LockedVersion != "" {
		format = "-f=${Status}\t${Version}"
	}
	out, err := runner.Run(ctx, "dpkg-query", []string{"-W", format, res.Name}, RunOptions{})
	if err != nil {
		return Inspection{}, err
	}
	parts := strings.Split(strings.TrimSpace(out.Stdout), "\t")
	status := ""
	installedVersion := ""
	if len(parts) > 0 {
		status = parts[0]
	}
	if len(parts) > 1 {
		installedVersion = parts[1]
	}
	installed := out.ExitCode == 0 && status == "install ok installed"
	matches := installed && (res.LockedVersion == "" || installedVersion == res.LockedVersion)
	return Inspection{Present: installed, Matches: matches, InstalledVersion: installedVersion}, nil
}
