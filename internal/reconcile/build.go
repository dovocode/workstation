package reconcile

import (
	"context"
	"fmt"

	"github.com/dovocode/workstation/internal/bootstrap"
	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/resources"
)

// BuildConfiguration is the single orchestration path for CLI builds and upgrades:
// validate dependencies -> run lock -> --no-remove precheck -> claim -> hydrate -> bootstrap ->
// repository setup -> refresh metadata -> lock -> manifest -> apply -> after_apply -> release unused claims.
func BuildConfiguration(
	ctx context.Context,
	configPath string,
	cfg ir.ResolvedConfig,
	runner resources.Runner,
	opts BuildOptions,
) ([]Action, error) {
	// Hydrate pure DSL IR with filesystem-derived hashes/copy-file payloads before locking/planning.
	hydrated, err := resources.HydrateResources(cfg)
	if err != nil {
		return nil, err
	}
	cfg = hydrated

	if len(cfg.Extensions) > 0 {
		if _, err := extensions.ValidateConfig(ctx, cfg, extensions.DefaultSchemaCacheDir(cfg.Context.Home)); err != nil {
			return nil, err
		}
	}

	if _, err := OrderDependencies(nil, cfg.Resources); err != nil {
		return nil, err
	}
	if len(opts.RefreshIDs) > 0 {
		pkgIDs := map[string]bool{}
		for _, res := range cfg.Resources {
			if res.Kind == ir.KindPackage {
				pkgIDs[ir.ResourceID(res)] = true
			}
		}
		for _, id := range opts.RefreshIDs {
			if !pkgIDs[id] {
				return nil, fmt.Errorf("unknown package resource selected for lock refresh: %s", id)
			}
		}
	}

	var allActions []Action
	err = persistence.WithRunLock(ctx, cfg, func(ctx context.Context) error {
		if opts.NoRemove {
			state, err := persistence.ReadState(cfg.StateFile, cfg.Context.Machine)
			if err != nil {
				return err
			}
			desired := map[string]bool{}
			for _, res := range cfg.Resources {
				desired[ir.ResourceID(res)] = true
			}
			for _, entry := range state.Resources {
				if !desired[entry.ID] && entry.Resource.Kind != ir.KindProvision && (entry.Owned || entry.OriginalFile != nil) {
					return fmt.Errorf("plan contains removals; --no-remove forbids applying it")
				}
			}
		}

		if err := persistence.ClaimResources(cfg); err != nil {
			return err
		}
		if err := bootstrap.EnsurePrerequisites(ctx, cfg, runner, "", nil); err != nil {
			return err
		}

		repoIDs := map[string]bool{}
		for _, res := range cfg.Resources {
			if resources.IsRepositoryResource(res) {
				repoIDs[ir.ResourceID(res)] = true
			}
		}
		var prepared []Action
		if len(repoIDs) > 0 {
			var err error
			prepared, err = ApplyPlan(ctx, cfg, runner, opts.OnAction, opts.OnProgress, ApplyOptions{OnlyIDs: repoIDs})
			if err != nil {
				return err
			}
		}

		refreshRequested := opts.RefreshAll || len(opts.RefreshIDs) > 0
		if refreshRequested {
			if err := resources.RefreshPackageMetadata(ctx, cfg.Resources, opts.RefreshAll, opts.RefreshIDs, runner); err != nil {
				return err
			}
		}

		lockOpts := persistence.LockOptions{
			Frozen:     opts.Frozen && !refreshRequested,
			RefreshAll: opts.RefreshAll,
			RefreshIDs: opts.RefreshIDs,
			Prefetch: func(ctx context.Context, pkgs []ir.Resource) context.Context {
				qctx := resources.WithQueryCache(ctx)
				resources.PrefetchPackages(qctx, pkgs, runner, resources.PrefetchLock)
				return qctx
			},
		}
		locked, err := persistence.LockConfig(ctx, configPath, cfg, func(ctx context.Context, res ir.Resource) (string, error) {
			return resources.ResolvePackageVersion(ctx, res, runner)
		}, lockOpts)
		if err != nil {
			return err
		}

		mPath := persistence.ManifestPath(cfg)
		if err := persistence.WriteManifest(mPath, locked.Config); err != nil {
			return err
		}
		resolved := locked.Config
		resolved.Tasks = cfg.Tasks
		resolved.Aliases = cfg.Aliases

		actions, err := ApplyPlan(ctx, resolved, runner, opts.OnAction, opts.OnProgress, ApplyOptions{NoRemove: opts.NoRemove})
		if err != nil {
			return err
		}
		if err := resources.RunAfterApply(ctx, resolved, runner, opts.OnProgress); err != nil {
			return err
		}

		state, err := persistence.ReadState(cfg.StateFile, cfg.Context.Machine)
		if err != nil {
			return err
		}
		retained := map[string]bool{}
		for _, res := range cfg.Resources {
			retained[ir.ResourceID(res)] = true
		}
		for id := range state.Resources {
			retained[id] = true
		}
		if err := persistence.ReleaseUnusedClaims(cfg, retained); err != nil {
			return err
		}

		allActions = append(prepared, actions...)
		return nil
	})
	return allActions, err
}
