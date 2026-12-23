package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/dovocode/workstation/internal/ir"
)

// ReadInstalledBrewVersion reads the installed formula or cask version from Homebrew JSON metadata.
func ReadInstalledBrewVersion(ctx context.Context, res ir.Resource, runner Runner) (string, error) {
	item, err := readBrewItem(ctx, res, runner)
	if err != nil {
		return "", err
	}
	installed, ok := item["installed"]
	if !ok || installed == nil {
		return "", nil
	}
	if s, ok := installed.(string); ok {
		return s, nil
	}
	arr, ok := installed.([]any)
	if !ok {
		return "", nil
	}
	var versions []string
	for _, entry := range arr {
		switch v := entry.(type) {
		case string:
			versions = append(versions, v)
		case map[string]any:
			if ver, ok := v["version"].(string); ok {
				versions = append(versions, ver)
			}
		}
	}
	if res.Manager == ir.ManagerBrew {
		if linkedKeg, ok := item["linked_keg"].(string); ok && linkedKeg != "" {
			for _, v := range versions {
				if v == linkedKeg {
					return v, nil
				}
			}
			return "", nil
		}
	}
	if res.LockedVersion != "" {
		for _, v := range versions {
			if v == res.LockedVersion {
				return v, nil
			}
		}
	}
	if len(versions) > 0 {
		return versions[0], nil
	}
	return "", nil
}

// ReadAvailableBrewVersion reads the current Homebrew version, including a formula's packaging revision.
func ReadAvailableBrewVersion(ctx context.Context, res ir.Resource, runner Runner) (string, error) {
	item, err := readBrewItem(ctx, res, runner)
	if err != nil {
		return "", err
	}
	var baseVersion string
	if res.Manager == ir.ManagerBrewCask {
		baseVersion, _ = item["version"].(string)
	} else if versionsMap, ok := item["versions"].(map[string]any); ok {
		baseVersion, _ = versionsMap["stable"].(string)
	}
	if baseVersion == "" {
		return "", fmt.Errorf("homebrew did not report an available version for %s", res.Name)
	}
	if res.Manager == ir.ManagerBrew {
		if revFloat, ok := item["revision"].(float64); ok && revFloat > 0 && revFloat == math.Trunc(revFloat) {
			return fmt.Sprintf("%s_%d", baseVersion, int(revFloat)), nil
		}
	}
	return baseVersion, nil
}

func readBrewItem(ctx context.Context, res ir.Resource, runner Runner) (map[string]any, error) {
	if qc := QueryCacheFromContext(ctx); qc != nil {
		if item, ok := qc.BrewInfoItem(res.Manager, res.Name); ok {
			return item, nil
		}
	}
	doc, err := readBrewInfo(ctx, res, runner)
	if err != nil {
		return nil, err
	}
	return brewItem(doc, res)
}

func readBrewInfo(ctx context.Context, res ir.Resource, runner Runner) (map[string]any, error) {
	flag := "--formula"
	if res.Manager == ir.ManagerBrewCask {
		flag = "--cask"
	}
	out, err := RequireSuccess(ctx, runner, "brew", []string{"info", "--json=v2", flag, res.Name}, RunOptions{})
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out.Stdout), &doc); err != nil || doc == nil {
		return nil, fmt.Errorf("homebrew returned invalid JSON for %s: %w", res.Name, err)
	}
	return doc, nil
}

func brewItem(doc map[string]any, res ir.Resource) (map[string]any, error) {
	key := "formulae"
	if res.Manager == ir.ManagerBrewCask {
		key = "casks"
	}
	arr, ok := doc[key].([]any)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("homebrew did not report information for %s", res.Name)
	}
	item, ok := arr[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("homebrew did not report information for %s", res.Name)
	}
	return item, nil
}
