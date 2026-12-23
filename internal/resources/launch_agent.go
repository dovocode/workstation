package resources

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/render"
)

func launchAgentPath(res ir.Resource) (string, error) {
	home := os.Getenv("HOME")
	if home == "" {
		return "", fmt.Errorf("HOME is required to manage LaunchAgents")
	}
	return filepath.Join(home, "Library", "LaunchAgents", res.Label+".plist"), nil
}

// InspectLaunchAgent compares the on-disk plist and optionally queries launchctl state.
func InspectLaunchAgent(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	path, err := launchAgentPath(res)
	if err != nil {
		return Inspection{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Inspection{Present: false, Matches: false}, nil
		}
		return Inspection{}, err
	}
	contentMatches := string(raw) == render.LaunchAgent(res)
	matches := contentMatches
	if matches && runner != nil {
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		out, err := runner.Run(ctx, "launchctl", []string{"print", domain + "/" + res.Label}, RunOptions{})
		if err != nil {
			return Inspection{}, err
		}
		keepAlive := res.KeepAlive != nil && *res.KeepAlive
		matches = out.ExitCode == 0 && (!keepAlive || strings.Contains(out.Stdout, "state = running"))
	}
	conflict := ""
	if !contentMatches {
		conflict = fmt.Sprintf("%s exists with different content", path)
	}
	return Inspection{Present: true, Matches: matches, Conflict: conflict}, nil
}

// InstallLaunchAgent writes a missing plist, bootstraps an unloaded agent, and kickstarts it.
func InstallLaunchAgent(ctx context.Context, res ir.Resource, runner Runner) error {
	insp, err := InspectLaunchAgent(ctx, res, nil)
	if err != nil {
		return err
	}
	if insp.Present && !insp.Matches {
		return fmt.Errorf("%s", insp.Conflict)
	}
	path, err := launchAgentPath(res)
	if err != nil {
		return err
	}
	if !insp.Present {
		if err := AtomicWrite(path, render.LaunchAgent(res), 0o644); err != nil {
			return err
		}
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	loaded, err := runner.Run(ctx, "launchctl", []string{"print", domain + "/" + res.Label}, RunOptions{})
	if err != nil {
		return err
	}
	if loaded.ExitCode != 0 {
		if _, err := RequireSuccess(ctx, runner, "launchctl", []string{"bootstrap", domain, path}, RunOptions{}); err != nil {
			return err
		}
	}
	target := domain + "/" + res.Label
	if _, err := RequireSuccess(ctx, runner, "launchctl", []string{"kickstart", target}, RunOptions{}); err != nil {
		return err
	}
	if res.KeepAlive != nil && *res.KeepAlive {
		return waitForLaunchdRunning(ctx, target, runner)
	}
	return nil
}

// RemoveLaunchAgent unloads and deletes an unchanged LaunchAgent plist.
func RemoveLaunchAgent(ctx context.Context, res ir.Resource, runner Runner) error {
	insp, err := InspectLaunchAgent(ctx, res, nil)
	if err != nil {
		return err
	}
	if !insp.Present {
		return nil
	}
	if !insp.Matches {
		return fmt.Errorf("refusing to remove changed LaunchAgent: %s", insp.Conflict)
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	loaded, err := runner.Run(ctx, "launchctl", []string{"print", domain + "/" + res.Label}, RunOptions{})
	if err != nil {
		return err
	}
	if loaded.ExitCode == 0 {
		if _, err := RequireSuccess(ctx, runner, "launchctl", []string{"bootout", domain + "/" + res.Label}, RunOptions{}); err != nil {
			return err
		}
	}
	path, err := launchAgentPath(res)
	if err != nil {
		return err
	}
	return os.Remove(path)
}
