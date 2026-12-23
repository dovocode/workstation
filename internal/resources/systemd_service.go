package resources

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/render"
)

func systemdServicePath(res ir.Resource) (string, error) {
	if res.Scope == ir.SystemdSystem {
		return filepath.Join("/etc/systemd/system", res.Name), nil
	}
	home := os.Getenv("HOME")
	if home == "" {
		return "", fmt.Errorf("HOME is required to manage user systemd services")
	}
	return filepath.Join(home, ".config", "systemd", "user", res.Name), nil
}

// InspectSystemdService compares the on-disk unit with the rendered declaration and queries systemctl.
func InspectSystemdService(ctx context.Context, res ir.Resource, runner Runner) (Inspection, error) {
	path, err := systemdServicePath(res)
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
	expected, err := render.SystemdService(res)
	if err != nil {
		return Inspection{}, err
	}
	contentMatches := string(raw) == expected
	matches := contentMatches
	if matches && runner != nil {
		scopeArgs := []string{}
		runOpts := RunOptions{}
		if res.Scope == ir.SystemdUser {
			scopeArgs = []string{"--user"}
			runOpts = SystemdUserRunOptions()
		}
		active, err := runner.Run(ctx, "systemctl", append(append([]string(nil), scopeArgs...), "is-active", "--quiet", res.Name), runOpts)
		if err != nil {
			return Inspection{}, err
		}
		enabled, err := runner.Run(ctx, "systemctl", append(append([]string(nil), scopeArgs...), "is-enabled", res.Name), runOpts)
		if err != nil {
			return Inspection{}, err
		}
		if !intIn(active.ExitCode, 0, 3, 4) || !intIn(enabled.ExitCode, 0, 1, 3, 4) {
			return Inspection{}, fmt.Errorf("cannot inspect systemd service %s", res.Name)
		}
		matches = active.ExitCode == 0 && enabled.ExitCode == 0
	}
	conflict := ""
	if !contentMatches {
		conflict = fmt.Sprintf("%s exists with different content", path)
	}
	return Inspection{Present: true, Matches: matches, Conflict: conflict}, nil
}

// InstallSystemdService writes a missing unit, reloads systemd, and enables/starts the service.
func InstallSystemdService(ctx context.Context, res ir.Resource, runner Runner) error {
	insp, err := InspectSystemdService(ctx, res, nil)
	if err != nil {
		return err
	}
	if insp.Present && !insp.Matches {
		return fmt.Errorf("%s", insp.Conflict)
	}
	if !insp.Present {
		if err := writeSystemdService(ctx, res, runner); err != nil {
			return err
		}
	}
	if err := runSystemctl(ctx, res, runner, []string{"daemon-reload"}); err != nil {
		return err
	}
	return runSystemctl(ctx, res, runner, []string{"enable", "--now", res.Name})
}

// RemoveSystemdService disables, stops, and deletes an unchanged systemd unit.
func RemoveSystemdService(ctx context.Context, res ir.Resource, runner Runner) error {
	insp, err := InspectSystemdService(ctx, res, nil)
	if err != nil {
		return err
	}
	if !insp.Present {
		return nil
	}
	if !insp.Matches {
		return fmt.Errorf("refusing to remove changed systemd service: %s", insp.Conflict)
	}
	if err := runSystemctl(ctx, res, runner, []string{"disable", "--now", res.Name}); err != nil {
		return err
	}
	path, err := systemdServicePath(res)
	if err != nil {
		return err
	}
	if res.Scope == ir.SystemdSystem {
		if _, err := RequireSuccess(ctx, runner, "sudo", []string{"rm", "--", path}, RunOptions{}); err != nil {
			return err
		}
	} else {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return runSystemctl(ctx, res, runner, []string{"daemon-reload"})
}

func writeSystemdService(ctx context.Context, res ir.Resource, runner Runner) error {
	path, err := systemdServicePath(res)
	if err != nil {
		return err
	}
	content, err := render.SystemdService(res)
	if err != nil {
		return err
	}
	if res.Scope == ir.SystemdUser {
		return AtomicWrite(path, content, 0o644)
	}
	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("workstation-%d-%s", os.Getpid(), res.Name))
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	_, err = RequireSuccess(ctx, runner, "sudo", []string{"install", "-m", "0644", tmp, path}, RunOptions{})
	return err
}

func runSystemctl(ctx context.Context, res ir.Resource, runner Runner, args []string) error {
	if res.Scope == ir.SystemdSystem {
		_, err := RequireSuccess(ctx, runner, "sudo", append([]string{"systemctl"}, args...), RunOptions{})
		return err
	}
	_, err := RequireSuccess(ctx, runner, "systemctl", append([]string{"--user"}, args...), SystemdUserRunOptions())
	return err
}

func intIn(v int, allowed ...int) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}
