package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/dovocode/workstation/internal/ir"
)

// ReadState loads validated ownership state, returning an empty v2 state if missing.
// Supports reading v1 state files written by the TypeScript CLI and upgrades their
// fingerprints in-memory to v2 canonical UTF-8 byte-order JSON.
func ReadState(path, machine string) (WorkstationState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return WorkstationState{
				Version:   StateVersion,
				Machine:   machine,
				Resources: map[string]StateEntry{},
			}, nil
		}
		return WorkstationState{}, err
	}

	var st WorkstationState
	if err := json.Unmarshal(raw, &st); err != nil {
		return WorkstationState{}, fmt.Errorf("unsupported or invalid state file: %s: %w", path, err)
	}
	if st.Version != 1 && st.Version != StateVersion {
		return WorkstationState{}, fmt.Errorf("unsupported or invalid state file: %s (version %d)", path, st.Version)
	}
	if st.Machine == "" {
		return WorkstationState{}, fmt.Errorf("unsupported or invalid state file: %s (missing machine)", path)
	}
	if st.Machine != machine {
		return WorkstationState{}, fmt.Errorf("state belongs to machine %s, but configuration selected %s", st.Machine, machine)
	}
	if st.Resources == nil {
		return WorkstationState{}, fmt.Errorf("unsupported or invalid state file: %s (missing resources)", path)
	}

	isV1 := st.Version == 1
	upgraded := make(map[string]StateEntry, len(st.Resources))
	for id, entry := range st.Resources {
		if err := validateStateEntry(id, entry, isV1); err != nil {
			return WorkstationState{}, fmt.Errorf("unsupported or invalid state file: %s: %w", path, err)
		}
		if isV1 {
			fp, err := ir.Fingerprint(entry.Resource)
			if err != nil {
				return WorkstationState{}, fmt.Errorf("recompute fingerprint for %s: %w", id, err)
			}
			entry.Fingerprint = fp
		}
		upgraded[id] = entry
	}
	st.Version = StateVersion
	st.Resources = upgraded
	return st, nil
}

// WriteState checkpoints ownership and backups atomically with mode 0o600.
func WriteState(path string, state WorkstationState) error {
	if state.Version == 0 {
		state.Version = StateVersion
	}
	if state.Resources == nil {
		state.Resources = map[string]StateEntry{}
	}
	data, err := marshalJSONPretty(state)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o600)
}

func validateStateEntry(key string, entry StateEntry, allowV1Fingerprint bool) error {
	if entry.ID != key {
		return fmt.Errorf("state entry key %q does not match id %q", key, entry.ID)
	}
	if entry.Fingerprint == "" {
		return fmt.Errorf("state entry %q missing fingerprint", key)
	}
	if entry.OriginalFile != nil {
		if err := validateOriginalFile(*entry.OriginalFile); err != nil {
			return fmt.Errorf("state entry %q: %w", key, err)
		}
	}
	if err := validateStoredResource(entry.Resource); err != nil {
		return fmt.Errorf("state entry %q: %w", key, err)
	}
	if gotID := ir.ResourceID(entry.Resource); gotID != key {
		return fmt.Errorf("state entry %q resource ID mismatch (got %q)", key, gotID)
	}
	if !allowV1Fingerprint {
		fp, err := ir.Fingerprint(entry.Resource)
		if err != nil {
			return fmt.Errorf("state entry %q fingerprint error: %w", key, err)
		}
		if fp != entry.Fingerprint {
			return fmt.Errorf("state entry %q fingerprint mismatch", key)
		}
	}
	return nil
}

func validateOriginalFile(orig OriginalFile) error {
	switch orig.Kind {
	case "symlink":
		if orig.Target == "" {
			return fmt.Errorf("symlink backup missing target")
		}
		return nil
	case "file":
		if orig.Mode < 0 || orig.Mode > 0o777 {
			return fmt.Errorf("invalid backup file mode %o", orig.Mode)
		}
		return nil
	default:
		return fmt.Errorf("invalid originalFile kind %q", orig.Kind)
	}
}

func validateStoredResource(res ir.Resource) error {
	switch res.Kind {
	case ir.KindPackage:
		if res.Manager == "" || res.Manager == ir.ManagerSystem {
			return fmt.Errorf("invalid stored package manager %q", res.Manager)
		}
		if !ir.ValidPackageName(res.Manager, res.Name) {
			return fmt.Errorf("invalid stored %s package name %q", res.Manager, res.Name)
		}
		if res.Ownership != "" && res.Ownership != ir.OwnershipAdopt && res.Ownership != ir.OwnershipOwn {
			return fmt.Errorf("invalid package ownership %q", res.Ownership)
		}
		if res.Manager == ir.ManagerMas && res.LockedVersion != "" {
			return fmt.Errorf("mas does not support version pins")
		}
		if res.Flatpak != nil && res.Manager != ir.ManagerFlatpak {
			return fmt.Errorf("flatpak options only allowed for flatpak packages")
		}
		if res.Upgrade != nil && res.Manager != ir.ManagerBrewCask {
			return fmt.Errorf("upgrade options only allowed for brew-cask packages")
		}
		return nil
	case ir.KindSymlink:
		if res.Source == "" || res.Target == "" {
			return fmt.Errorf("symlink missing source or target")
		}
		return nil
	case ir.KindLaunchAgent:
		if res.Label == "" || res.Program == "" {
			return fmt.Errorf("launch-agent missing label or program")
		}
		return nil
	case ir.KindGeneratedFile:
		if res.Target == "" {
			return fmt.Errorf("generated-file missing target")
		}
		if !isValidFormat(res.Format) {
			return fmt.Errorf("invalid generated-file format %q", res.Format)
		}
		if !isValidIfExists(res.IfExists) {
			return fmt.Errorf("invalid generated-file ifExists %q", res.IfExists)
		}
		if res.IfExists == ir.IfExistsMerge && res.Format != ir.FormatDotenv && res.Format != ir.FormatJSON && res.Format != ir.FormatTOML {
			return fmt.Errorf("merge policy requires dotenv, json, or toml format")
		}
		if res.RenderedContent != nil && res.Format != ir.FormatJSONC {
			return fmt.Errorf("renderedContent requires jsonc format")
		}
		if res.MiseSelectors != nil && res.Format != ir.FormatTOML {
			return fmt.Errorf("miseSelectors requires toml format")
		}
		if res.Mode != nil && (*res.Mode < 0 || *res.Mode > 0o777) {
			return fmt.Errorf("invalid generated-file mode %o", *res.Mode)
		}
		return nil
	case ir.KindCustomTool:
		if res.Name == "" || res.Source == "" || res.Target == "" || res.Build == nil || res.Build.Command == "" {
			return fmt.Errorf("invalid custom-tool resource")
		}
		return nil
	case ir.KindSystemdService:
		if res.Name == "" || res.Program == "" || (res.Scope != ir.SystemdUser && res.Scope != ir.SystemdSystem) {
			return fmt.Errorf("invalid systemd-service resource")
		}
		return nil
	case ir.KindProvision:
		if res.Name == "" || res.Operation == nil || res.Operation.Type == "" {
			return fmt.Errorf("invalid provision resource")
		}
		return nil
	case ir.KindExtension:
		if res.Extension == "" || res.ExtensionType == "" || res.Name == "" {
			return fmt.Errorf("invalid extension resource")
		}
		return nil
	case ir.KindDownload:
		if res.Name == "" || res.Source == "" || res.Target == "" {
			return fmt.Errorf("invalid download resource")
		}
		return nil
	case ir.KindGitRepo:
		if res.Name == "" || res.URL == "" || res.Target == "" {
			return fmt.Errorf("invalid git-repo resource")
		}
		return nil
	case ir.KindEditorExtension:
		if res.Editor == "" || res.Name == "" {
			return fmt.Errorf("invalid editor-extension resource")
		}
		return nil
	default:
		return fmt.Errorf("unknown resource kind %q", res.Kind)
	}
}

func isValidFormat(f ir.StructuredFormat) bool {
	switch f {
	case ir.FormatTOML, ir.FormatYAML, ir.FormatJSON, ir.FormatJSONC, ir.FormatZsh, ir.FormatBash, ir.FormatSh, ir.FormatDotenv, ir.FormatText:
		return true
	default:
		return false
	}
}

func isValidIfExists(p ir.IfExistsPolicy) bool {
	switch p {
	case ir.IfExistsUpdate, ir.IfExistsOverwrite, ir.IfExistsIgnore, ir.IfExistsInject, ir.IfExistsMerge:
		return true
	default:
		return false
	}
}
