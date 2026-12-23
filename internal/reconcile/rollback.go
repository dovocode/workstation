package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/resources"
)

var historyIDRe = regexp.MustCompile(`^\d+-\d+$`)

// ListHistory lists recovery snapshot identifiers (newest first) within cfg's state namespace.
func ListHistory(cfg ir.ResolvedConfig) ([]string, error) {
	histDir := filepath.Join(filepath.Dir(cfg.StateFile), "history")
	entries, err := os.ReadDir(histDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && historyIDRe.MatchString(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	return ids, nil
}

// Rollback previews or applies conservative rollback of previously managed generated-file
// and exactly pinned mise package updates.
func Rollback(
	ctx context.Context,
	cfg ir.ResolvedConfig,
	snapshot string,
	runner resources.Runner,
	apply bool,
) ([]Action, error) {
	if !historyIDRe.MatchString(snapshot) {
		return nil, fmt.Errorf("invalid history identifier")
	}
	root := filepath.Join(filepath.Dir(cfg.StateFile), "history", snapshot)
	manifest, err := persistence.ReadManifest(filepath.Join(root, "desired.toml"))
	if err != nil {
		return nil, err
	}
	absManifestState, _ := filepath.Abs(manifest.StateFile)
	absCfgState, _ := filepath.Abs(cfg.StateFile)
	if absManifestState != absCfgState || manifest.Context.Machine != cfg.Context.Machine {
		return nil, fmt.Errorf("snapshot belongs to another configuration or machine")
	}

	previous, err := persistence.ReadState(filepath.Join(root, "state.json"), cfg.Context.Machine)
	if err != nil {
		return nil, err
	}
	current, err := persistence.ReadState(cfg.StateFile, cfg.Context.Machine)
	if err != nil {
		return nil, err
	}

	allIDs := map[string]bool{}
	for id := range previous.Resources {
		allIDs[id] = true
	}
	for id := range current.Resources {
		allIDs[id] = true
	}
	sortedIDs := make([]string, 0, len(allIDs))
	for id := range allIDs {
		sortedIDs = append(sortedIDs, id)
	}
	slices.Sort(sortedIDs)

	changed := map[string]bool{}
	for _, id := range sortedIDs {
		before, hasBefore := previous.Resources[id]
		after, hasAfter := current.Resources[id]
		if hasBefore && hasAfter && before.Fingerprint == after.Fingerprint {
			continue
		}
		changed[id] = true
		var bPtr, aPtr *persistence.StateEntry
		if hasBefore {
			b := before
			bPtr = &b
		}
		if hasAfter {
			a := after
			aPtr = &a
		}
		if err := validateResourceRollback(ctx, id, bPtr, aPtr, runner); err != nil {
			return nil, err
		}
	}

	prevKeys := make([]string, 0, len(previous.Resources))
	for id := range previous.Resources {
		prevKeys = append(prevKeys, id)
	}
	slices.Sort(prevKeys)
	targetResources := make([]ir.Resource, 0, len(prevKeys))
	for _, id := range prevKeys {
		targetResources = append(targetResources, previous.Resources[id].Resource)
	}
	targetCfg := cfg
	targetCfg.Resources = targetResources

	currentBytes, _ := json.Marshal(current)
	validate := func(actions []Action) error {
		latest, err := persistence.ReadState(cfg.StateFile, cfg.Context.Machine)
		if err != nil {
			return err
		}
		latestBytes, _ := json.Marshal(latest)
		if string(latestBytes) != string(currentBytes) {
			return fmt.Errorf("state changed during rollback planning; retry")
		}
		for _, act := range actions {
			isMise := act.Resource.Kind == ir.KindPackage && act.Resource.Manager == ir.ManagerMise
			if !changed[act.ID] || act.Type != ActionUpdate || (act.Resource.Kind != ir.KindGeneratedFile && !isMise) {
				return fmt.Errorf("rollback would affect unrelated or unsupported resource: %s", act.ID)
			}
			curEntry, ok := current.Resources[act.ID]
			if !ok {
				return fmt.Errorf("resource changed during rollback planning: %s", act.ID)
			}
			insp, err := resources.InspectResource(ctx, curEntry.Resource, runner)
			if err != nil {
				return err
			}
			if !insp.Matches {
				return fmt.Errorf("resource changed during rollback planning: %s", act.ID)
			}
		}
		return nil
	}

	if apply {
		return ApplyPlan(ctx, targetCfg, runner, nil, nil, ApplyOptions{NoRemove: true, Validate: validate})
	}
	actions, err := CreatePlan(ctx, targetCfg, runner, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := validate(actions); err != nil {
		return nil, err
	}
	return actions, nil
}

func validateResourceRollback(ctx context.Context, id string, before, after *persistence.StateEntry, runner resources.Runner) error {
	if before != nil && after != nil && isMisePackage(before.Resource) && isMisePackage(after.Resource) {
		return validateMiseRollback(ctx, id, before.Resource, after.Resource, runner)
	}
	if before == nil || after == nil || before.Resource.Kind != ir.KindGeneratedFile || after.Resource.Kind != ir.KindGeneratedFile {
		return fmt.Errorf("rollback supports existing generated-file and exactly pinned mise updates; cannot roll back %s", id)
	}
	if before.Resource.IfExists != after.Resource.IfExists {
		return fmt.Errorf("cannot roll back a file policy change: %s", id)
	}
	if after.Resource.IfExists == ir.IfExistsInject {
		bJSON, _ := json.Marshal(before.Resource.Value)
		aJSON, _ := json.Marshal(after.Resource.Value)
		if string(bJSON) != string(aJSON) {
			return fmt.Errorf("injection rollback requires section-aware recovery, not yet supported: %s", id)
		}
	}
	insp, err := resources.InspectGeneratedFile(context.Background(), after.Resource)
	if err != nil {
		return err
	}
	if !insp.Matches {
		return fmt.Errorf("refusing to overwrite externally edited file: %s", id)
	}
	return nil
}

func validateMiseRollback(ctx context.Context, id string, before, after ir.Resource, runner resources.Runner) error {
	if before.LockedVersion == "" || after.LockedVersion == "" {
		return fmt.Errorf("package rollback requires exact recorded pins: %s", id)
	}
	afterInsp, err := resources.InspectResource(ctx, after, runner)
	if err != nil {
		return err
	}
	if !afterInsp.Matches {
		return fmt.Errorf("package changed outside Workstation: %s", id)
	}
	beforeInsp, err := resources.InspectResource(ctx, before, runner)
	if err != nil {
		return err
	}
	if !beforeInsp.Matches {
		probe := before
		probe.Version = before.LockedVersion
		available, err := resources.ResolvePackageVersion(ctx, probe, runner)
		if err != nil {
			return err
		}
		if available != before.LockedVersion {
			return fmt.Errorf("prior package pin is unavailable: %s@%s", id, before.LockedVersion)
		}
	}
	return nil
}

func isMisePackage(res ir.Resource) bool {
	return res.Kind == ir.KindPackage && res.Manager == ir.ManagerMise
}

// Keep strings import used if needed.
var _ = strings.TrimSpace
