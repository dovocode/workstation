package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dovocode/workstation/internal/ir"
)

// ClaimsPath returns the per-user ownership claims registry path.
func ClaimsPath(home string) string {
	return filepath.Join(home, ".local", "state", "workstation", "claims.json")
}

// ReadClaims reads the ownership registry, returning an empty map if missing.
func ReadClaims(home string) (map[string]string, error) {
	path := ClaimsPath(home)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	var claims map[string]string
	if err := json.Unmarshal(raw, &claims); err != nil || claims == nil {
		return nil, fmt.Errorf("invalid ownership registry: %s", path)
	}
	return claims, nil
}

// ClaimResources prevents two configurations from asserting ownership of the same resource.
// Must be called under the machine mutation lock.
func ClaimResources(cfg ir.ResolvedConfig) error {
	path := ClaimsPath(cfg.Context.Home)
	_, statErr := os.Stat(path)
	fileMissing := errors.Is(statErr, os.ErrNotExist)

	claims, err := ReadClaims(cfg.Context.Home)
	if err != nil {
		return err
	}
	changed := fileMissing
	for _, res := range cfg.Resources {
		id := ir.ResourceID(res)
		if owner, exists := claims[id]; exists && owner != cfg.StateFile {
			return fmt.Errorf("%s is already registered to %s; migrate ownership explicitly", id, owner)
		} else if !exists {
			claims[id] = cfg.StateFile
			changed = true
		}
	}
	if !changed {
		return nil
	}
	data, err := marshalJSONPretty(claims)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o600)
}

// ReleaseUnusedClaims releases only claims belonging to cfg.StateFile that are not in retainedIDs.
func ReleaseUnusedClaims(cfg ir.ResolvedConfig, retainedIDs map[string]bool) error {
	claims, err := ReadClaims(cfg.Context.Home)
	if err != nil {
		return err
	}
	changed := false
	next := make(map[string]string, len(claims))
	for id, owner := range claims {
		if owner != cfg.StateFile || retainedIDs[id] {
			next[id] = owner
		} else {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	data, err := marshalJSONPretty(next)
	if err != nil {
		return err
	}
	return atomicWriteFile(ClaimsPath(cfg.Context.Home), data, 0o600)
}
