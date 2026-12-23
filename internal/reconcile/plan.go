package reconcile

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/resources"
)

// CreatePlan compares declarations, stored ownership, and live inspections to produce ordered actions.
func CreatePlan(
	ctx context.Context,
	cfg ir.ResolvedConfig,
	runner resources.Runner,
	onProgress func(string),
	onlyIDs map[string]bool,
) ([]Action, error) {
	actions, _, _, err := createPlanWithInspections(ctx, cfg, runner, onProgress, onlyIDs)
	return actions, err
}

func createPlanWithInspections(
	ctx context.Context,
	cfg ir.ResolvedConfig,
	runner resources.Runner,
	onProgress func(string),
	onlyIDs map[string]bool,
) ([]Action, map[string]resources.Inspection, context.Context, error) {
	state, err := persistence.ReadState(cfg.StateFile, cfg.Context.Machine)
	if err != nil {
		return nil, nil, ctx, err
	}

	desired := map[string]ir.Resource{}
	var desiredOrder []string
	for _, res := range cfg.Resources {
		id := ir.ResourceID(res)
		if onlyIDs != nil && !onlyIDs[id] {
			continue
		}
		if _, dup := desired[id]; dup {
			return nil, nil, ctx, fmt.Errorf("duplicate resource declaration: %s", id)
		}
		if prev, ok := state.Resources[id]; ok {
			res = resources.MatchRecordedCustomToolHash(res, prev.Resource, prev.Fingerprint)
		}
		desired[id] = res
		desiredOrder = append(desiredOrder, id)
	}

	planCtx := resources.WithQueryCache(ctx)
	prefetchList := make([]ir.Resource, 0, len(desiredOrder)+len(state.Resources))
	for _, id := range desiredOrder {
		prefetchList = append(prefetchList, desired[id])
	}
	if onlyIDs == nil {
		for id, prev := range state.Resources {
			if _, exists := desired[id]; !exists && prev.Resource.Kind != ir.KindProvision && (prev.Owned || prev.OriginalFile != nil) {
				prefetchList = append(prefetchList, prev.Resource)
			}
		}
	}
	resources.PrefetchPackages(planCtx, prefetchList, runner, resources.PrefetchInspect)

	inspections, err := inspectDesired(planCtx, cfg, desired, desiredOrder, state, runner, onProgress)
	if err != nil {
		return nil, nil, planCtx, err
	}

	var actions []Action
	for _, id := range desiredOrder {
		res := desired[id]
		if onProgress != nil {
			onProgress("  Inspect: " + id)
		}
		var prev *persistence.StateEntry
		if entry, ok := state.Resources[id]; ok {
			e := entry
			prev = &e
		}
		action, ok, err := planDesired(id, res, prev, inspections[id])
		if err != nil {
			return nil, nil, planCtx, err
		}
		if ok {
			actions = append(actions, action)
		}
	}

	if err := addDependentActions(&actions, desired, desiredOrder, state, cfg.Resources); err != nil {
		return nil, nil, planCtx, err
	}

	if onlyIDs == nil {
		var prevIDs []string
		for id := range state.Resources {
			if _, exists := desired[id]; !exists {
				prevIDs = append(prevIDs, id)
			}
		}
		slices.Sort(prevIDs)
		if len(prevIDs) > 0 {
			removedActs := make([]Action, len(prevIDs))
			var remMu sync.Mutex
			var remErr error
			remSem := make(chan struct{}, 8)
			var remWG sync.WaitGroup
			for i, id := range prevIDs {
				i, id := i, id
				prev := state.Resources[id]
				remWG.Add(1)
				go func() {
					defer remWG.Done()
					remSem <- struct{}{}
					defer func() { <-remSem }()
					remMu.Lock()
					if remErr != nil {
						remMu.Unlock()
						return
					}
					remMu.Unlock()
					act, err := planRemoval(planCtx, id, prev, runner)
					remMu.Lock()
					defer remMu.Unlock()
					if err != nil {
						if remErr == nil {
							remErr = err
						}
						return
					}
					removedActs[i] = act
				}()
			}
			remWG.Wait()
			if remErr != nil {
				return nil, nil, planCtx, remErr
			}
			for i, id := range prevIDs {
				if onProgress != nil {
					onProgress("  Inspect removed declaration: " + id)
				}
				actions = append(actions, removedActs[i])
			}
		}
	}

	slices.SortStableFunc(actions, func(a, b Action) int {
		if oa, ob := actionOrder(a), actionOrder(b); oa != ob {
			return oa - ob
		}
		return strings.Compare(a.ID, b.ID)
	})

	ordered, err := OrderDependencies(actions, cfg.Resources)
	if err != nil {
		return nil, nil, planCtx, err
	}
	return ordered, inspections, planCtx, nil
}

func actionOrder(a Action) int {
	removing := a.Type == ActionRemove || a.Type == ActionForget
	if removing {
		if a.Resource.Kind == ir.KindLaunchAgent || a.Resource.Kind == ir.KindSystemdService {
			return 0
		}
		if a.Resource.Kind == ir.KindSymlink || a.Resource.Kind == ir.KindGeneratedFile {
			return 1
		}
		return 2
	}
	switch a.Resource.Kind {
	case ir.KindPackage, ir.KindEditorExtension:
		return 3
	case ir.KindDownload, ir.KindGitRepo, ir.KindCustomTool:
		return 4
	case ir.KindSymlink, ir.KindGeneratedFile:
		return 5
	default:
		return 6
	}
}

func planDesired(id string, res ir.Resource, prev *persistence.StateEntry, insp resources.Inspection) (Action, bool, error) {
	if res.Kind == ir.KindCustomTool && insp.Present && prev != nil && prev.InstalledHash != "" && insp.InstalledHash != prev.InstalledHash {
		return Action{}, false, fmt.Errorf("managed custom tool %s was changed outside Workstation", id)
	}
	if res.Kind == ir.KindSymlink && !insp.Matches {
		if _, err := os.Lstat(res.Source); err != nil {
			return Action{}, false, fmt.Errorf("symlink source check failed for %s: %w", id, err)
		}
	}
	if prev == nil {
		act, err := planUntracked(id, res, insp)
		return act, err == nil, err
	}
	if res.Kind == ir.KindPackage && res.Ownership == ir.OwnershipOwn && !prev.Owned && insp.Matches {
		return Action{Type: ActionAdopt, ID: id, Resource: res, Previous: prev, Reason: "take package ownership"}, true, nil
	}
	fp, err := ir.Fingerprint(res)
	if err != nil {
		return Action{}, false, err
	}
	if prev.Fingerprint != fp {
		act, err := planChanged(id, res, prev, insp)
		return act, err == nil, err
	}
	if insp.Matches {
		return Action{}, false, nil
	}
	if insp.Conflict != "" && !canRepairManagedFile(res, *prev) {
		return Action{}, false, fmt.Errorf("managed resource %s drifted: %s", id, insp.Conflict)
	}
	typ := ActionCreate
	if insp.Present {
		typ = ActionUpdate
	}
	return Action{Type: typ, ID: id, Resource: res, Previous: prev, Reason: driftReason(insp, res)}, true, nil
}

func planUntracked(id string, res ir.Resource, insp resources.Inspection) (Action, error) {
	if insp.Matches {
		reason := "already present"
		if res.Kind == ir.KindPackage && res.Ownership == ir.OwnershipOwn {
			reason = "take package ownership"
		}
		return Action{Type: ActionAdopt, ID: id, Resource: res, Reason: reason}, nil
	}
	if insp.Conflict != "" {
		return Action{}, fmt.Errorf("cannot manage %s: %s", id, insp.Conflict)
	}
	if insp.Present {
		return Action{Type: ActionUpdate, ID: id, Resource: res, Reason: driftReason(insp, res)}, nil
	}
	return Action{Type: ActionCreate, ID: id, Resource: res, Reason: "not present"}, nil
}

func planChanged(id string, res ir.Resource, prev *persistence.StateEntry, insp resources.Inspection) (Action, error) {
	if prev.OriginalFile != nil && prev.Resource.Kind != res.Kind {
		return Action{}, fmt.Errorf("cannot change the resource kind for %s while it holds an original-file backup; remove it first to restore the original", id)
	}
	if !insp.Matches && !prev.Owned && insp.Present && !canUpdateAdoptedInPlace(res) && !(res.Kind == ir.KindPackage && res.Ownership == ir.OwnershipOwn) {
		return Action{}, fmt.Errorf("cannot update adopted resource %s; remove or take ownership manually", id)
	}
	return Action{Type: ActionUpdate, ID: id, Resource: res, Previous: prev, Reason: "configuration changed"}, nil
}

func planRemoval(ctx context.Context, id string, prev persistence.StateEntry, runner resources.Runner) (Action, error) {
	p := prev
	if prev.Resource.Kind == ir.KindProvision {
		return Action{Type: ActionForget, ID: id, Resource: prev.Resource, Previous: &p, Reason: "setup retained after declaration removal"}, nil
	}
	if !prev.Owned && prev.OriginalFile == nil {
		return Action{Type: ActionForget, ID: id, Resource: prev.Resource, Previous: &p, Reason: "adopted resource removed from configuration"}, nil
	}
	insp, err := resources.InspectResource(ctx, prev.Resource, runner)
	if err != nil {
		return Action{}, err
	}
	if prev.OriginalFile != nil {
		return Action{Type: ActionRemove, ID: id, Resource: prev.Resource, Previous: &p, Reason: "removed from configuration; restore original file"}, nil
	}
	if !insp.Present {
		return Action{Type: ActionForget, ID: id, Resource: prev.Resource, Previous: &p, Reason: "owned resource is already absent"}, nil
	}
	if changedBeforeRemoval(prev, insp) {
		return Action{}, fmt.Errorf("refusing to remove changed resource %s", id)
	}
	return Action{Type: ActionRemove, ID: id, Resource: prev.Resource, Previous: &p, Reason: "removed from configuration"}, nil
}

func changedBeforeRemoval(prev persistence.StateEntry, insp resources.Inspection) bool {
	if insp.Conflict != "" {
		return true
	}
	if prev.Resource.Kind == ir.KindGeneratedFile || prev.Resource.Kind == ir.KindSymlink {
		return !insp.Matches
	}
	return prev.Resource.Kind == ir.KindCustomTool && insp.InstalledHash != prev.InstalledHash
}

func driftReason(insp resources.Inspection, res ir.Resource) string {
	if insp.Migration != "" {
		return "migrate from mise to Homebrew"
	}
	if insp.Present && res.Kind == ir.KindSymlink {
		return "symlink points to a different source"
	}
	if insp.Present {
		return "upgrade available"
	}
	return "managed resource is missing"
}

func canUpdateAdoptedInPlace(res ir.Resource) bool {
	if res.Kind == ir.KindPackage {
		switch res.Manager {
		case ir.ManagerApt, ir.ManagerBrewCask, ir.ManagerFlatpak, ir.ManagerMas, ir.ManagerPacman:
			return true
		}
		return false
	}
	if res.Kind == ir.KindGeneratedFile {
		switch res.IfExists {
		case ir.IfExistsOverwrite, ir.IfExistsInject, ir.IfExistsMerge:
			return true
		}
		return false
	}
	return res.Kind == ir.KindProvision || res.Kind == ir.KindCustomTool || res.Kind == ir.KindSymlink || res.Kind == ir.KindExtension || res.Kind == ir.KindDownload || res.Kind == ir.KindGitRepo || res.Kind == ir.KindEditorExtension
}

func canRepairManagedFile(res ir.Resource, prev persistence.StateEntry) bool {
	return res.Kind == ir.KindGeneratedFile && (prev.Owned || (prev.OriginalFile != nil && res.IfExists == ir.IfExistsOverwrite))
}

// OrderDependencies validates dependency edges for missing targets and cycles, then orders actions
// so prerequisites run first (and reverse order for removals).
func OrderDependencies(actions []Action, allResources []ir.Resource) ([]Action, error) {
	known := make(map[string]ir.Resource, len(allResources))
	var knownOrder []string
	for _, r := range allResources {
		id := ir.ResourceID(r)
		known[id] = r
		knownOrder = append(knownOrder, id)
	}

	visiting := map[string]bool{}
	visited := map[string]bool{}
	var validate func(id string) error
	validate = func(id string) error {
		if visiting[id] {
			return fmt.Errorf("resource dependency cycle: %s", id)
		}
		if visited[id] {
			return nil
		}
		res, ok := known[id]
		if !ok {
			return fmt.Errorf("unknown resource dependency: %s", id)
		}
		visiting[id] = true
		for _, dep := range res.DependsOn {
			if err := validate(dep); err != nil {
				return err
			}
		}
		delete(visiting, id)
		visited[id] = true
		return nil
	}
	for _, id := range knownOrder {
		if err := validate(id); err != nil {
			return nil, err
		}
	}

	pending := make(map[string]Action, len(actions))
	// Precompute reverse dependency index for O(V+E) removal ordering instead of O(N^2) scans.
	removalDependents := make(map[string][]string)
	for _, a := range actions {
		pending[a.ID] = a
		if a.Type == ActionRemove || a.Type == ActionForget {
			for _, dep := range a.Resource.DependsOn {
				removalDependents[dep] = append(removalDependents[dep], a.ID)
			}
		}
	}
	result := make([]Action, 0, len(actions))

	var emit func(a Action)
	emit = func(a Action) {
		if _, ok := pending[a.ID]; !ok {
			return
		}
		delete(pending, a.ID)
		if a.Type == ActionRemove || a.Type == ActionForget {
			for _, depID := range removalDependents[a.ID] {
				if cur, stillPending := pending[depID]; stillPending {
					emit(cur)
				}
			}
		}
		for _, dep := range a.Resource.DependsOn {
			if next, ok := pending[dep]; ok && next.Type != ActionRemove && next.Type != ActionForget {
				emit(next)
			}
		}
		result = append(result, a)
	}
	for _, a := range actions {
		emit(a)
	}
	return result, nil
}

func inspectDesired(
	ctx context.Context,
	cfg ir.ResolvedConfig,
	desired map[string]ir.Resource,
	desiredOrder []string,
	state persistence.WorkstationState,
	runner resources.Runner,
	onProgress func(string),
) (map[string]resources.Inspection, error) {
	checks := map[string]bool{}
	var immediate []string
	for _, id := range desiredOrder {
		res := desired[id]
		if res.Kind == ir.KindProvision && res.Operation != nil && res.Operation.Type == "check" && len(res.DependsOn) > 0 {
			checks[id] = true
		} else {
			immediate = append(immediate, id)
		}
	}

	inspections := make(map[string]resources.Inspection, len(desired))
	var mu sync.Mutex
	var firstErr error
	inspected := 0
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup

	for _, id := range immediate {
		id := id
		res := desired[id]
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

			insp, err := resources.InspectResource(ctx, res, runner)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			inspections[id] = insp
			inspected++
			if onProgress != nil && (inspected%10 == 0 || inspected == len(desiredOrder)) {
				onProgress(fmt.Sprintf("Checked %d/%d resources", inspected, len(desiredOrder)))
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if len(checks) == 0 {
		return inspections, nil
	}

	seedActions := make([]Action, 0, len(desiredOrder))
	for _, id := range desiredOrder {
		seedActions = append(seedActions, Action{Type: ActionAdopt, ID: id, Resource: desired[id], Reason: "inspection ordering"})
	}
	ordered, err := OrderDependencies(seedActions, cfg.Resources)
	if err != nil {
		return nil, err
	}
	for _, item := range ordered {
		if !checks[item.ID] {
			continue
		}
		waiting := false
		for _, dep := range item.Resource.DependsOn {
			if !inspections[dep].Matches {
				waiting = true
				break
			}
			if desiredDep, ok := desired[dep]; ok {
				fp, fpErr := ir.Fingerprint(desiredDep)
				if fpErr == nil {
					if prevDep, hasPrev := state.Resources[dep]; !hasPrev || prevDep.Fingerprint != fp {
						waiting = true
						break
					}
				}
			}
		}
		if waiting {
			inspections[item.ID] = resources.Inspection{Present: true, Matches: false}
		} else {
			insp, err := resources.InspectResource(ctx, item.Resource, runner)
			if err != nil {
				return nil, err
			}
			inspections[item.ID] = insp
		}
	}
	return inspections, nil
}

func addDependentActions(
	actions *[]Action,
	desired map[string]ir.Resource,
	desiredOrder []string,
	state persistence.WorkstationState,
	allResources []ir.Resource,
) error {
	changed := map[string]bool{}
	for _, a := range *actions {
		if a.Type != ActionAdopt {
			changed[a.ID] = true
		}
	}
	seed := make([]Action, 0, len(desiredOrder))
	for _, id := range desiredOrder {
		seed = append(seed, Action{Type: ActionAdopt, ID: id, Resource: desired[id], Reason: "dependency ordering"})
	}
	ordered, err := OrderDependencies(seed, allResources)
	if err != nil {
		return err
	}
	for _, item := range ordered {
		if !isReactiveResource(item.Resource) {
			continue
		}
		depChanged := false
		for _, dep := range item.Resource.DependsOn {
			if changed[dep] {
				depChanged = true
				break
			}
		}
		if !depChanged {
			continue
		}
		existingIdx := -1
		for i, a := range *actions {
			if a.ID == item.ID {
				existingIdx = i
				break
			}
		}
		if existingIdx >= 0 && (*actions)[existingIdx].Type == ActionCreate {
			continue
		}
		var prev *persistence.StateEntry
		if entry, ok := state.Resources[item.ID]; ok {
			e := entry
			prev = &e
		}
		act := Action{
			Type:     ActionUpdate,
			ID:       item.ID,
			Resource: item.Resource,
			Previous: prev,
			Reason:   "service dependency changed",
		}
		if existingIdx >= 0 {
			(*actions)[existingIdx] = act
		} else {
			*actions = append(*actions, act)
		}
		changed[item.ID] = true
	}
	return nil
}

func isReactiveResource(res ir.Resource) bool {
	if res.Kind == ir.KindLaunchAgent || res.Kind == ir.KindSystemdService {
		return true
	}
	return res.Kind == ir.KindProvision && res.Operation != nil && (res.Operation.Type == "check" || res.Operation.Type == "service")
}
