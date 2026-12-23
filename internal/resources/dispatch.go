package resources

import (
	"context"
	"fmt"

	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
)

// InspectResource delegates live inspection to the backend for res.Kind.
func InspectResource(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	switch res.Kind {
	case ir.KindProvision:
		return InspectProvision(ctx, res, runner)
	case ir.KindPackage:
		return InspectPackage(ctx, res, runner)
	case ir.KindSymlink:
		return InspectSymlink(res)
	case ir.KindLaunchAgent:
		return InspectLaunchAgent(ctx, res, runner)
	case ir.KindGeneratedFile:
		return InspectGeneratedFile(ctx, res)
	case ir.KindSystemdService:
		return InspectSystemdService(ctx, res, runner)
	case ir.KindCustomTool:
		return InspectCustomTool(res)
	case ir.KindDownload:
		return InspectDownload(res)
	case ir.KindGitRepo:
		return InspectGitRepo(ctx, res, runner)
	case ir.KindEditorExtension:
		return InspectEditorExtension(ctx, res, runner)
	case ir.KindExtension:
		resp, err := extensions.Inspect(ctx, res)
		if err != nil {
			return Inspection{}, err
		}
		return Inspection{
			Present:       resp.Present,
			Matches:       resp.Matches,
			InstalledHash: resp.InstalledHash,
			Conflict:      resp.Conflict,
		}, nil
	default:
		return Inspection{}, fmt.Errorf("unsupported resource kind: %s", res.Kind)
	}
}

// InstallOptions controls generated-file conflict handling during installation.
type InstallOptions struct {
	ManagedFile bool
}

// InstallResource installs or updates a resource through its backend and returns the resulting inspection.
func InstallResource(ctx context.Context, res ir.Resource, runner Runner, opts InstallOptions) (Inspection, error) {
	switch res.Kind {
	case ir.KindProvision:
		return InstallProvision(ctx, res, runner)
	case ir.KindPackage:
		return ReconcilePackage(ctx, res, runner)
	case ir.KindSymlink:
		if err := InstallSymlink(res); err != nil {
			return Inspection{}, err
		}
		return Inspection{Present: true, Matches: true}, nil
	case ir.KindLaunchAgent:
		if err := InstallLaunchAgent(ctx, res, runner); err != nil {
			return Inspection{}, err
		}
		return Inspection{Present: true, Matches: true}, nil
	case ir.KindGeneratedFile:
		if err := InstallGeneratedFile(ctx, res, opts.ManagedFile); err != nil {
			return Inspection{}, err
		}
		return Inspection{Present: true, Matches: true}, nil
	case ir.KindSystemdService:
		if err := InstallSystemdService(ctx, res, runner); err != nil {
			return Inspection{}, err
		}
		return Inspection{Present: true, Matches: true}, nil
	case ir.KindCustomTool:
		if err := InstallCustomTool(ctx, res, runner); err != nil {
			return Inspection{}, err
		}
		return InspectCustomTool(res)
	case ir.KindDownload:
		return InstallDownload(ctx, res)
	case ir.KindGitRepo:
		return InstallGitRepo(ctx, res, runner)
	case ir.KindEditorExtension:
		return InstallEditorExtension(ctx, res, runner)
	case ir.KindExtension:
		resp, err := extensions.Apply(ctx, res)
		if err != nil {
			return Inspection{}, err
		}
		return Inspection{
			Present:       true,
			Matches:       true,
			InstalledHash: resp.InstalledHash,
		}, nil
	default:
		return Inspection{}, fmt.Errorf("unsupported resource kind: %s", res.Kind)
	}
}

// AdoptResource activates adopted services; other matching resources require no mutation.
func AdoptResource(ctx context.Context, res ir.Resource, runner Runner) error {
	switch res.Kind {
	case ir.KindLaunchAgent:
		return InstallLaunchAgent(ctx, res, runner)
	case ir.KindSystemdService:
		return InstallSystemdService(ctx, res, runner)
	default:
		return nil
	}
}

// RemoveResource delegates removal or original-file restoration using recorded ownership metadata.
func RemoveResource(
	ctx context.Context,
	res ir.Resource,
	runner Runner,
	installedVersion string,
	originalFile *persistence.OriginalFile,
	installedHash string,
) error {
	switch res.Kind {
	case ir.KindProvision:
		// Retained setup: removing a declaration never reverses system configuration.
		return nil
	case ir.KindPackage:
		return RemovePackage(ctx, res, runner, installedVersion)
	case ir.KindSymlink:
		return RemoveSymlink(res)
	case ir.KindLaunchAgent:
		return RemoveLaunchAgent(ctx, res, runner)
	case ir.KindGeneratedFile:
		return RemoveGeneratedFile(ctx, res, originalFile, installedHash)
	case ir.KindSystemdService:
		return RemoveSystemdService(ctx, res, runner)
	case ir.KindCustomTool:
		return RemoveCustomTool(res, installedHash)
	case ir.KindDownload:
		return RemoveDownload(res)
	case ir.KindGitRepo:
		return RemoveGitRepo(ctx, res, runner)
	case ir.KindEditorExtension:
		return RemoveEditorExtension(ctx, res, runner)
	case ir.KindExtension:
		_, err := extensions.Remove(ctx, res, installedHash)
		return err
	default:
		return fmt.Errorf("unsupported resource kind: %s", res.Kind)
	}
}
