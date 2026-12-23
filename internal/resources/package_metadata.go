package resources

import (
	"context"

	"github.com/dovocode/workstation/internal/ir"
)

// RefreshPackageMetadata refreshes APT and Homebrew metadata once per selected backend before upgrade pin resolution.
func RefreshPackageMetadata(
	ctx context.Context,
	resList []ir.Resource,
	refreshAll bool,
	refreshIDs []string,
	runner Runner,
) error {
	selected := map[string]bool{}
	if !refreshAll {
		for _, id := range refreshIDs {
			selected[id] = true
		}
	}
	managers := map[ir.PackageManager]bool{}
	for _, res := range resList {
		if res.Kind != ir.KindPackage {
			continue
		}
		if refreshAll || selected[ir.ResourceID(res)] {
			managers[res.Manager] = true
		}
	}
	if managers[ir.ManagerApt] {
		if _, err := RequireSuccess(ctx, runner, "sudo", []string{"apt-get", "update", "-o", "APT::Update::Error-Mode=any"}, RunOptions{StreamOutput: true}); err != nil {
			return err
		}
	}
	if managers[ir.ManagerBrew] || managers[ir.ManagerBrewCask] {
		if _, err := RequireSuccess(ctx, runner, "brew", []string{"update"}, RunOptions{StreamOutput: true}); err != nil {
			return err
		}
	}
	return nil
}
