package resources

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dovocode/workstation/internal/ir"
)

func TestGeneratedFileLifecycleAndBackupRestore(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.json")
	if err := os.WriteFile(target, []byte(`{"original":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	res := ir.Resource{
		Kind:     ir.KindGeneratedFile,
		Target:   target,
		Format:   ir.FormatJSON,
		IfExists: ir.IfExistsOverwrite,
		Value:    map[string]any{"managed": true},
	}

	backup, err := BackupResource(res)
	if err != nil || backup == nil || backup.Kind != "file" || backup.Mode != 0o600 {
		t.Fatalf("unexpected backup: %+v err=%v", backup, err)
	}
	ctx := context.Background()
	if err := InstallGeneratedFile(ctx, res, false); err != nil {
		t.Fatalf("InstallGeneratedFile failed: %v", err)
	}
	insp, err := InspectGeneratedFile(ctx, res)
	if err != nil || !insp.Present || !insp.Matches {
		t.Fatalf("expected converged generated file: %+v err=%v", insp, err)
	}
	if err := RemoveGeneratedFile(ctx, res, backup, insp.InstalledHash); err != nil {
		t.Fatalf("RemoveGeneratedFile failed: %v", err)
	}
	restored, err := os.ReadFile(target)
	if err != nil || string(restored) != `{"original":true}` {
		t.Fatalf("original file not restored: %q err=%v", string(restored), err)
	}
}

func TestGeneratedFileInjectAndDotenvMerge(t *testing.T) {
	dir := t.TempDir()

	// Test inject
	injectPath := filepath.Join(dir, "host.conf")
	initial := "header\n# BEGIN\nold\n# END\nfooter\n"
	if err := os.WriteFile(injectPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	injectRes := ir.Resource{
		Kind:     ir.KindGeneratedFile,
		Target:   injectPath,
		Format:   ir.FormatSh,
		IfExists: ir.IfExistsInject,
		Value:    map[string]any{"start": "# BEGIN\n", "end": "# END\n", "content": "new\n"},
	}
	backup, err := BackupResource(injectRes)
	if err != nil {
		t.Fatal(err)
	}
	if err := InstallGeneratedFile(context.Background(), injectRes, false); err != nil {
		t.Fatalf("inject install failed: %v", err)
	}
	got, _ := os.ReadFile(injectPath)
	if string(got) != "header\n# BEGIN\nnew\n# END\nfooter\n" {
		t.Fatalf("unexpected injected content: %q", string(got))
	}
	if err := RemoveGeneratedFile(context.Background(), injectRes, backup, ""); err != nil {
		t.Fatalf("inject restore failed: %v", err)
	}
	got, _ = os.ReadFile(injectPath)
	if string(got) != initial {
		t.Fatalf("expected original injected file restored, got %q", string(got))
	}

	// Test dotenv merge
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("USER_KEY=keep\nAPP=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envRes := ir.Resource{
		Kind:     ir.KindGeneratedFile,
		Target:   envPath,
		Format:   ir.FormatDotenv,
		IfExists: ir.IfExistsMerge,
		Value:    map[string]any{"APP": "new", "EXTRA": "1"},
	}
	envBackup, _ := BackupResource(envRes)
	if err := InstallGeneratedFile(context.Background(), envRes, false); err != nil {
		t.Fatalf("dotenv merge install failed: %v", err)
	}
	if err := RemoveGeneratedFile(context.Background(), envRes, envBackup, ""); err != nil {
		t.Fatalf("dotenv merge restore failed: %v", err)
	}
	gotEnv, _ := os.ReadFile(envPath)
	if string(gotEnv) != "USER_KEY=keep\nAPP=old\n" {
		t.Fatalf("dotenv restore mismatch: %q", string(gotEnv))
	}
}

func TestSymlinkAndCustomTool(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	dst := filepath.Join(dir, "link.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkRes := ir.Resource{Kind: ir.KindSymlink, Source: src, Target: dst}
	if err := InstallSymlink(linkRes); err != nil {
		t.Fatalf("InstallSymlink failed: %v", err)
	}
	insp, err := InspectSymlink(linkRes)
	if err != nil || !insp.Present || !insp.Matches {
		t.Fatalf("symlink inspection failed: %+v err=%v", insp, err)
	}
	if err := RemoveSymlink(linkRes); err != nil {
		t.Fatalf("RemoveSymlink failed: %v", err)
	}

	// Custom tool with fake builder
	toolSrc := filepath.Join(dir, "tool-src")
	if err := os.MkdirAll(toolSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolSrc, "main.sh"), []byte("#!/bin/sh\necho ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	toolDst := filepath.Join(dir, "bin", "mytool")
	hash, err := HashSource(toolSrc)
	if err != nil || len(hash) != 64 {
		t.Fatalf("HashSource failed: %q err=%v", hash, err)
	}
	toolRes := ir.Resource{
		Kind:       ir.KindCustomTool,
		Name:       "mytool",
		Source:     toolSrc,
		SourceHash: hash,
		Target:     toolDst,
		Build: &ir.CommandSpec{
			Command: "builder",
			Args:    []string{"--in", "{source}", "--out", "{output}"},
		},
	}
	runner := &FakeRunner{
		Handler: func(ctx context.Context, command string, args []string, opts RunOptions) (CommandResult, error) {
			outFile := args[3]
			if err := os.WriteFile(outFile, []byte("#!/bin/sh\necho built\n"), 0o644); err != nil {
				return CommandResult{ExitCode: 1}, err
			}
			return CommandResult{ExitCode: 0}, nil
		},
	}
	if err := InstallCustomTool(context.Background(), toolRes, runner); err != nil {
		t.Fatalf("InstallCustomTool failed: %v", err)
	}
	toolInsp, err := InspectCustomTool(toolRes)
	if err != nil || !toolInsp.Present || !toolInsp.Matches || toolInsp.InstalledHash == "" {
		t.Fatalf("InspectCustomTool failed: %+v err=%v", toolInsp, err)
	}
	// Wrong hash refuses removal
	if err := RemoveCustomTool(toolRes, "wrong-hash"); err == nil {
		t.Fatal("expected refusal for wrong installedHash")
	}
	if err := RemoveCustomTool(toolRes, toolInsp.InstalledHash); err != nil {
		t.Fatalf("RemoveCustomTool failed: %v", err)
	}
}

func TestPackageBackendsWithFakeRunner(t *testing.T) {
	ctx := context.Background()

	// 1. Mise + npm dist-tag
	runner := &FakeRunner{
		Handler: func(ctx context.Context, cmd string, args []string, opts RunOptions) (CommandResult, error) {
			key := cmd + " " + strings.Join(args, " ")
			switch key {
			case "npm view @openai/codex@latest version --json":
				return CommandResult{ExitCode: 0, Stdout: `"0.42.0"`}, nil
			case "mise latest node@22":
				return CommandResult{ExitCode: 0, Stdout: "22.14.0\n"}, nil
			case "brew info --json=v2 --formula ripgrep":
				return CommandResult{ExitCode: 0, Stdout: `{"formulae":[{"versions":{"stable":"14.1.0"},"revision":1,"linked_keg":"14.1.0_1","installed":[{"version":"14.1.0_1"}]}]}`}, nil
			case "brew list --formula ripgrep":
				return CommandResult{ExitCode: 0}, nil
			case "apt-cache policy curl":
				return CommandResult{ExitCode: 0, Stdout: "curl:\n  Installed: (none)\n  Candidate: 8.5.0-2ubuntu10\n"}, nil
			case "pacman -Sp --print-format %n\t%v ripgrep":
				return CommandResult{ExitCode: 0, Stdout: "ripgrep\t14.1.0-1\n"}, nil
			case "flatpak remote-info --user --show-commit flathub app/com.example.App//stable":
				return CommandResult{ExitCode: 0, Stdout: strings.Repeat("a", 64) + "\n"}, nil
			case "rpm --eval %{_arch}":
				return CommandResult{ExitCode: 0, Stdout: "x86_64\n"}, nil
			case "dnf --quiet --color=never list curl":
				return CommandResult{ExitCode: 0, Stdout: "Available packages\ncurl.x86_64   8.6.0-1.fc40   updates\n"}, nil
			default:
				return CommandResult{ExitCode: 1, Stderr: "unexpected: " + key}, nil
			}
		},
	}

	checks := []struct {
		res  ir.Resource
		want string
	}{
		{ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "npm:@openai/codex", Version: "latest"}, "0.42.0"},
		{ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "node", Version: "22"}, "22.14.0"},
		{ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerBrew, Name: "ripgrep"}, "14.1.0_1"},
		{ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerApt, Name: "curl"}, "8.5.0-2ubuntu10"},
		{ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerPacman, Name: "ripgrep"}, "14.1.0-1"},
		{ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerFlatpak, Name: "com.example.App"}, strings.Repeat("a", 64)},
		{ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerDnf, Name: "curl"}, "0:8.6.0-1.fc40.x86_64"},
	}
	for _, tc := range checks {
		got, err := ResolvePackageVersion(ctx, tc.res, runner)
		if err != nil || got != tc.want {
			t.Errorf("ResolvePackageVersion(%s:%s) = %q, %v; want %q", tc.res.Manager, tc.res.Name, got, err, tc.want)
		}
	}

	// Verify brew linked_keg inspection matches revision pin
	brewRes := ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerBrew, Name: "ripgrep", LockedVersion: "14.1.0_1"}
	insp, err := InspectPackage(ctx, brewRes, runner)
	if err != nil || !insp.Present || !insp.Matches || insp.InstalledVersion != "14.1.0_1" {
		t.Fatalf("InspectPackage brew failed: %+v err=%v", insp, err)
	}
}

func TestServicesAndProvisions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ctx := context.Background()

	bootstrapped := false
	runner := &FakeRunner{
		Handler: func(ctx context.Context, cmd string, args []string, opts RunOptions) (CommandResult, error) {
			if cmd == "launchctl" && args[0] == "print" {
				if bootstrapped {
					return CommandResult{ExitCode: 0, Stdout: "state = running\n"}, nil
				}
				return CommandResult{ExitCode: 113}, nil
			}
			if cmd == "launchctl" && args[0] == "bootstrap" {
				bootstrapped = true
				return CommandResult{ExitCode: 0}, nil
			}
			return CommandResult{ExitCode: 0}, nil
		},
	}

	keepAlive := true
	agent := ir.Resource{
		Kind:      ir.KindLaunchAgent,
		Label:     "com.example.daemon",
		Program:   "/usr/bin/true",
		KeepAlive: &keepAlive,
	}
	if err := InstallLaunchAgent(ctx, agent, runner); err != nil {
		t.Fatalf("InstallLaunchAgent failed: %v", err)
	}
	insp, err := InspectLaunchAgent(ctx, agent, runner)
	if err != nil || !insp.Present || !insp.Matches {
		t.Fatalf("InspectLaunchAgent failed: %+v err=%v", insp, err)
	}

	// Copy-file seed provision
	seedTarget := filepath.Join(home, "seeded.txt")
	seedTrue := true
	copyProv := ir.Resource{
		Kind: ir.KindProvision,
		Name: "copy-seed",
		Operation: &ir.ProvisionOperation{
			Type:    "copy-file",
			Target:  seedTarget,
			Seed:    &seedTrue,
			Content: base64.StdEncoding.EncodeToString([]byte("initial")),
		},
	}
	if _, err := InstallProvision(ctx, copyProv, runner); err != nil {
		t.Fatalf("InstallProvision copy-file failed: %v", err)
	}
	// User mutates seeded file; seed inspection must still report matches=true.
	if err := os.WriteFile(seedTarget, []byte("user-edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedInsp, err := InspectProvision(ctx, copyProv, runner)
	if err != nil || !seedInsp.Matches {
		t.Fatalf("seeded copy-file should remain converged after user edit: %+v err=%v", seedInsp, err)
	}
}

func TestMiseLookupStripsBackendOptions(t *testing.T) {
	qc := &QueryCache{
		miseList: map[string][]miseListEntry{
			"github:duckdb/duckdb": {{Version: "1.2.0", Installed: true}},
			"npm:@opencode/cli":    {{Version: "0.9.1", Installed: true}},
		},
		hasMiseList: true,
	}

	insp, ok := qc.MiseLookup("github:duckdb/duckdb[matching=duckdb-cli-]", "1.2.0", true)
	if !ok || !insp.Present || !insp.Matches || insp.InstalledVersion != "1.2.0" {
		t.Fatalf("expected bracketed duckdb tool to match mise ls key, got ok=%v insp=%+v", ok, insp)
	}
	insp, ok = qc.MiseLookup(`npm:@opencode/cli[allow_builds="@opencode/cli"]`, "0.9.1", true)
	if !ok || !insp.Present || !insp.Matches || insp.InstalledVersion != "0.9.1" {
		t.Fatalf("expected bracketed opencode tool to match mise ls key, got ok=%v insp=%+v", ok, insp)
	}
	insp, ok = qc.MiseLookup("github:duckdb/duckdb[matching=duckdb-cli-]", "9.9.9", true)
	if !ok || insp.Present || insp.Matches {
		t.Fatalf("expected mismatched exact pin to report absent, got ok=%v insp=%+v", ok, insp)
	}
}

func TestInspectGeneratedFileSemanticJSONAndTOMLKeyOrder(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "settings.json")
	// Keys intentionally in non-alphabetical insertion order (as written by JS JSON.stringify).
	if err := os.WriteFile(jsonPath, []byte("{\n  \"modelProvider\": \"gemini\",\n  \"model\": \"Gemini 4\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mode := 0o600
	jsonRes := ir.Resource{
		Kind:     ir.KindGeneratedFile,
		Target:   jsonPath,
		Format:   ir.FormatJSON,
		IfExists: ir.IfExistsOverwrite,
		Mode:     &mode,
		Value: map[string]any{
			"model":         "Gemini 4",
			"modelProvider": "gemini",
		},
	}
	insp, err := InspectGeneratedFile(context.Background(), jsonRes)
	if err != nil || !insp.Present || !insp.Matches {
		t.Fatalf("expected semantically equal JSON with different key order to converge, got insp=%+v err=%v", insp, err)
	}

	// Mutating a value must still report drift.
	if err := os.WriteFile(jsonPath, []byte("{\n  \"modelProvider\": \"other\",\n  \"model\": \"Gemini 4\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	insp, err = InspectGeneratedFile(context.Background(), jsonRes)
	if err != nil || !insp.Present || insp.Matches {
		t.Fatalf("expected changed JSON value to report drift, got insp=%+v err=%v", insp, err)
	}
}

func TestHashSourceLegacyTSAndMatchRecordedCustomToolHash(t *testing.T) {
	dir := t.TempDir()
	// Create filenames where ICU/en-US localeCompare differs from ASCII codepoint order:
	// README.md vs go.mod (uppercase vs lowercase) and main_test.go vs main.go ('_' vs '.').
	files := map[string]string{
		".gitignore":   "*.tmp\n",
		"README.md":    "# Tool\n",
		"go.mod":       "module example.com/tool\n",
		"main.go":      "package main\n",
		"main_test.go": "package main\n",
		"a_b":          "1",
		"a-b":          "2",
		"a.b":          "3",
		"ab":           "4",
		"aB":           "5",
		"Ab":           "6",
		"AB":           "7",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	canonical, err := HashSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := HashSourceLegacyTS(dir)
	if err != nil {
		t.Fatal(err)
	}
	if canonical == legacy {
		t.Fatalf("expected canonical and legacy TS hashes to differ for mixed-case/punctuation tree, both=%s", canonical)
	}

	// Verify exact UCA ordering used by Node.js localeCompare.
	names := []string{"Ab", "aB", "ab", "AB", "README.md", "readme.md", "main_test.go", "main.go", ".gitignore", "go.mod", "a-b", "a_b", "a.b"}
	got := append([]string(nil), names...)
	slices.SortFunc(got, compareLegacyTSName)
	want := []string{".gitignore", "a_b", "a-b", "a.b", "ab", "aB", "Ab", "AB", "go.mod", "main_test.go", "main.go", "readme.md", "README.md"}
	if !slices.Equal(got, want) {
		t.Fatalf("compareLegacyTSName order mismatch:\n got: %v\nwant: %v", got, want)
	}

	recorded := ir.Resource{
		Kind:       ir.KindCustomTool,
		Name:       "mytool",
		Source:     dir,
		SourceHash: legacy,
		Target:     filepath.Join(dir, "out"),
		Build:      &ir.CommandSpec{Command: "go", Args: []string{"build", "-o", "{output}", "."}},
	}
	recordedFP, err := ir.Fingerprint(recorded)
	if err != nil {
		t.Fatal(err)
	}
	desired := recorded
	desired.SourceHash = canonical

	// Unchanged source & build: preserves recorded legacy hash so plan/status converge.
	matched := MatchRecordedCustomToolHash(desired, recorded, recordedFP)
	if matched.SourceHash != legacy {
		t.Fatalf("expected unchanged custom_tool to match legacy recorded hash, got %s", matched.SourceHash)
	}

	// Changed build args: keeps canonical hash so rebuild upgrades state.json.
	changedBuild := desired
	changedBuild.Build = &ir.CommandSpec{Command: "go", Args: []string{"build", "-trimpath", "-o", "{output}", "."}}
	if res := MatchRecordedCustomToolHash(changedBuild, recorded, recordedFP); res.SourceHash != canonical {
		t.Fatalf("expected build change to keep canonical hash, got %s", res.SourceHash)
	}

	// Mutated source file: keeps canonical hash so rebuild runs.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	editedDesired := desired
	editedDesired.SourceHash, err = HashSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	if res := MatchRecordedCustomToolHash(editedDesired, recorded, recordedFP); res.SourceHash != editedDesired.SourceHash {
		t.Fatalf("expected edited source tree to keep new canonical hash, got %s", res.SourceHash)
	}
}

func TestInstallProvisionLaunchdWaitsForRunningState(t *testing.T) {
	origInterval := launchdPollInterval
	origAttempts := launchdPollMaxAttempts
	launchdPollInterval = time.Millisecond
	launchdPollMaxAttempts = 6
	t.Cleanup(func() {
		launchdPollInterval = origInterval
		launchdPollMaxAttempts = origAttempts
	})

	dir := t.TempDir()
	plistPath := filepath.Join(dir, "io.netbird.client.plist")
	if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	optSession := true
	res := ir.Resource{
		Kind: ir.KindProvision,
		Name: "netbird-ui",
		Operation: &ir.ProvisionOperation{
			Type:            "service",
			Manager:         "launchd",
			Scope:           "user",
			Name:            "io.netbird.client",
			Plist:           plistPath,
			OptionalSession: &optSession,
		},
	}

	t.Run("polls until launchd transitions to running after kickstart", func(t *testing.T) {
		kickstarted := false
		printsAfterKickstart := 0
		runner := &FakeRunner{
			Handler: func(_ context.Context, cmd string, args []string, _ RunOptions) (CommandResult, error) {
				if cmd != "launchctl" {
					return CommandResult{ExitCode: 1, Stderr: "unexpected cmd"}, nil
				}
				switch args[0] {
				case "print":
					if strings.Count(args[1], "/") == 1 {
						return CommandResult{ExitCode: 0, Stdout: "gui session"}, nil
					}
					if !kickstarted {
						return CommandResult{ExitCode: 0, Stdout: "state = running\n"}, nil
					}
					printsAfterKickstart++
					if printsAfterKickstart < 4 {
						return CommandResult{ExitCode: 0, Stdout: "state = not running\n"}, nil
					}
					return CommandResult{ExitCode: 0, Stdout: "state = running\n"}, nil
				case "kickstart":
					kickstarted = true
					return CommandResult{ExitCode: 0}, nil
				default:
					return CommandResult{ExitCode: 1, Stderr: "unexpected args"}, nil
				}
			},
		}

		insp, err := InstallProvision(context.Background(), res, runner)
		if err != nil {
			t.Fatalf("expected InstallProvision to succeed after launchd converges, got err=%v", err)
		}
		if !insp.Matches {
			t.Fatalf("expected converged inspection, got %+v", insp)
		}
		if printsAfterKickstart < 4 {
			t.Fatalf("expected polling until running state, printsAfterKickstart=%d", printsAfterKickstart)
		}
	})

	t.Run("fails verification when service never reaches running state", func(t *testing.T) {
		runner := &FakeRunner{
			Handler: func(_ context.Context, cmd string, args []string, _ RunOptions) (CommandResult, error) {
				if cmd == "launchctl" && args[0] == "print" && strings.Count(args[1], "/") == 1 {
					return CommandResult{ExitCode: 0, Stdout: "gui session"}, nil
				}
				if cmd == "launchctl" && args[0] == "print" {
					return CommandResult{ExitCode: 0, Stdout: "state = not running\n"}, nil
				}
				return CommandResult{ExitCode: 0}, nil
			},
		}

		_, err := InstallProvision(context.Background(), res, runner)
		if err == nil || !strings.Contains(err.Error(), "setup verification failed: netbird-ui") {
			t.Fatalf("expected setup verification failure, got %v", err)
		}
	})

	t.Run("skips optional_session launchd service when GUI session is absent", func(t *testing.T) {
		mutated := false
		runner := &FakeRunner{
			Handler: func(_ context.Context, cmd string, args []string, _ RunOptions) (CommandResult, error) {
				if cmd == "launchctl" && args[0] == "print" && strings.Count(args[1], "/") == 1 {
					return CommandResult{ExitCode: 113, Stderr: "Could not find domain"}, nil
				}
				mutated = true
				return CommandResult{ExitCode: 1}, nil
			},
		}

		insp, err := InstallProvision(context.Background(), res, runner)
		if err != nil || !insp.Matches {
			t.Fatalf("expected optional_session service to skip cleanly without GUI session, insp=%+v err=%v", insp, err)
		}
		if mutated {
			t.Fatal("expected no kickstart/bootstrap call when optional_session GUI domain is absent")
		}
	})
}
