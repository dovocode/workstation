package bootstrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/resources"
)

const (
	defaultNodeVersion = "26.8.1"
	defaultPnpmVersion = "12.3.4"
)

// CommandExistsFunc reports whether an executable is available on PATH.
type CommandExistsFunc func(command string) bool

// EnsurePrerequisites installs package managers and task runtimes required by this invocation.
func EnsurePrerequisites(
	ctx context.Context,
	cfg ir.ResolvedConfig,
	runner resources.Runner,
	taskName string,
	commandExists CommandExistsFunc,
) error {
	if commandExists == nil {
		commandExists = ExecutableExists
	}
	addKnownToolPaths(cfg.Context.Home, cfg.Context.Platform)

	managers := map[ir.PackageManager]bool{}
	needsBrewTap := false
	needsNpm := false
	for _, res := range cfg.Resources {
		if res.Kind == ir.KindPackage {
			managers[res.Manager] = true
			if resources.NpmDistTagSpec(res) != "" {
				needsNpm = true
			}
		}
		if res.Kind == ir.KindProvision && res.Operation != nil && res.Operation.Type == "brew-tap" {
			needsBrewTap = true
		}
	}

	taskCmd := ""
	if taskName != "" {
		resolved, err := resources.ResolveTaskName(taskName, cfg.Tasks, cfg.Aliases)
		if err != nil {
			return err
		}
		taskCmd = cfg.Tasks[resolved].Command
	}

	needsBrew := managers[ir.ManagerBrew] || managers[ir.ManagerBrewCask] || needsBrewTap
	needsNode := needsNpm || taskCmd == "node" || taskCmd == "npm" || taskCmd == "npx" || taskCmd == "pnpm"
	needsPnpm := taskCmd == "pnpm"
	needsMise := managers[ir.ManagerMise] || needsNode

	if needsBrew && !commandExists("brew") {
		runner.Report("Homebrew is required; installing it...")
		if err := runBootstrapStep(ctx, runner, "/bin/bash", []string{
			"-c",
			`/usr/bin/env NONINTERACTIVE=1 /bin/bash -c "$(/usr/bin/curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"`,
		}, "Homebrew installer"); err != nil {
			return err
		}
		addKnownToolPaths(cfg.Context.Home, cfg.Context.Platform)
		if !commandExists("brew") {
			return fmt.Errorf("homebrew installed but brew was not found on PATH")
		}
	}

	if needsMise && !commandExists("mise") {
		runner.Report("mise is required; installing it...")
		if err := runBootstrapStep(ctx, runner, "/bin/sh", []string{"-c", "curl -fsSL https://mise.run | sh"}, "mise installer"); err != nil {
			return err
		}
		addKnownToolPaths(cfg.Context.Home, cfg.Context.Platform)
		if !commandExists("mise") {
			return fmt.Errorf("mise installed but mise was not found on PATH")
		}
	}

	if needsNode && (!commandExists("node") || (needsNpm && !commandExists("npm"))) {
		reason := fmt.Sprintf("task %s", taskName)
		if needsNpm {
			reason = "npm package tag resolution"
		}
		runner.Report(fmt.Sprintf("Node.js %s is required by %s; installing it with mise...", defaultNodeVersion, reason))
		if err := runBootstrapStep(ctx, runner, "mise", []string{"use", "--global", "node@" + defaultNodeVersion}, "Node.js installation"); err != nil {
			return err
		}
		if !commandExists("node") {
			return fmt.Errorf("Node.js installed but node was not found on PATH")
		}
		if needsNpm && !commandExists("npm") {
			return fmt.Errorf("Node.js installed but npm was not found on PATH")
		}
	}

	if needsPnpm && !commandExists("pnpm") {
		runner.Report(fmt.Sprintf("pnpm %s is required by task %s; installing it with mise...", defaultPnpmVersion, taskName))
		if err := runBootstrapStep(ctx, runner, "mise", []string{"use", "--global", "pnpm@" + defaultPnpmVersion}, "pnpm installation"); err != nil {
			return err
		}
		if !commandExists("pnpm") {
			return fmt.Errorf("pnpm installed but pnpm was not found on PATH")
		}
	}

	return nil
}

func runBootstrapStep(ctx context.Context, runner resources.Runner, command string, args []string, label string) error {
	res, err := runner.Run(ctx, command, args, resources.RunOptions{StreamOutput: true})
	if err != nil {
		return fmt.Errorf("%s failed: %w", label, err)
	}
	if res.ExitCode != 0 {
		stderr := strings.TrimSpace(res.Stderr)
		if stderr != "" {
			return fmt.Errorf("%s failed (%d): %s", label, res.ExitCode, stderr)
		}
		return fmt.Errorf("%s failed (%d)", label, res.ExitCode)
	}
	return nil
}

func addKnownToolPaths(home string, platform ir.Platform) {
	candidates := []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".local", "share", "mise", "shims"),
	}
	if platform == ir.PlatformDarwin {
		candidates = append(candidates, "/opt/homebrew/bin", "/usr/local/bin")
	} else {
		candidates = append(candidates, "/home/linuxbrew/.linuxbrew/bin", filepath.Join(home, ".linuxbrew", "bin"))
	}
	existing := filepath.SplitList(os.Getenv("PATH"))
	seen := make(map[string]bool, len(existing)+len(candidates))
	combined := make([]string, 0, len(existing)+len(candidates))
	for _, dir := range existing {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		combined = append(combined, dir)
	}
	added := false
	for _, dir := range candidates {
		if dir == "" || seen[dir] {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			seen[dir] = true
			combined = append(combined, dir)
			added = true
		}
	}
	if added {
		_ = os.Setenv("PATH", strings.Join(combined, string(os.PathListSeparator)))
	}
}

// ExecutableExists reports whether command is an executable file on PATH (or at an explicit path).
func ExecutableExists(command string) bool {
	if strings.ContainsRune(command, os.PathSeparator) {
		return isExecutableFile(command)
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir != "" && isExecutableFile(filepath.Join(dir, command)) {
			return true
		}
	}
	return false
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}
