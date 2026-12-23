package resources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

// InspectCustomTool inspects the executable target and hashes its bytes for drift detection.
func InspectCustomTool(res ir.Resource) (Inspection, error) {
	info, err := os.Lstat(res.Target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Inspection{Present: false, Matches: false}, nil
		}
		return Inspection{}, err
	}
	if !info.Mode().IsRegular() {
		return Inspection{Present: true, Matches: false, Conflict: fmt.Sprintf("%s is not a regular file", res.Target)}, nil
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return Inspection{}, err
	}
	sum := sha256.Sum256(raw)
	return Inspection{
		Present:       true,
		Matches:       info.Mode().Perm()&0o111 != 0,
		InstalledHash: hex.EncodeToString(sum[:]),
	}, nil
}

// InstallCustomTool builds into a temporary output, marks it executable (0o755), and atomically renames it.
func InstallCustomTool(ctx context.Context, res ir.Resource, runner Runner) error {
	if res.Build == nil {
		return fmt.Errorf("custom tool %s missing build command", res.Name)
	}
	if err := os.MkdirAll(filepath.Dir(res.Target), 0o755); err != nil {
		return err
	}
	output := fmt.Sprintf("%s.%d.workstation.tmp", res.Target, os.Getpid())
	if err := os.Remove(output); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer func() { _ = os.Remove(output) }()

	replace := func(s string) string {
		s = strings.ReplaceAll(s, "{source}", res.Source)
		s = strings.ReplaceAll(s, "{output}", output)
		s = strings.ReplaceAll(s, "{target}", res.Target)
		return s
	}

	args := make([]string, len(res.Build.Args))
	for i, a := range res.Build.Args {
		args[i] = replace(a)
	}
	opts := RunOptions{StreamOutput: true}
	if res.Build.Cwd != "" {
		opts.Cwd = replace(res.Build.Cwd)
	}
	if len(res.Build.Environment) > 0 {
		env := make(map[string]string, len(res.Build.Environment))
		for k, v := range res.Build.Environment {
			env[k] = replace(v)
		}
		opts.Environment = env
	}

	if _, err := RequireSuccess(ctx, runner, res.Build.Command, args, opts); err != nil {
		return err
	}
	info, err := os.Lstat(output)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("custom tool build did not create {output}: %s", res.Name)
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("custom tool output is not a regular file: %s", output)
	}
	if err := os.Chmod(output, 0o755); err != nil {
		return err
	}
	return os.Rename(output, res.Target)
}

// RemoveCustomTool unlinks an executable only when its bytes still match the recorded installedHash.
func RemoveCustomTool(res ir.Resource, installedHash string) error {
	insp, err := InspectCustomTool(res)
	if err != nil {
		return err
	}
	if !insp.Present {
		return nil
	}
	if installedHash == "" || insp.InstalledHash != installedHash {
		return fmt.Errorf("refusing to remove changed custom tool: %s", res.Target)
	}
	return os.Remove(res.Target)
}
