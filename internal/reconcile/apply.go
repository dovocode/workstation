package reconcile

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/resources"
)

// ApplyPlan acquires the machine + state run lock, recovers any pending journal,
// computes the plan, executes mutations with durable checkpoints, and releases the lock.
func ApplyPlan(
	ctx context.Context,
	cfg ir.ResolvedConfig,
	runner resources.Runner,
	onAction func(Action),
	onProgress func(string),
	opts ApplyOptions,
) ([]Action, error) {
	var actions []Action
	err := persistence.WithRunLock(ctx, cfg, func(ctx context.Context) error {
		if err := persistence.RecoverJournal(ctx, cfg, func(ctx context.Context, res ir.Resource) (persistence.InspectSummary, error) {
			insp, err := resources.InspectResource(ctx, res, runner)
			if err != nil {
				return persistence.InspectSummary{}, err
			}
			return persistence.InspectSummary{
				Present:          insp.Present,
				Matches:          insp.Matches,
				InstalledVersion: insp.InstalledVersion,
				InstalledHash:    insp.InstalledHash,
			}, nil
		}); err != nil {
			return err
		}
		var err error
		actions, err = reconcileActions(ctx, cfg, runner, onAction, onProgress, opts)
		return err
	})
	return actions, err
}

func reconcileActions(
	ctx context.Context,
	cfg ir.ResolvedConfig,
	runner resources.Runner,
	onAction func(Action),
	onProgress func(string),
	opts ApplyOptions,
) ([]Action, error) {
	if onProgress != nil {
		onProgress("Inspecting resources...")
	}
	actions, planInspections, planCtx, err := createPlanWithInspections(ctx, cfg, runner, onProgress, opts.OnlyIDs)
	if err != nil {
		return nil, err
	}
	if opts.Validate != nil {
		if err := opts.Validate(actions); err != nil {
			return nil, err
		}
	}
	if onProgress != nil {
		onProgress(fmt.Sprintf("Plan: %d action(s).", len(actions)))
	}
	state, err := persistence.ReadState(cfg.StateFile, cfg.Context.Machine)
	if err != nil {
		return nil, err
	}
	if opts.NoRemove {
		for _, a := range actions {
			if a.Type == ActionRemove {
				return nil, fmt.Errorf("plan contains removals; --no-remove forbids applying it")
			}
		}
	}
	if len(actions) > 0 {
		snapshotDir := filepath.Join(filepath.Dir(cfg.StateFile), "history", fmt.Sprintf("%d-%d", time.Now().UnixMilli(), os.Getpid()))
		if err := persistence.WriteState(filepath.Join(snapshotDir, "state.json"), state); err != nil {
			return nil, err
		}
		if err := persistence.WriteManifest(filepath.Join(snapshotDir, "desired.toml"), cfg); err != nil {
			return nil, err
		}
		if onProgress != nil {
			onProgress("Recovery snapshot: " + snapshotDir)
		}
	}

	mutatedAny := false
	for i := 0; i < len(actions); i++ {
		act := actions[i]
		if IsPackageMutation(act) {
			batch := collectPackageBatch(actions, i, act)
			i += len(batch) - 1

			// Reuse plan inspections + read cache when no prior mutation could have altered package state;
			// otherwise inspect the batch once with a fresh phase QueryCache.
			var batchInsp map[string]resources.Inspection
			batchPrepCtx := ctx
			if !mutatedAny && planInspections != nil {
				batchInsp = planInspections
				batchPrepCtx = planCtx
			} else {
				batchPrepCtx = resources.WithQueryCache(ctx)
				pkgRes := make([]ir.Resource, 0, len(batch))
				for _, item := range batch {
					pkgRes = append(pkgRes, item.Resource)
				}
				resources.PrefetchPackages(batchPrepCtx, pkgRes, runner, resources.PrefetchInspect)
				batchInsp = make(map[string]resources.Inspection, len(batch))
				for _, item := range batch {
					before, err := resources.InspectPackage(batchPrepCtx, item.Resource, runner)
					if err != nil {
						return nil, err
					}
					batchInsp[item.ID] = before
				}
			}

			var journalEntries []persistence.StateEntry
			for _, item := range batch {
				if item.Type == ActionRemove {
					continue
				}
				before, ok := batchInsp[item.ID]
				if !ok {
					var err error
					before, err = resources.InspectResource(batchPrepCtx, item.Resource, runner)
					if err != nil {
						return nil, err
					}
					batchInsp[item.ID] = before
				}
				owned := (item.Previous != nil && item.Previous.Owned) || !before.Present
				var orig *persistence.OriginalFile
				if item.Previous != nil {
					orig = item.Previous.OriginalFile
				}
				e, err := buildStateEntry(item, owned, nil, orig)
				if err != nil {
					return nil, err
				}
				journalEntries = append(journalEntries, e)
			}
			if err := persistence.JournalIntent(cfg, journalEntries); err != nil {
				return nil, err
			}

			if err := applyPackageBatchWithInspections(batchPrepCtx, ctx, batch, batchInsp, runner, func(completed Action, before, after resources.Inspection) error {
				if completed.Type == ActionUpdate && after.Matches {
					if err := removeReplacedMiseVersion(ctx, completed, runner); err != nil {
						return err
					}
				}
				nextRes := cloneStateMap(state.Resources)
				if completed.Type == ActionRemove {
					delete(nextRes, completed.ID)
				} else {
					owned := (completed.Previous != nil && completed.Previous.Owned) || !before.Present
					e, err := buildStateEntry(completed, owned, &after, nil)
					if err != nil {
						return err
					}
					nextRes[completed.ID] = e
				}
				state.Resources = nextRes
				return persistence.WriteState(cfg.StateFile, state)
			}, onAction, onProgress); err != nil {
				return nil, err
			}
			mutatedAny = true
			if err := persistence.ClearJournal(cfg); err != nil {
				return nil, err
			}
			continue
		}

		var preInsp *resources.Inspection
		if act.Type == ActionAdopt && act.Resource.Kind != ir.KindLaunchAgent && act.Resource.Kind != ir.KindSystemdService {
			if insp, ok := planInspections[act.ID]; ok {
				c := insp
				preInsp = &c
			}
		} else if !mutatedAny {
			if insp, ok := planInspections[act.ID]; ok {
				c := insp
				preInsp = &c
			}
		}

		if err := applySingleAction(ctx, cfg, &state, act, preInsp, runner, onAction, onProgress); err != nil {
			return nil, err
		}
		if act.Type != ActionAdopt || act.Resource.Kind == ir.KindLaunchAgent || act.Resource.Kind == ir.KindSystemdService {
			mutatedAny = true
		}
	}

	return actions, nil
}

func applySingleAction(
	ctx context.Context,
	cfg ir.ResolvedConfig,
	state *persistence.WorkstationState,
	action Action,
	preInsp *resources.Inspection,
	runner resources.Runner,
	onAction func(Action),
	onProgress func(string),
) error {
	if onAction != nil {
		onAction(action)
	}
	nextRes := cloneStateMap(state.Resources)

	var before resources.Inspection
	var hasBefore bool
	if preInsp != nil {
		before = *preInsp
		hasBefore = true
	}

	if action.Type == ActionCreate || action.Type == ActionUpdate {
		if !hasBefore {
			var err error
			before, err = resources.InspectResource(ctx, action.Resource, runner)
			if err != nil {
				return err
			}
			hasBefore = true
		}
		orig, err := originalForUpdate(action, before)
		if err != nil {
			return err
		}
		owned := action.Resource.Kind != ir.KindProvision && ((action.Previous != nil && action.Previous.Owned) || !before.Present)
		je, err := buildStateEntry(action, owned, nil, orig)
		if err != nil {
			return err
		}
		if err := persistence.JournalIntent(cfg, []persistence.StateEntry{je}); err != nil {
			return err
		}
	}

	switch action.Type {
	case ActionAdopt:
		insp := before
		if !hasBefore {
			var err error
			insp, err = resources.InspectResource(ctx, action.Resource, runner)
			if err != nil {
				return err
			}
		}
		if err := resources.AdoptResource(ctx, action.Resource, runner); err != nil {
			return err
		}
		var orig *persistence.OriginalFile
		if action.Previous != nil {
			orig = action.Previous.OriginalFile
		}
		e, err := buildStateEntry(action, false, &insp, orig)
		if err != nil {
			return err
		}
		nextRes[action.ID] = e

	case ActionCreate:
		insp, err := resources.InstallResource(ctx, action.Resource, runner, resources.InstallOptions{})
		if err != nil {
			return err
		}
		var orig *persistence.OriginalFile
		if action.Previous != nil {
			orig = action.Previous.OriginalFile
		}
		e, err := buildStateEntry(action, action.Resource.Kind != ir.KindProvision, &insp, orig)
		if err != nil {
			return err
		}
		nextRes[action.ID] = e

	case ActionUpdate:
		if !hasBefore {
			var err error
			before, err = resources.InspectResource(ctx, action.Resource, runner)
			if err != nil {
				return err
			}
		}
		if canSkipUpdate(action, before) {
			if err := removeReplacedMiseVersion(ctx, action, runner); err != nil {
				return err
			}
			prevOwned := action.Previous != nil && action.Previous.Owned
			var prevOrig *persistence.OriginalFile
			if action.Previous != nil {
				prevOrig = action.Previous.OriginalFile
			}
			e, err := buildStateEntry(action, prevOwned, &before, prevOrig)
			if err != nil {
				return err
			}
			nextRes[action.ID] = e
		} else {
			orig, err := originalForUpdate(action, before)
			if err != nil {
				return err
			}
			if orig != nil && (action.Previous == nil || action.Previous.OriginalFile == nil) {
				backupEntry, err := buildStateEntry(action, false, nil, orig)
				if err != nil {
					return err
				}
				nextRes[action.ID] = backupEntry
				state.Resources = cloneStateMap(nextRes)
				if err := persistence.WriteState(cfg.StateFile, *state); err != nil {
					return err
				}
			}
			if action.Previous != nil && shouldRemoveBeforeUpdate(action) {
				if err := resources.RemoveResource(ctx, action.Previous.Resource, runner, action.Previous.InstalledVersion, nil, ""); err != nil {
					return err
				}
				delete(nextRes, action.ID)
				state.Resources = cloneStateMap(nextRes)
				if err := persistence.WriteState(cfg.StateFile, *state); err != nil {
					return err
				}
			}
			managedFile := action.Previous != nil && (action.Previous.Owned || action.Previous.OriginalFile != nil)
			insp, err := resources.InstallResource(ctx, action.Resource, runner, resources.InstallOptions{ManagedFile: managedFile})
			if err != nil {
				return err
			}
			if err := removeReplacedMiseVersion(ctx, action, runner); err != nil {
				return err
			}
			owned := action.Resource.Kind != ir.KindProvision && ((action.Previous != nil && action.Previous.Owned) || !before.Present)
			e, err := buildStateEntry(action, owned, &insp, orig)
			if err != nil {
				return err
			}
			nextRes[action.ID] = e
		}

	case ActionRemove:
		var prevVer, prevHash string
		var prevOrig *persistence.OriginalFile
		if action.Previous != nil {
			prevVer = action.Previous.InstalledVersion
			prevHash = action.Previous.InstalledHash
			prevOrig = action.Previous.OriginalFile
		}
		if err := resources.RemoveResource(ctx, action.Resource, runner, prevVer, prevOrig, prevHash); err != nil {
			return err
		}
		delete(nextRes, action.ID)

	case ActionForget:
		delete(nextRes, action.ID)
	}

	state.Resources = nextRes
	if err := persistence.WriteState(cfg.StateFile, *state); err != nil {
		return err
	}
	if err := persistence.ClearJournal(cfg); err != nil {
		return err
	}
	if onProgress != nil {
		onProgress(fmt.Sprintf("  Done: %s %s (state saved)", action.Type, action.ID))
	}
	return nil
}

func shouldRemoveBeforeUpdate(action Action) bool {
	if action.Previous == nil || !action.Previous.Owned {
		return false
	}
	if action.Previous.Resource.Kind == ir.KindSymlink && action.Resource.Kind == ir.KindSymlink {
		return false
	}
	if action.Previous.Resource.Kind == ir.KindGeneratedFile {
		return action.Resource.Kind != ir.KindGeneratedFile
	}
	return action.Previous.Resource.Kind != ir.KindCustomTool &&
		action.Previous.Resource.Kind != ir.KindPackage &&
		action.Previous.Resource.Kind != ir.KindDownload &&
		action.Previous.Resource.Kind != ir.KindGitRepo &&
		action.Previous.Resource.Kind != ir.KindEditorExtension
}

func removeReplacedMiseVersion(ctx context.Context, action Action, runner resources.Runner) error {
	prev := action.Previous
	if prev == nil || !prev.Owned ||
		prev.Resource.Kind != ir.KindPackage || prev.Resource.Manager != ir.ManagerMise ||
		action.Resource.Kind != ir.KindPackage || action.Resource.Manager != ir.ManagerMise {
		return nil
	}
	oldVer := prev.InstalledVersion
	if oldVer == "" {
		oldVer = prev.Resource.LockedVersion
	}
	newVer := action.Resource.LockedVersion
	if newVer == "" {
		newVer = action.Resource.Version
	}
	if oldVer != "" && newVer != "" && oldVer != newVer {
		return resources.RemoveResource(ctx, prev.Resource, runner, oldVer, nil, "")
	}
	return nil
}

func buildStateEntry(action Action, owned bool, insp *resources.Inspection, orig *persistence.OriginalFile) (persistence.StateEntry, error) {
	fp, err := ir.Fingerprint(action.Resource)
	if err != nil {
		return persistence.StateEntry{}, err
	}
	entry := persistence.StateEntry{
		ID:           action.ID,
		Fingerprint:  fp,
		Owned:        owned || ((action.Resource.Kind == ir.KindPackage || action.Resource.Kind == ir.KindEditorExtension) && action.Resource.Ownership == ir.OwnershipOwn),
		Resource:     action.Resource,
		OriginalFile: orig,
	}
	if insp != nil {
		entry.InstalledVersion = insp.InstalledVersion
		entry.InstalledHash = insp.InstalledHash
	}
	return entry, nil
}

func originalForUpdate(action Action, before resources.Inspection) (*persistence.OriginalFile, error) {
	if action.Previous != nil && action.Previous.OriginalFile != nil {
		return action.Previous.OriginalFile, nil
	}
	if action.Resource.Kind == ir.KindProvision && action.Resource.Operation != nil && action.Resource.Operation.Type == "copy-file" && before.Present {
		return resources.BackupResource(action.Resource)
	}
	if action.Resource.Kind != ir.KindGeneratedFile || (action.Previous != nil && action.Previous.Owned) || !before.Present {
		return nil, nil
	}
	switch action.Resource.IfExists {
	case ir.IfExistsOverwrite, ir.IfExistsInject, ir.IfExistsMerge:
		return resources.BackupResource(action.Resource)
	default:
		return nil, nil
	}
}

func collectPackageBatch(actions []Action, index int, first Action) []Action {
	batch := []Action{first}
	firstRemoving := first.Type == ActionRemove
	for nextIdx := index + 1; nextIdx < len(actions); nextIdx++ {
		next := actions[nextIdx]
		if !IsPackageMutation(next) || (next.Type == ActionRemove) != firstRemoving {
			break
		}
		dependsOnBatch := false
		for _, dep := range next.Resource.DependsOn {
			for _, item := range batch {
				if item.ID == dep {
					dependsOnBatch = true
					break
				}
			}
			if dependsOnBatch {
				break
			}
		}
		if dependsOnBatch {
			break
		}
		batch = append(batch, next)
	}
	return batch
}

func canSkipUpdate(action Action, before resources.Inspection) bool {
	if !before.Matches || action.Resource.Kind == ir.KindCustomTool {
		return false
	}
	if action.Reason != "service dependency changed" {
		return true
	}
	return action.Resource.Kind == ir.KindProvision &&
		action.Resource.Operation != nil &&
		action.Resource.Operation.Type == "check" &&
		(action.Resource.Operation.RestartOnChange == nil || !*action.Resource.Operation.RestartOnChange)
}

func cloneStateMap(in map[string]persistence.StateEntry) map[string]persistence.StateEntry {
	out := make(map[string]persistence.StateEntry, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Keep slices import used if needed in future or remove.
var _ = slices.Contains[[]string, string]
