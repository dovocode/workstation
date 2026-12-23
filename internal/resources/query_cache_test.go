package resources

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dovocode/workstation/internal/ir"
)

func TestQueryCacheBatchesPackageManagerQueries(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	runner := &FakeRunner{
		Handler: func(_ context.Context, cmd string, args []string, _ RunOptions) (CommandResult, error) {
			key := cmd + " " + strings.Join(args, " ")
			mu.Lock()
			calls[key]++
			mu.Unlock()
			switch key {
			case "brew info --json=v2 --formula age bat":
				return CommandResult{Stdout: `{"formulae":[
					{"name":"age","full_name":"age","versions":{"stable":"1.4.0"},"linked_keg":"1.4.0","installed":[{"version":"1.4.0"}]},
					{"name":"bat","full_name":"bat","versions":{"stable":"0.27.0"},"linked_keg":"0.27.0","installed":[{"version":"0.27.0"}]}
				]}`}, nil
			case "brew list --formula":
				return CommandResult{Stdout: "age\nbat\n"}, nil
			case "mise ls --json":
				return CommandResult{Stdout: `{"node":[{"version":"22.14.0","installed":true}],"go":[{"version":"1.24.0","installed":true}]}`}, nil
			case "mas list":
				return CommandResult{Stdout: "497799835  Xcode (16.0)\n1553936137  VPN (3.1)\n"}, nil
			case "mas outdated":
				return CommandResult{Stdout: ""}, nil
			case "flatpak list --user --app --columns=application,branch,origin":
				return CommandResult{Stdout: "org.example.One\tstable\tflathub\norg.example.Two\tstable\tflathub\n"}, nil
			case "flatpak info --user --show-commit app/org.example.One//stable":
				return CommandResult{Stdout: strings.Repeat("a", 64) + "\n"}, nil
			case "flatpak info --user --show-commit app/org.example.Two//stable":
				return CommandResult{Stdout: strings.Repeat("b", 64) + "\n"}, nil
			default:
				return CommandResult{ExitCode: 1, Stderr: "unexpected: " + key}, nil
			}
		},
	}

	pkgs := []ir.Resource{
		{Kind: ir.KindPackage, Manager: ir.ManagerBrew, Name: "age", LockedVersion: "1.4.0"},
		{Kind: ir.KindPackage, Manager: ir.ManagerBrew, Name: "bat", LockedVersion: "0.27.0"},
		{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "node", LockedVersion: "22.14.0"},
		{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "go", LockedVersion: "1.24.0"},
		{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "rust", LockedVersion: "1.85.0"},
		{Kind: ir.KindPackage, Manager: ir.ManagerMas, Name: "497799835"},
		{Kind: ir.KindPackage, Manager: ir.ManagerMas, Name: "1553936137"},
		{Kind: ir.KindPackage, Manager: ir.ManagerFlatpak, Name: "org.example.One", LockedVersion: strings.Repeat("a", 64)},
		{Kind: ir.KindPackage, Manager: ir.ManagerFlatpak, Name: "org.example.Two", LockedVersion: strings.Repeat("b", 64)},
	}

	ctx := WithQueryCache(context.Background())
	PrefetchPackages(ctx, pkgs, runner, PrefetchInspect)

	for _, res := range pkgs {
		insp, err := InspectPackage(ctx, res, runner)
		if err != nil {
			t.Fatalf("InspectPackage(%s:%s) error: %v", res.Manager, res.Name, err)
		}
		if res.Name == "rust" {
			if insp.Present || insp.Matches {
				t.Fatalf("expected missing rust from mise ls --json, got %+v", insp)
			}
			continue
		}
		if !insp.Present || !insp.Matches {
			t.Fatalf("expected converged %s:%s, got %+v", res.Manager, res.Name, insp)
		}
	}

	// Verify each batched command ran exactly ONCE, and zero per-package brew/mise/mas/flatpak-list calls occurred.
	for _, wantOnce := range []string{
		"brew info --json=v2 --formula age bat",
		"brew list --formula",
		"mise ls --json",
		"mas list",
		"mas outdated",
		"flatpak list --user --app --columns=application,branch,origin",
	} {
		if calls[wantOnce] != 1 {
			t.Errorf("expected %q to run once, ran %d times (all calls: %+v)", wantOnce, calls[wantOnce], calls)
		}
	}
	for cmd := range calls {
		if strings.HasPrefix(cmd, "mise where") || strings.HasPrefix(cmd, "brew list --formula ") {
			t.Errorf("unexpected unbatched command ran: %s", cmd)
		}
	}
}

func TestBrewLocalFastPathVerificationAndFallbacks(t *testing.T) {
	prefix := t.TempDir()
	cellar := filepath.Join(prefix, "Cellar")
	caskroom := filepath.Join(prefix, "Caskroom")
	linkedDir := filepath.Join(prefix, "var", "homebrew", "linked")
	if err := os.MkdirAll(linkedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Valid linked formula with receipt
	kegDir := filepath.Join(cellar, "age", "1.4.0")
	if err := os.MkdirAll(kegDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kegDir, "INSTALL_RECEIPT.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "..", "Cellar", "age", "1.4.0"), filepath.Join(linkedDir, "age")); err != nil {
		t.Fatal(err)
	}

	// 2. Formula missing INSTALL_RECEIPT.json (must NOT match fast path)
	noReceiptDir := filepath.Join(cellar, "broken", "1.0.0")
	if err := os.MkdirAll(noReceiptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "..", "Cellar", "broken", "1.0.0"), filepath.Join(linkedDir, "broken")); err != nil {
		t.Fatal(err)
	}

	// 3. Valid cask with sole version + .metadata/<version>
	if err := os.MkdirAll(filepath.Join(caskroom, "ghostty", "1.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(caskroom, "ghostty", ".metadata", "1.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 4. Cask with multiple versions (ambiguous -> must fall back to brew)
	if err := os.MkdirAll(filepath.Join(caskroom, "multi", "1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(caskroom, "multi", "2.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(caskroom, "multi", ".metadata", "2.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	paths := &brewLocalPaths{prefix: prefix, cellar: cellar, caskroom: caskroom}

	// Exact matching formula passes
	if insp, ok := paths.verifyPinnedFormula(ir.Resource{Manager: ir.ManagerBrew, Name: "age", LockedVersion: "1.4.0"}); !ok || !insp.Present || !insp.Matches || insp.InstalledVersion != "1.4.0" {
		t.Fatalf("expected valid formula fast path match, got ok=%v insp=%+v", ok, insp)
	}
	// Drifted version falls back
	if _, ok := paths.verifyPinnedFormula(ir.Resource{Manager: ir.ManagerBrew, Name: "age", LockedVersion: "1.5.0"}); ok {
		t.Fatal("drifted formula version must fall back to brew")
	}
	// Unpinned formula falls back
	if _, ok := paths.verifyPinnedFormula(ir.Resource{Manager: ir.ManagerBrew, Name: "age"}); ok {
		t.Fatal("unpinned formula must fall back to brew")
	}
	// Missing receipt falls back
	if _, ok := paths.verifyPinnedFormula(ir.Resource{Manager: ir.ManagerBrew, Name: "broken", LockedVersion: "1.0.0"}); ok {
		t.Fatal("formula without INSTALL_RECEIPT.json must fall back to brew")
	}
	// Tapped formula name falls back
	if _, ok := paths.verifyPinnedFormula(ir.Resource{Manager: ir.ManagerBrew, Name: "tap/repo/age", LockedVersion: "1.4.0"}); ok {
		t.Fatal("tapped formula must fall back to brew")
	}

	// Exact matching cask passes
	if insp, ok := paths.verifyPinnedCask(ir.Resource{Manager: ir.ManagerBrewCask, Name: "ghostty", LockedVersion: "1.1.0"}); !ok || !insp.Present || !insp.Matches || insp.InstalledVersion != "1.1.0" {
		t.Fatalf("expected valid cask fast path match, got ok=%v insp=%+v", ok, insp)
	}
	// Multi-version cask falls back
	if _, ok := paths.verifyPinnedCask(ir.Resource{Manager: ir.ManagerBrewCask, Name: "multi", LockedVersion: "2.0.0"}); ok {
		t.Fatal("multi-version cask must fall back to brew")
	}
	// Drifted cask falls back
	if _, ok := paths.verifyPinnedCask(ir.Resource{Manager: ir.ManagerBrewCask, Name: "ghostty", LockedVersion: "1.2.0"}); ok {
		t.Fatal("drifted cask must fall back to brew")
	}
}
