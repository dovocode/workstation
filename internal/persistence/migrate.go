package persistence

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dovocode/workstation/internal/ir"
)

// MigrateStateOptions configures migrating ownership state and claims from a legacy
// TypeScript configuration (e.g. workstation.config.ts) to a new .ws configuration.
type MigrateStateOptions struct {
	FromStateFile string
	ToConfig      ir.ResolvedConfig
	Force         bool
}

// MigrateStateResult summarizes what was migrated.
type MigrateStateResult struct {
	FromStateFile     string
	ToStateFile       string
	ResourcesMigrated int
	ClaimsUpdated     int
	HistoryCopied     int
}

// MigrateState copies and upgrades v1/v2 state, history snapshots, and claims.json pointers
// from FromStateFile to ToConfig.StateFile under the machine mutation lock.
func MigrateState(ctx context.Context, opts MigrateStateOptions) (MigrateStateResult, error) {
	if opts.FromStateFile == "" {
		return MigrateStateResult{}, fmt.Errorf("source state file is required")
	}
	fromPath, err := filepath.Abs(opts.FromStateFile)
	if err != nil {
		return MigrateStateResult{}, err
	}
	toPath, err := filepath.Abs(opts.ToConfig.StateFile)
	if err != nil {
		return MigrateStateResult{}, err
	}

	var result MigrateStateResult
	err = WithRunLock(ctx, opts.ToConfig, func(ctx context.Context) error {
		if _, statErr := os.Stat(fromPath); statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("source state file does not exist: %s", fromPath)
			}
			return statErr
		}

		// Read and validate source state (auto-upgrades v1 fingerprints to v2).
		srcState, err := ReadState(fromPath, opts.ToConfig.Context.Machine)
		if err != nil {
			return err
		}

		if fromPath != toPath && !opts.Force {
			if _, statErr := os.Stat(toPath); statErr == nil {
				return fmt.Errorf("destination state file already exists: %s (pass --force to overwrite)", toPath)
			}
		}

		if err := WriteState(toPath, srcState); err != nil {
			return err
		}

		// Copy history snapshots (<ms>-<pid>/{state.json, desired.toml} and legacy flat .json files).
		historyCopied := 0
		srcHist := filepath.Join(filepath.Dir(fromPath), "history")
		dstHist := filepath.Join(filepath.Dir(toPath), "history")
		if fromPath != toPath {
			entries, readErr := os.ReadDir(srcHist)
			if readErr == nil && len(entries) > 0 {
				if err := os.MkdirAll(dstHist, 0o700); err != nil {
					return err
				}
				for _, e := range entries {
					if e.IsDir() {
						snapStatePath := filepath.Join(srcHist, e.Name(), "state.json")
						snapState, snapErr := ReadState(snapStatePath, opts.ToConfig.Context.Machine)
						if snapErr != nil {
							continue
						}
						targetSnapDir := filepath.Join(dstHist, e.Name())
						if err := WriteState(filepath.Join(targetSnapDir, "state.json"), snapState); err != nil {
							return err
						}
						// Rewrite desired.toml state_file pointer if present.
						desiredPath := filepath.Join(srcHist, e.Name(), "desired.toml")
						if manifestCfg, mErr := ReadManifest(desiredPath); mErr == nil {
							manifestCfg.StateFile = toPath
							if err := WriteManifest(filepath.Join(targetSnapDir, "desired.toml"), manifestCfg); err != nil {
								return err
							}
						}
						historyCopied++
						continue
					}
					if filepath.Ext(e.Name()) != ".json" {
						continue
					}
					snapState, snapErr := ReadState(filepath.Join(srcHist, e.Name()), opts.ToConfig.Context.Machine)
					if snapErr != nil {
						continue
					}
					if err := WriteState(filepath.Join(dstHist, e.Name()), snapState); err != nil {
						return err
					}
					historyCopied++
				}
			}
		}

		// Repoint claims.json entries from fromPath to toPath.
		claims, err := ReadClaims(opts.ToConfig.Context.Home)
		if err != nil {
			return err
		}
		updatedClaims := 0
		for id, owner := range claims {
			if owner == fromPath {
				claims[id] = toPath
				updatedClaims++
			}
		}
		if updatedClaims > 0 {
			data, err := marshalJSONPretty(claims)
			if err != nil {
				return err
			}
			if err := atomicWriteFile(ClaimsPath(opts.ToConfig.Context.Home), data, 0o600); err != nil {
				return err
			}
		}

		result = MigrateStateResult{
			FromStateFile:     fromPath,
			ToStateFile:       toPath,
			ResourcesMigrated: len(srcState.Resources),
			ClaimsUpdated:     updatedClaims,
			HistoryCopied:     historyCopied,
		}
		return nil
	})
	return result, err
}
