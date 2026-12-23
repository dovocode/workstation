package reconcile

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/resources"
)

type preparedPkgAction struct {
	action   Action
	before   resources.Inspection
	mutation *resources.PackageCommand
}

// IsPackageMutation reports whether an action can participate in native package batching.
func IsPackageMutation(a Action) bool {
	return a.Resource.Kind == ir.KindPackage && (a.Type == ActionCreate || a.Type == ActionUpdate || a.Type == ActionRemove)
}

// ApplyPackageBatch preflights a package phase, executes grouped native transactions,
// and verifies/checkpoints every target even after partial failures.
func ApplyPackageBatch(
	ctx context.Context,
	actions []Action,
	runner resources.Runner,
	checkpoint func(action Action, before, after resources.Inspection) error,
	onAction func(Action),
	onProgress func(string),
) error {
	return applyPackageBatchWithInspections(ctx, ctx, actions, nil, runner, checkpoint, onAction, onProgress)
}

func applyPackageBatchWithInspections(
	prepCtx context.Context,
	execCtx context.Context,
	actions []Action,
	preInspections map[string]resources.Inspection,
	runner resources.Runner,
	checkpoint func(action Action, before, after resources.Inspection) error,
	onAction func(Action),
	onProgress func(string),
) error {
	groups, err := preparePackageGroups(prepCtx, actions, preInspections, runner)
	if err != nil {
		return err
	}

	for _, group := range groups {
		if err := applyPackageGroup(execCtx, group, runner, checkpoint, onAction, onProgress); err != nil {
			return err
		}
	}
	return nil
}

func preparePackageGroups(
	ctx context.Context,
	actions []Action,
	preInspections map[string]resources.Inspection,
	runner resources.Runner,
) ([][]preparedPkgAction, error) {
	prepCtx := ctx
	if resources.QueryCacheFromContext(prepCtx) == nil {
		prepCtx = resources.WithQueryCache(prepCtx)
		pkgRes := make([]ir.Resource, 0, len(actions))
		for _, a := range actions {
			pkgRes = append(pkgRes, a.Resource)
		}
		resources.PrefetchPackages(prepCtx, pkgRes, runner, resources.PrefetchInspect)
	}

	// Prepare each action's before-inspection and PackageCommand concurrently while preserving order.
	prepared := make([]preparedPkgAction, len(actions))
	var mu sync.Mutex
	var firstErr error
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup

	for i, action := range actions {
		i, action := i, action
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			mu.Lock()
			if firstErr != nil {
				mu.Unlock()
				return
			}
			mu.Unlock()

			var before resources.Inspection
			var err error
			if pre, ok := preInspections[action.ID]; ok {
				before = pre
			} else {
				before, err = resources.InspectPackage(prepCtx, action.Resource, runner)
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
			}
			if before.Conflict != "" {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("cannot manage %s: %s", action.ID, before.Conflict)
				}
				mu.Unlock()
				return
			}
			var mutation *resources.PackageCommand
			if action.Type == ActionRemove {
				if before.Present {
					prevVer := ""
					if action.Previous != nil {
						prevVer = action.Previous.InstalledVersion
					}
					mutation, err = resources.PreparePackageRemoval(action.Resource, prevVer)
				}
			} else if before.Migration == "" {
				mutation, err = resources.PreparePackageInstallation(prepCtx, action.Resource, runner, before)
			}
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			prepared[i] = preparedPkgAction{action: action, before: before, mutation: mutation}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	var groups [][]preparedPkgAction
	byKey := map[string]int{}
	for _, prep := range prepared {
		key := resources.PackageCommandKey(prep.mutation)
		if key != "" {
			if idx, ok := byKey[key]; ok {
				groups[idx] = append(groups[idx], prep)
				continue
			}
			byKey[key] = len(groups)
		}
		groups = append(groups, []preparedPkgAction{prep})
	}
	return groups, nil
}

func applyPackageGroup(
	ctx context.Context,
	group []preparedPkgAction,
	runner resources.Runner,
	checkpoint func(action Action, before, after resources.Inspection) error,
	onAction func(Action),
	onProgress func(string),
) error {
	if len(group) == 0 {
		return nil
	}
	first := group[0]
	for _, item := range group {
		if onAction != nil {
			onAction(item.action)
		}
	}
	if onProgress != nil {
		kindLabel := "Package"
		if len(group) > 1 {
			kindLabel = "Batch"
		}
		opLabel := string(first.action.Type)
		if first.mutation != nil {
			opLabel = strings.Join(first.mutation.Args, " ")
		}
		onProgress(fmt.Sprintf("  %s: %s %s (%d package(s))", kindLabel, first.action.Resource.Manager, opLabel, len(group)))
	}

	var errs []string
	if first.before.Migration != "" && first.action.Type != ActionRemove {
		if _, err := resources.ReconcilePackage(ctx, first.action.Resource, runner); err != nil {
			errs = append(errs, err.Error())
		}
	} else if first.mutation != nil {
		batched := *first.mutation
		var allTargets []string
		for _, item := range group {
			if item.mutation != nil {
				allTargets = append(allTargets, item.mutation.Targets...)
			}
		}
		batched.Targets = allTargets
		if err := resources.RunPackageCommand(ctx, &batched, runner); err != nil {
			errs = append(errs, err.Error())
		}
	}

	// Inspect every target even after a nonzero exit so partial installs are durably recorded.
	// Use a fresh post-mutation QueryCache + concurrent inspection so verification sees the new host state fast.
	verifyCtx := resources.WithQueryCache(ctx)
	verifyRes := make([]ir.Resource, 0, len(group))
	for _, item := range group {
		verifyRes = append(verifyRes, item.action.Resource)
	}
	resources.PrefetchPackages(verifyCtx, verifyRes, runner, resources.PrefetchInspect)

	type verifyResult struct {
		after resources.Inspection
		err   error
	}
	verified := make([]verifyResult, len(group))
	vSem := make(chan struct{}, 8)
	var vWG sync.WaitGroup
	for i, item := range group {
		i, item := i, item
		vWG.Add(1)
		go func() {
			defer vWG.Done()
			vSem <- struct{}{}
			defer func() { <-vSem }()
			after, err := resources.InspectPackage(verifyCtx, item.action.Resource, runner)
			verified[i] = verifyResult{after: after, err: err}
		}()
	}
	vWG.Wait()

	for i, item := range group {
		if verified[i].err != nil {
			errs = append(errs, verified[i].err.Error())
			continue
		}
		after := verified[i].after
		converged := after.Matches
		if item.action.Type == ActionRemove {
			converged = !after.Present
		}
		if converged || (item.action.Type != ActionRemove && after.Present && after.Conflict == "" && after.Migration == "") {
			if err := checkpoint(item.action, item.before, after); err != nil {
				errs = append(errs, err.Error())
			} else if onProgress != nil {
				label := "Partial"
				if converged {
					label = "Done"
				}
				onProgress(fmt.Sprintf("  %s: %s %s (state saved)", label, item.action.Type, item.action.ID))
			}
		}
		if !converged {
			errs = append(errs, packageConvergenceError(item.action, after))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("package batch failed; verified results were saved. %s", strings.Join(errs, "; "))
	}
	return nil
}

func packageConvergenceError(action Action, after resources.Inspection) string {
	expected := "no available upgrades"
	if action.Type == ActionRemove {
		expected = "absent"
	} else if action.Resource.LockedVersion != "" {
		expected = action.Resource.LockedVersion
	}
	installed := after.InstalledVersion
	if installed == "" {
		if after.Present {
			installed = "version unknown"
		} else {
			installed = "not present"
		}
	}
	suffix := ""
	if after.Conflict != "" {
		suffix = "; " + after.Conflict
	}
	return fmt.Sprintf("%s did not converge: expected %s; installed %s%s", action.ID, expected, installed, suffix)
}
