package persistence

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/ir"
)

func testConfig(home, dir string) ir.ResolvedConfig {
	stateFile := filepath.Join(home, ".local", "state", "workstation", "test-state", "state.json")
	return ir.ResolvedConfig{
		Context: ir.Context{
			Machine:   "devbox",
			Hostname:  "devbox.local",
			Platform:  ir.PlatformDarwin,
			Home:      home,
			ConfigDir: dir,
		},
		StateFile: stateFile,
		Resources: []ir.Resource{
			{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "node", Version: "22"},
			{
				Kind:          ir.KindGeneratedFile,
				Target:        filepath.Join(home, ".config", "mise", "config.toml"),
				Format:        ir.FormatTOML,
				IfExists:      ir.IfExistsOverwrite,
				Value:         map[string]any{"tools": map[string]any{"node": "22"}},
				MiseSelectors: map[string]string{"node": "22"},
			},
		},
	}
}

func TestDirectoryLockReentrancyAndExclusivity(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "run.lock")

	err := WithDirectoryLock(context.Background(), lockPath, func(ctx context.Context) error {
		// Reentrant in same context chain succeeds.
		if err := WithDirectoryLock(ctx, lockPath, func(context.Context) error {
			return nil
		}); err != nil {
			return err
		}
		// Fresh context fails because lock is already held.
		if err := WithDirectoryLock(context.Background(), lockPath, func(context.Context) error {
			return nil
		}); err == nil {
			t.Fatal("expected contention error from second unnested caller")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithDirectoryLock failed: %v", err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock directory was not cleaned up: %v", err)
	}
}

func TestStateV1UpgradeAndV2Validation(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	res := ir.Resource{Kind: ir.KindPackage, Manager: ir.ManagerMise, Name: "node", Version: "22", LockedVersion: "22.14.0"}
	id := ir.ResourceID(res)

	// Simulate a TS v1 state file with a v1 fingerprint (e.g. localeCompare sorted).
	v1 := WorkstationState{
		Version: 1,
		Machine: "devbox",
		Resources: map[string]StateEntry{
			id: {
				ID:               id,
				Fingerprint:      "legacy-v1-fingerprint",
				Owned:            true,
				Resource:         res,
				InstalledVersion: "22.14.0",
			},
		},
	}
	raw, _ := json.MarshalIndent(v1, "", "  ")
	if err := os.WriteFile(statePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := ReadState(statePath, "devbox")
	if err != nil {
		t.Fatalf("ReadState v1 failed: %v", err)
	}
	if loaded.Version != StateVersion {
		t.Fatalf("expected upgraded version %d, got %d", StateVersion, loaded.Version)
	}
	wantFP, _ := ir.Fingerprint(res)
	if loaded.Resources[id].Fingerprint != wantFP {
		t.Fatalf("fingerprint not upgraded to v2 canonical: got %q want %q", loaded.Resources[id].Fingerprint, wantFP)
	}

	if err := WriteState(statePath, loaded); err != nil {
		t.Fatalf("WriteState failed: %v", err)
	}
	// Corrupt v2 fingerprint must now fail validation.
	loaded.Resources[id] = StateEntry{
		ID:          id,
		Fingerprint: "tampered",
		Owned:       true,
		Resource:    res,
	}
	if err := WriteState(statePath, loaded); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadState(statePath, "devbox"); err == nil {
		t.Fatal("expected v2 fingerprint mismatch error")
	}
}

func TestLockConfigMiseSubstitutionAndFrozen(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "workstation.ws")
	cfg := testConfig(home, dir)

	queries := 0
	resolver := func(ctx context.Context, res ir.Resource) (string, error) {
		queries++
		return "22.14.0", nil
	}

	res, err := LockConfig(context.Background(), cfgPath, cfg, resolver, LockOptions{})
	if err != nil {
		t.Fatalf("LockConfig failed: %v", err)
	}
	if !res.Changed || queries != 1 {
		t.Fatalf("expected changed=true queries=1, got changed=%v queries=%d", res.Changed, queries)
	}
	if res.Config.Resources[0].LockedVersion != "22.14.0" {
		t.Fatalf("expected lockedVersion 22.14.0, got %q", res.Config.Resources[0].LockedVersion)
	}
	miseTools := res.Config.Resources[1].Value.(map[string]any)["tools"].(map[string]any)
	if miseTools["node"] != "22.14.0" {
		t.Fatalf("mise pin substitution failed: %+v", miseTools)
	}

	// Second frozen run must reuse lock without querying.
	res2, err := LockConfig(context.Background(), cfgPath, cfg, resolver, LockOptions{Frozen: true})
	if err != nil {
		t.Fatalf("frozen LockConfig failed: %v", err)
	}
	if res2.Changed || queries != 1 {
		t.Fatalf("frozen run should not change or query: changed=%v queries=%d", res2.Changed, queries)
	}

	// Selective refresh unknown ID fails before querying.
	if _, err := LockConfig(context.Background(), cfgPath, cfg, resolver, LockOptions{RefreshIDs: []string{"package:mise:missing"}}); err == nil {
		t.Fatal("expected unknown refresh ID error")
	}
}

func TestManifestRoundTrip(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	cfg := testConfig(home, dir)
	cfg.Resources[0].LockedVersion = "22.14.0"
	cfg.Resources = append(cfg.Resources, ir.Resource{
		Kind: ir.KindProvision,
		Name: "tap:example",
		Operation: &ir.ProvisionOperation{
			Type: "brew-tap",
			Tap:  "example/tap",
		},
	})
	path := ManifestPath(cfg)
	if err := WriteManifest(path, cfg); err != nil {
		t.Fatalf("WriteManifest failed: %v", err)
	}
	loaded, err := ReadManifest(path)
	if err != nil {
		t.Fatalf("ReadManifest failed: %v", err)
	}
	if len(loaded.Resources) != len(cfg.Resources) {
		t.Fatalf("resource count mismatch: got %d want %d", len(loaded.Resources), len(cfg.Resources))
	}
	if loaded.Resources[2].Operation == nil || loaded.Resources[2].Operation.Tap != "example/tap" {
		t.Fatalf("provision round-trip failed: %+v", loaded.Resources[2])
	}
}

func TestClaimsAndMigrateState(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	oldCfg := testConfig(home, dir)
	oldCfg.StateFile = ir.DefaultStateFile("", filepath.Join(dir, "workstation.config.ts"), "devbox", home)
	newCfg := testConfig(home, dir)
	newCfg.StateFile = ir.DefaultStateFile("", filepath.Join(dir, "workstation.ws"), "devbox", home)

	if err := ClaimResources(oldCfg); err != nil {
		t.Fatalf("ClaimResources failed: %v", err)
	}
	// New config should collide before migration.
	if err := ClaimResources(newCfg); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("expected claim collision before migration, got: %v", err)
	}

	// Write a v1 state + history snapshot under oldCfg.
	res := oldCfg.Resources[0]
	id := ir.ResourceID(res)
	v1 := WorkstationState{
		Version: 1,
		Machine: "devbox",
		Resources: map[string]StateEntry{
			id: {ID: id, Fingerprint: "old-fp", Owned: true, Resource: res, InstalledVersion: "22.14.0"},
		},
	}
	raw, _ := json.Marshal(v1)
	if err := os.MkdirAll(filepath.Join(filepath.Dir(oldCfg.StateFile), "history"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldCfg.StateFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(oldCfg.StateFile), "history", "2026-01-01T00-00-00Z.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	mig, err := MigrateState(context.Background(), MigrateStateOptions{
		FromStateFile: oldCfg.StateFile,
		ToConfig:      newCfg,
	})
	if err != nil {
		t.Fatalf("MigrateState failed: %v", err)
	}
	if mig.ResourcesMigrated != 1 || mig.ClaimsUpdated != 2 || mig.HistoryCopied != 1 {
		t.Fatalf("unexpected migration counts: %+v", mig)
	}
	// Now newCfg can claim without collision!
	if err := ClaimResources(newCfg); err != nil {
		t.Fatalf("ClaimResources after migration failed: %v", err)
	}
}

func TestLockPersistsAndReadsRemoteFiles(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	cfg := testConfig(home, dir)
	cfg.RemoteFiles = []ir.RemoteFile{
		{
			URI:    "github:dovocode/profiles/base.ws@v1.0.0",
			SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
	}

	cfgPath := filepath.Join(dir, "workstation.ws")
	res, err := LockConfig(context.Background(), cfgPath, cfg, func(_ context.Context, _ ir.Resource) (string, error) {
		return "22.14.0", nil
	}, LockOptions{})
	if err != nil {
		t.Fatalf("LockConfig with remote files failed: %v", err)
	}
	pins, err := ReadLockedRemotes(res.Path)
	if err != nil {
		t.Fatalf("ReadLockedRemotes failed: %v", err)
	}
	if pins["github:dovocode/profiles/base.ws@v1.0.0"] != cfg.RemoteFiles[0].SHA256 {
		t.Fatalf("unexpected locked remote pins: %+v", pins)
	}

	// Remote entry point gets a deterministic lock path under home state dir.
	remoteEntry := "github:dovocode/profiles/workstation.ws@v1.0.0"
	remoteLockPath := LockPathForConfig(remoteEntry, "devbox", home)
	if !strings.HasPrefix(remoteLockPath, filepath.Join(home, ".local", "state", "workstation", "configs")) {
		t.Fatalf("unexpected remote lock path: %q", remoteLockPath)
	}
}
