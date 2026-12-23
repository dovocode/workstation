package reconcile_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/bootstrap"
	"github.com/dovocode/workstation/internal/diagnostics"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/reconcile"
	"github.com/dovocode/workstation/internal/resources"
)

func TestFullBuildUpgradeHistoryRollbackAndStatus(t *testing.T) {
	home := t.TempDir()
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "workstation.ws")
	t.Setenv("HOME", home)

	// Fake executable bin dir so bootstrap & doctor find `mise`.
	fakeBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	miseBin := filepath.Join(fakeBin, "mise")
	if err := os.WriteFile(miseBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	installedMise := map[string]bool{}
	latestNode := "22.14.0"
	var hookRan []string

	runner := &resources.FakeRunner{
		Handler: func(ctx context.Context, cmd string, args []string, opts resources.RunOptions) (resources.CommandResult, error) {
			if cmd == "mise" {
				switch args[0] {
				case "latest":
					if args[1] == "node@22" || args[1] == "node@22.14.0" {
						return resources.CommandResult{ExitCode: 0, Stdout: latestNode + "\n"}, nil
					}
					return resources.CommandResult{ExitCode: 0, Stdout: strings.SplitN(args[1], "@", 2)[1] + "\n"}, nil
				case "where":
					if installedMise[args[1]] {
						parts := strings.SplitN(args[1], "@", 2)
						return resources.CommandResult{ExitCode: 0, Stdout: "/mise/installs/" + parts[0] + "/" + parts[1] + "\n"}, nil
					}
					return resources.CommandResult{ExitCode: 1}, nil
				case "install":
					for _, spec := range args[1:] {
						installedMise[spec] = true
					}
					return resources.CommandResult{ExitCode: 0}, nil
				case "uninstall":
					for _, spec := range args[2:] {
						delete(installedMise, spec)
					}
					return resources.CommandResult{ExitCode: 0}, nil
				}
			}
			if cmd == "hook-cmd" {
				hookRan = append(hookRan, strings.Join(args, " "))
				return resources.CommandResult{ExitCode: 0}, nil
			}
			return resources.CommandResult{ExitCode: 1, Stderr: "unexpected cmd: " + cmd + " " + strings.Join(args, " ")}, nil
		},
	}

	targetFile := filepath.Join(home, ".config", "app.json")
	miseCfgFile := filepath.Join(home, ".config", "mise", "config.toml")
	stateFile := ir.DefaultStateFile("", cfgPath, "devbox", home)

	makeConfig := func(greeting string, includeFile bool) ir.ResolvedConfig {
		res := []ir.Resource{
			{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "node", Version: "22"},
			{
				Kind:          ir.KindGeneratedFile,
				Target:        miseCfgFile,
				Format:        ir.FormatTOML,
				IfExists:      ir.IfExistsOverwrite,
				Value:         map[string]any{"tools": map[string]any{"node": "22"}},
				MiseSelectors: map[string]string{"node": "22"},
			},
		}
		if includeFile {
			res = append(res, ir.Resource{
				Kind:     ir.KindGeneratedFile,
				Target:   targetFile,
				Format:   ir.FormatJSON,
				IfExists: ir.IfExistsOverwrite,
				Value:    map[string]any{"greeting": greeting},
			})
		}
		return ir.ResolvedConfig{
			Context: ir.Context{
				Machine:   "devbox",
				Hostname:  "devbox.local",
				Platform:  ir.PlatformDarwin,
				Home:      home,
				ConfigDir: cfgDir,
			},
			StateFile: stateFile,
			Resources: res,
			AfterApply: []ir.TaskDefinition{
				{Command: "hook-cmd", Args: []string{"done"}},
			},
		}
	}

	ctx := context.Background()

	// 1. Initial build
	cfg1 := makeConfig("hello", true)
	actions1, err := reconcile.BuildConfiguration(ctx, cfgPath, cfg1, runner, reconcile.BuildOptions{})
	if err != nil {
		t.Fatalf("initial build failed: %v", err)
	}
	if len(actions1) != 3 {
		t.Fatalf("expected 3 initial actions, got %d: %+v", len(actions1), actions1)
	}
	if len(hookRan) != 1 {
		t.Fatalf("expected after_apply hook to run once, got %v", hookRan)
	}
	miseRaw, _ := os.ReadFile(miseCfgFile)
	if !strings.Contains(string(miseRaw), `node = "22.14.0"`) {
		t.Fatalf("mise config missing locked pin: %s", string(miseRaw))
	}

	// 2. Second build is a no-op (already converged)
	actions2, err := reconcile.BuildConfiguration(ctx, cfgPath, cfg1, runner, reconcile.BuildOptions{Frozen: true})
	if err != nil {
		t.Fatalf("second frozen build failed: %v", err)
	}
	if len(actions2) != 0 {
		t.Fatalf("expected 0 actions on converged rebuild, got %d", len(actions2))
	}

	// 3. Status reports all converged & doctor reports OK
	statuses, err := diagnostics.InspectStatus(ctx, cfg1, runner)
	if err != nil {
		t.Fatalf("InspectStatus failed: %v", err)
	}
	for _, st := range statuses {
		if st.Status != "converged" {
			t.Errorf("expected converged status for %s, got %s (%s)", st.ID, st.Status, st.Detail)
		}
	}
	docMsgs, err := diagnostics.Diagnose(cfg1, fakeBin)
	if err != nil || !slices.Contains(docMsgs, "OK mise (mise)") {
		t.Fatalf("unexpected Diagnose output: %v err=%v", docMsgs, err)
	}

	// 4. Upgrade node to 22.15.0 + update generated file greeting
	latestNode = "22.15.0"
	cfg2 := makeConfig("updated", true)
	actions3, err := reconcile.BuildConfiguration(ctx, cfgPath, cfg2, runner, reconcile.BuildOptions{RefreshAll: true})
	if err != nil {
		t.Fatalf("upgrade build failed: %v", err)
	}
	if len(actions3) != 3 {
		t.Fatalf("expected 3 update actions, got %d", len(actions3))
	}
	// Old mise version should have been cleaned up after new version converged!
	if installedMise["node@22.14.0"] || !installedMise["node@22.15.0"] {
		t.Fatalf("expected old mise version removed and new version present: %+v", installedMise)
	}

	// 5. History & rollback back to before upgrade!
	history, err := reconcile.ListHistory(cfg2)
	if err != nil || len(history) < 2 {
		t.Fatalf("expected at least 2 history snapshots, got %v err=%v", history, err)
	}
	latestSnap := history[0]
	// Preview rollback (allow node@22.14.0 to resolve)
	latestNode = "22.14.0"
	preview, err := reconcile.Rollback(ctx, cfg2, latestSnap, runner, false)
	if err != nil {
		t.Fatalf("Rollback preview failed: %v", err)
	}
	if len(preview) != 3 {
		t.Fatalf("expected 3 rollback actions, got %d: %+v", len(preview), preview)
	}
	// Apply rollback
	applied, err := reconcile.Rollback(ctx, cfg2, latestSnap, runner, true)
	if err != nil {
		t.Fatalf("Rollback apply failed: %v", err)
	}
	if len(applied) != 3 {
		t.Fatalf("expected 3 applied rollback actions, got %d", len(applied))
	}
	appRaw, _ := os.ReadFile(targetFile)
	if !strings.Contains(string(appRaw), `"greeting": "hello"`) {
		t.Fatalf("rollback did not restore app.json: %s", string(appRaw))
	}
	if !installedMise["node@22.14.0"] || installedMise["node@22.15.0"] {
		t.Fatalf("rollback did not restore node@22.14.0: %+v", installedMise)
	}

	// 6. --no-remove rejects removing targetFile
	cfg3 := makeConfig("hello", false)
	if _, err := reconcile.BuildConfiguration(ctx, cfgPath, cfg3, runner, reconcile.BuildOptions{NoRemove: true}); err == nil || !strings.Contains(err.Error(), "--no-remove") {
		t.Fatalf("expected --no-remove rejection, got: %v", err)
	}
}

func TestBootstrapEnsuresMissingMise(t *testing.T) {
	home := t.TempDir()
	installed := false
	runner := &resources.FakeRunner{
		Handler: func(ctx context.Context, cmd string, args []string, opts resources.RunOptions) (resources.CommandResult, error) {
			if cmd == "/bin/sh" && strings.Contains(strings.Join(args, " "), "mise.run") {
				installed = true
				return resources.CommandResult{ExitCode: 0}, nil
			}
			return resources.CommandResult{ExitCode: 1}, nil
		},
	}
	cfg := ir.ResolvedConfig{
		Context: ir.Context{Home: home, Platform: ir.PlatformDarwin},
		Resources: []ir.Resource{
			{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "node", Version: "22"},
		},
	}
	err := bootstrap.EnsurePrerequisites(context.Background(), cfg, runner, "", func(cmd string) bool {
		return cmd == "mise" && installed
	})
	if err != nil {
		t.Fatalf("EnsurePrerequisites failed: %v", err)
	}
	if !installed {
		t.Fatal("expected mise bootstrap command to run")
	}
}
