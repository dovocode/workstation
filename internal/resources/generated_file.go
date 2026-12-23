package resources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/BurntSushi/toml"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/render"
	"github.com/dovocode/workstation/internal/secrets"
)

func resolveFileResource(ctx context.Context, res ir.Resource) (ir.Resource, error) {
	if !res.HasSecrets && !secrets.ContainsAny(res.Value) && !secrets.ContainsAny(res.MergeDefaults) {
		return res, nil
	}
	resolvedVal, err := secrets.ResolveValue(ctx, res.Value)
	if err != nil {
		return ir.Resource{}, err
	}
	copied := res
	copied.Value = resolvedVal
	if len(res.MergeDefaults) > 0 {
		resolvedDefs, err := secrets.ResolveValue(ctx, res.MergeDefaults)
		if err != nil {
			return ir.Resource{}, err
		}
		if dm, ok := resolvedDefs.(map[string]any); ok {
			copied.MergeDefaults = dm
		}
	}
	return copied, nil
}

func sha256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func desiredFileMode(res ir.Resource, defaultMode os.FileMode) (os.FileMode, error) {
	mode := defaultMode
	if res.HasSecrets {
		mode = 0o600
	}
	if res.Mode != nil {
		mode = os.FileMode(*res.Mode)
	}
	if res.HasSecrets && mode&0o077 != 0 {
		return 0, fmt.Errorf("refusing to write secret-bearing file %s with mode %04o (must not be group- or world-readable)", res.Target, mode)
	}
	return mode, nil
}

// InspectGeneratedFile compares rendered content and permissions while respecting ifExists policy.
func InspectGeneratedFile(ctx context.Context, res ir.Resource) (Inspection, error) {
	info, err := os.Lstat(res.Target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && res.IfExists != ir.IfExistsInject {
			return Inspection{Present: false, Matches: false}, nil
		}
		return Inspection{}, err
	}
	if res.IfExists == ir.IfExistsMerge {
		if res.Format == ir.FormatJSON || res.Format == ir.FormatTOML {
			return inspectStructuredMergeFile(ctx, res, info)
		}
		return inspectDotenvFile(ctx, res, info)
	}
	if res.IfExists == ir.IfExistsInject {
		return inspectInjectedFile(res, info)
	}
	if !info.Mode().IsRegular() {
		return inspectNonFile(res, info), nil
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return Inspection{}, err
	}
	onDiskHash := sha256Bytes(raw)
	wantMode, err := desiredFileMode(res, 0o644)
	if err != nil {
		return Inspection{}, err
	}
	if res.HasSecrets && secrets.NoSecrets(ctx) {
		return Inspection{
			Present:       true,
			Matches:       info.Mode().Perm() == wantMode,
			InstalledHash: onDiskHash,
		}, nil
	}
	resolvedRes, err := resolveFileResource(ctx, res)
	if err != nil {
		return Inspection{}, err
	}
	rendered, err := render.GeneratedFile(resolvedRes)
	if err != nil {
		return Inspection{}, err
	}
	contentMatches := onDiskHash == sha256Bytes([]byte(rendered))
	if !contentMatches {
		contentMatches = structuredContentEqual(res.Format, raw, []byte(rendered))
	}
	matches := contentMatches && (info.Mode().Perm() == wantMode)
	if matches || res.IfExists == ir.IfExistsIgnore {
		return Inspection{Present: true, Matches: true, InstalledHash: onDiskHash}, nil
	}
	conflict := ""
	if res.IfExists == ir.IfExistsUpdate {
		conflict = fmt.Sprintf("%s exists with different content", res.Target)
	}
	return Inspection{Present: true, Matches: false, InstalledHash: onDiskHash, Conflict: conflict}, nil
}

// structuredContentEqual compares parsed JSON or TOML documents when raw byte
// hashes differ only because of key ordering (for example, files originally
// rendered by the TypeScript CLI versus Go's sorted encoders).
func structuredContentEqual(format ir.StructuredFormat, onDisk, desired []byte) bool {
	switch format {
	case ir.FormatJSON:
		var a, b any
		if err := json.Unmarshal(onDisk, &a); err != nil {
			return false
		}
		if err := json.Unmarshal(desired, &b); err != nil {
			return false
		}
		return reflect.DeepEqual(a, b)
	case ir.FormatTOML:
		var a, b map[string]any
		if _, err := toml.Decode(string(onDisk), &a); err != nil {
			return false
		}
		if _, err := toml.Decode(string(desired), &b); err != nil {
			return false
		}
		return reflect.DeepEqual(a, b)
	default:
		return false
	}
}

// InstallGeneratedFile writes generated content atomically after optional shell validation.
func InstallGeneratedFile(ctx context.Context, res ir.Resource, managed bool) error {
	insp, err := InspectGeneratedFile(ctx, res)
	if err != nil {
		return err
	}
	if insp.Matches {
		return nil
	}
	if res.IfExists == ir.IfExistsMerge {
		if res.Format == ir.FormatJSON || res.Format == ir.FormatTOML {
			return installStructuredMergeFile(ctx, res, insp)
		}
		return installDotenvFile(ctx, res, insp)
	}
	if res.IfExists == ir.IfExistsInject {
		return installInjectedFile(res)
	}
	if insp.Conflict != "" && !managed {
		return fmt.Errorf("%s", insp.Conflict)
	}
	if insp.Present && managed {
		info, err := os.Lstat(res.Target)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to replace changed managed file: %s", res.Target)
		}
	}
	mode, err := desiredFileMode(res, 0o644)
	if err != nil {
		return err
	}
	resolvedRes, err := resolveFileResource(ctx, res)
	if err != nil {
		return err
	}
	content, err := render.GeneratedFile(resolvedRes)
	if err != nil {
		return err
	}
	if err := render.ValidateShellContent(ctx, resolvedRes, content); err != nil {
		return err
	}
	return AtomicWrite(res.Target, content, mode)
}

// RemoveGeneratedFile removes unchanged managed content or restores the saved original file/symlink.
func RemoveGeneratedFile(ctx context.Context, res ir.Resource, original *persistence.OriginalFile, installedHash string) error {
	if res.IfExists == ir.IfExistsMerge {
		if res.Format == ir.FormatJSON || res.Format == ir.FormatTOML {
			return restoreStructuredMergeFile(res, original)
		}
		return restoreDotenvFile(ctx, res, original)
	}
	if res.IfExists == ir.IfExistsInject {
		return restoreInjectedFile(ctx, res, original)
	}
	if original != nil {
		restored, err := originalAlreadyRestored(res.Target, original)
		if err != nil {
			return err
		}
		if restored {
			return nil
		}
	}
	checkRes := res
	checkRes.IfExists = ir.IfExistsUpdate
	insp, err := InspectGeneratedFile(ctx, checkRes)
	if err != nil {
		return err
	}
	if insp.Present && !insp.Matches && (installedHash == "" || insp.InstalledHash != installedHash) {
		return fmt.Errorf("refusing to remove changed generated file: %s", res.Target)
	}
	if original != nil {
		if original.Kind == "file" {
			return AtomicWrite(res.Target, original.Content, os.FileMode(original.Mode))
		}
		tmp := fmt.Sprintf("%s.%d.tmp", res.Target, os.Getpid())
		if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		defer func() { _ = os.Remove(tmp) }()
		if err := os.Symlink(original.Target, tmp); err != nil {
			return err
		}
		return os.Rename(tmp, res.Target)
	}
	if insp.Present {
		return os.Remove(res.Target)
	}
	return nil
}

// BackupResource captures original bytes and mode or symlink target before replacement.
// Files containing secrets are never backed up into state or recovery history.
func BackupResource(res ir.Resource) (*persistence.OriginalFile, error) {
	if res.Kind == ir.KindGeneratedFile && (res.HasSecrets || len(res.MergePath) > 0) {
		return nil, nil
	}
	target := ""
	if res.Kind == ir.KindGeneratedFile {
		target = res.Target
	} else if res.Kind == ir.KindProvision && res.Operation != nil && res.Operation.Type == "copy-file" {
		target = res.Operation.Target
	}
	if target == "" {
		return nil, nil
	}
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		linkTarget, err := os.Readlink(target)
		if err != nil {
			return nil, err
		}
		return &persistence.OriginalFile{Kind: "symlink", Target: linkTarget}, nil
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cannot back up non-file target: %s", target)
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return nil, err
	}
	return &persistence.OriginalFile{
		Kind:    "file",
		Content: string(raw),
		Mode:    int(info.Mode().Perm()),
	}, nil
}

func inspectStructuredMergeFile(ctx context.Context, res ir.Resource, info os.FileInfo) (Inspection, error) {
	if !info.Mode().IsRegular() {
		return Inspection{}, fmt.Errorf("structured merge requires a regular file: %s", res.Target)
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return Inspection{}, err
	}
	onDiskHash := sha256Bytes(raw)
	modeOK := res.Mode == nil || info.Mode().Perm() == os.FileMode(*res.Mode)
	if res.HasSecrets && res.Mode == nil {
		modeOK = info.Mode().Perm()&0o077 == 0
	}
	if res.HasSecrets && secrets.NoSecrets(ctx) {
		return Inspection{Present: true, Matches: modeOK, InstalledHash: onDiskHash}, nil
	}
	resolvedRes, err := resolveFileResource(ctx, res)
	if err != nil {
		return Inspection{}, err
	}
	var merged string
	if len(res.MergePath) > 0 {
		merged, err = render.MergeStructuredPath(res.Format, string(raw), res.MergePath, resolvedRes.Value)
	} else {
		merged, err = render.MergeStructuredDocument(res.Format, string(raw), resolvedRes.Value, res.DeleteKeys, resolvedRes.MergeDefaults)
	}
	if err != nil {
		return Inspection{}, err
	}
	contentMatches := sha256Bytes(raw) == sha256Bytes([]byte(merged))
	if !contentMatches {
		contentMatches = structuredContentEqual(res.Format, raw, []byte(merged))
	}
	return Inspection{
		Present:       true,
		Matches:       contentMatches && modeOK,
		InstalledHash: onDiskHash,
	}, nil
}

func installStructuredMergeFile(ctx context.Context, res ir.Resource, insp Inspection) error {
	existing := ""
	defaultMode := os.FileMode(0o644)
	if insp.Present {
		info, err := os.Lstat(res.Target)
		if err != nil {
			return err
		}
		defaultMode = info.Mode().Perm()
		raw, err := os.ReadFile(res.Target)
		if err != nil {
			return err
		}
		existing = string(raw)
	}
	mode, err := desiredFileMode(res, defaultMode)
	if err != nil {
		return err
	}
	resolvedRes, err := resolveFileResource(ctx, res)
	if err != nil {
		return err
	}
	var merged string
	if len(res.MergePath) > 0 {
		merged, err = render.MergeStructuredPath(res.Format, existing, res.MergePath, resolvedRes.Value)
	} else {
		merged, err = render.MergeStructuredDocument(res.Format, existing, resolvedRes.Value, res.DeleteKeys, resolvedRes.MergeDefaults)
	}
	if err != nil {
		return err
	}
	return AtomicWrite(res.Target, merged, mode)
}

func restoreStructuredMergeFile(res ir.Resource, original *persistence.OriginalFile) error {
	info, err := os.Lstat(res.Target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return err
	}
	if len(res.MergePath) > 0 {
		updated, changed, err := render.RemoveStructuredPath(res.Format, string(raw), res.MergePath)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		return AtomicWrite(res.Target, updated, info.Mode().Perm())
	}
	origContent := ""
	if original != nil && original.Kind == "file" {
		origContent = original.Content
	}
	updated, changed, empty, err := render.RestoreStructuredDocument(res.Format, string(raw), origContent, res.Value, res.DeleteKeys)
	if err != nil {
		return err
	}
	if original == nil && empty {
		return os.Remove(res.Target)
	}
	if !changed {
		return nil
	}
	return AtomicWrite(res.Target, updated, info.Mode().Perm())
}

func inspectDotenvFile(ctx context.Context, res ir.Resource, info os.FileInfo) (Inspection, error) {
	if res.Format != ir.FormatDotenv || !info.Mode().IsRegular() {
		return Inspection{}, fmt.Errorf("dotenv merge requires a regular file: %s", res.Target)
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return Inspection{}, err
	}
	onDiskHash := sha256Bytes(raw)
	wantMode, err := desiredFileMode(res, 0o600)
	if err != nil {
		return Inspection{}, err
	}
	if res.HasSecrets && secrets.NoSecrets(ctx) {
		return Inspection{Present: true, Matches: info.Mode().Perm() == wantMode, InstalledHash: onDiskHash}, nil
	}
	resolvedRes, err := resolveFileResource(ctx, res)
	if err != nil {
		return Inspection{}, err
	}
	merged, err := render.MergeDotenv(string(raw), resolvedRes.Value)
	if err != nil {
		return Inspection{}, err
	}
	return Inspection{
		Present:       true,
		Matches:       sha256Bytes(raw) == sha256Bytes([]byte(merged)) && info.Mode().Perm() == wantMode,
		InstalledHash: onDiskHash,
	}, nil
}

func inspectInjectedFile(res ir.Resource, info os.FileInfo) (Inspection, error) {
	if !info.Mode().IsRegular() {
		return Inspection{}, fmt.Errorf("injection requires a regular file: %s", res.Target)
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return Inspection{}, err
	}
	injected, err := InjectContent(string(raw), res, nil)
	if err != nil {
		return Inspection{}, err
	}
	modeOK := res.Mode == nil || info.Mode().Perm() == os.FileMode(*res.Mode)
	return Inspection{Present: true, Matches: string(raw) == injected && modeOK}, nil
}

func installDotenvFile(ctx context.Context, res ir.Resource, insp Inspection) error {
	if res.Format != ir.FormatDotenv {
		return fmt.Errorf("merge is only supported for dotenv")
	}
	existing := ""
	if insp.Present {
		raw, err := os.ReadFile(res.Target)
		if err != nil {
			return err
		}
		existing = string(raw)
	}
	mode, err := desiredFileMode(res, 0o600)
	if err != nil {
		return err
	}
	resolvedRes, err := resolveFileResource(ctx, res)
	if err != nil {
		return err
	}
	merged, err := render.MergeDotenv(existing, resolvedRes.Value)
	if err != nil {
		return err
	}
	return AtomicWrite(res.Target, merged, mode)
}

func installInjectedFile(res ir.Resource) error {
	info, err := os.Lstat(res.Target)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("injection requires a regular file: %s", res.Target)
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return err
	}
	injected, err := InjectContent(string(raw), res, nil)
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if res.Mode != nil {
		mode = os.FileMode(*res.Mode)
	}
	return AtomicWrite(res.Target, injected, mode)
}

func restoreDotenvFile(ctx context.Context, res ir.Resource, original *persistence.OriginalFile) error {
	insp, err := InspectGeneratedFile(ctx, res)
	if err != nil {
		return err
	}
	if !insp.Present {
		return nil
	}
	if !insp.Matches {
		return fmt.Errorf("refusing to restore changed dotenv keys: %s", res.Target)
	}
	origContent := ""
	if original != nil {
		if original.Kind != "file" {
			return fmt.Errorf("dotenv original is not a regular file")
		}
		origContent = original.Content
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return err
	}
	info, err := os.Lstat(res.Target)
	if err != nil {
		return err
	}
	restored, err := render.RestoreDotenv(string(raw), origContent, res.Value)
	if err != nil {
		return err
	}
	return AtomicWrite(res.Target, restored, info.Mode().Perm())
}

func restoreInjectedFile(ctx context.Context, res ir.Resource, original *persistence.OriginalFile) error {
	insp, err := InspectGeneratedFile(ctx, res)
	if err != nil {
		return err
	}
	if !insp.Matches {
		return fmt.Errorf("refusing to remove changed injection: %s", res.Target)
	}
	if original == nil || original.Kind != "file" {
		return fmt.Errorf("missing original injection backup: %s", res.Target)
	}
	start, end, err := InjectionRange(original.Content, res)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(res.Target)
	if err != nil {
		return err
	}
	info, err := os.Lstat(res.Target)
	if err != nil {
		return err
	}
	prevSlice := original.Content[start:end]
	restored, err := InjectContent(string(raw), res, &prevSlice)
	if err != nil {
		return err
	}
	return AtomicWrite(res.Target, restored, info.Mode().Perm())
}

func inspectNonFile(res ir.Resource, info os.FileInfo) Inspection {
	if res.IfExists == ir.IfExistsIgnore {
		return Inspection{Present: true, Matches: true}
	}
	if res.IfExists == ir.IfExistsOverwrite && info.Mode()&os.ModeSymlink != 0 {
		return Inspection{Present: true, Matches: false}
	}
	return Inspection{Present: true, Matches: false, Conflict: fmt.Sprintf("%s is not a regular file", res.Target)}
}

func originalAlreadyRestored(target string, original *persistence.OriginalFile) (bool, error) {
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if original.Kind == "file" && info.Mode().IsRegular() {
		raw, err := os.ReadFile(target)
		if err != nil {
			return false, err
		}
		return string(raw) == original.Content, nil
	}
	if original.Kind == "symlink" && info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(target)
		if err != nil {
			return false, err
		}
		return filepath.Clean(link) == filepath.Clean(original.Target), nil
	}
	return false, nil
}
