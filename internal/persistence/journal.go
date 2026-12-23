package persistence

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dovocode/workstation/internal/ir"
)

// PendingPath returns the private pending-action journal path beside state.json.
func PendingPath(cfg ir.ResolvedConfig) string {
	return filepath.Join(filepath.Dir(cfg.StateFile), "pending.json")
}

// JournalIntent saves intended ownership and original-file backups before mutation.
func JournalIntent(cfg ir.ResolvedConfig, entries []StateEntry) error {
	resMap := make(map[string]StateEntry, len(entries))
	for _, entry := range entries {
		resMap[entry.ID] = entry
	}
	return WriteState(PendingPath(cfg), WorkstationState{
		Version:   StateVersion,
		Machine:   cfg.Context.Machine,
		Resources: resMap,
	})
}

// ClearJournal removes the pending journal after its outcome has been checkpointed.
func ClearJournal(cfg ir.ResolvedConfig) error {
	err := os.Remove(PendingPath(cfg))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// RecoverJournal recovers verified creations from an interrupted run without adopting ambiguous targets.
func RecoverJournal(ctx context.Context, cfg ir.ResolvedConfig, inspect InspectFunc) error {
	pendingPath := PendingPath(cfg)
	pending, err := ReadState(pendingPath, cfg.Context.Machine)
	if err != nil {
		return err
	}
	if len(pending.Resources) == 0 {
		return nil
	}
	current, err := ReadState(cfg.StateFile, cfg.Context.Machine)
	if err != nil {
		return err
	}
	nextResources := make(map[string]StateEntry, len(current.Resources)+len(pending.Resources))
	for k, v := range current.Resources {
		nextResources[k] = v
	}

	for _, entry := range pending.Resources {
		insp, err := inspect(ctx, entry.Resource)
		if err != nil {
			return err
		}
		_, existed := current.Resources[entry.ID]
		if insp.Matches {
			updated := entry
			if insp.InstalledHash != "" {
				updated.InstalledHash = insp.InstalledHash
			}
			if insp.InstalledVersion != "" {
				updated.InstalledVersion = insp.InstalledVersion
			}
			nextResources[entry.ID] = updated
		} else if entry.Owned && !existed && insp.Present {
			return fmt.Errorf("interrupted creation of %s has ambiguous contents. Pending intent and backups are preserved in %s; inspect the target before retrying", entry.ID, pendingPath)
		} else if entry.OriginalFile != nil {
			if prev, ok := nextResources[entry.ID]; !ok || prev.OriginalFile == nil {
				nextResources[entry.ID] = entry
			}
		}
	}

	current.Resources = nextResources
	if err := WriteState(cfg.StateFile, current); err != nil {
		return err
	}
	return ClearJournal(cfg)
}
