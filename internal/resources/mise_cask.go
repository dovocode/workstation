package resources

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/dovocode/workstation/internal/ir"
)

// MiseCaskLink records one verified symlink created by mise's cask backend.
type MiseCaskLink struct {
	Path   string
	Target string
}

// MiseCask describes a verified mise-installed Homebrew cask ready for safe migration.
type MiseCask struct {
	Path    string
	Version string
	Apps    []string
	Fonts   []string
	Links   []MiseCaskLink
}

type miseCaskReceipt struct {
	SchemaVersion     int      `toml:"schema_version"`
	Version           string   `toml:"version"`
	Apps              []string `toml:"apps"`
	Fonts             []string `toml:"fonts"`
	Binaries          []string `toml:"binaries"`
	Completions       []string `toml:"completions"`
	FlightDirectories []string `toml:"flight_directories"`
	Generic           []string `toml:"generic"`
	PkgIDs            []string `toml:"pkg_ids"`
}

var fontExtRe = regexp.MustCompile(`(?i)\.(ttf|otf|ttc|dfont)$`)

// InspectMiseCask recognizes one app/font/binary mise cask installation without trusting arbitrary receipt paths.
func InspectMiseCask(ctx context.Context, res ir.Resource, runner Runner) (*MiseCask, error) {
	out, err := RequireSuccess(ctx, runner, "brew", []string{"--caskroom", res.Name}, RunOptions{})
	if err != nil {
		return nil, err
	}
	caskPath := strings.TrimSpace(out.Stdout)
	nameParts := strings.Split(res.Name, "/")
	expectedBase := nameParts[len(nameParts)-1]
	if !filepath.IsAbs(caskPath) || filepath.Base(caskPath) != expectedBase || filepath.Dir(caskPath) == caskPath {
		return nil, fmt.Errorf("homebrew returned an invalid cask directory for %s", res.Name)
	}

	info, err := os.Lstat(caskPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(caskPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		return nil, nil
	}
	version := entries[0].Name()
	receiptPath := filepath.Join(caskPath, version, ".mise-cask.toml")
	receiptInfo, err := os.Lstat(receiptPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !receiptInfo.Mode().IsRegular() {
		return nil, nil
	}

	rawReceipt, err := os.ReadFile(receiptPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var receipt miseCaskReceipt
	md, err := toml.Decode(string(rawReceipt), &receipt)
	if err != nil {
		return nil, err
	}
	if !isSupportedMiseReceipt(md, receipt, version) {
		return nil, nil
	}
	apps, ok, err := inspectMiseApps(caskPath, version, receipt.Apps)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	fonts, ok, err := inspectMiseFonts(caskPath, version, receipt.Fonts)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	allLinks := append(append([]string(nil), receipt.Binaries...), receipt.Completions...)
	links, ok, err := inspectMiseLinks(caskPath, version, apps, allLinks)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !ok {
		return nil, nil
	}

	return &MiseCask{
		Path:    caskPath,
		Version: version,
		Apps:    dedupeStrings(apps),
		Fonts:   dedupeStrings(fonts),
		Links:   links,
	}, nil
}

// MigrateMiseCask backs up mise staging and artifacts, then installs via Homebrew with rollback on failure.
func MigrateMiseCask(ctx context.Context, res ir.Resource, mise *MiseCask, runner Runner) error {
	parentOutsideCaskroom := filepath.Dir(filepath.Dir(mise.Path))
	backup, err := os.MkdirTemp(parentOutsideCaskroom, fmt.Sprintf(".workstation-mise-%s-", filepath.Base(mise.Path)))
	if err != nil {
		return err
	}
	runner.Report(fmt.Sprintf("Migrating %s from mise to Homebrew; backups: %s", res.Name, backup))

	for i, app := range mise.Apps {
		if _, err := RequireSuccess(ctx, runner, "/usr/bin/ditto", []string{app, filepath.Join(backup, fmt.Sprintf("app-%d.app", i))}, RunOptions{StreamOutput: true}); err != nil {
			return err
		}
	}
	for i, font := range mise.Fonts {
		if _, err := RequireSuccess(ctx, runner, "/usr/bin/ditto", []string{font, filepath.Join(backup, fmt.Sprintf("font-%d", i))}, RunOptions{StreamOutput: true}); err != nil {
			return err
		}
	}
	if err := os.Rename(mise.Path, filepath.Join(backup, "original-cask")); err != nil {
		return err
	}

	installFlag := "--force"
	if res.LockedVersion == mise.Version {
		installFlag = "--adopt"
	}
	var migErr error
	if _, err := RequireSuccess(ctx, runner, "brew", []string{"install", "--cask", installFlag, res.Name}, RunOptions{
		StreamOutput: true,
		Environment:  map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1"},
	}); err != nil {
		migErr = err
	} else {
		installed, err := ReadInstalledBrewVersion(ctx, res, runner)
		if err != nil {
			migErr = err
		} else if installed == "" || (res.LockedVersion != "" && installed != res.LockedVersion) {
			expected := res.LockedVersion
			if expected == "" {
				expected = "an installed version"
			}
			reported := installed
			if reported == "" {
				reported = "no installed version"
			}
			migErr = fmt.Errorf("homebrew migration expected %s; reported %s", expected, reported)
		}
	}

	if migErr != nil {
		if restoreErr := restoreMiseMigration(ctx, mise, backup, runner); restoreErr != nil {
			return fmt.Errorf("migration and recovery failed for %s (backups: %s): %w; restore error: %v", res.Name, backup, migErr, restoreErr)
		}
		return fmt.Errorf("migration failed for %s: %w. Mise staging restored; artifact backups: %s", res.Name, migErr, backup)
	}

	runner.Report(fmt.Sprintf("Migrated %s from mise to Homebrew. Backups: %s. Remove brew-cask:%s from your mise configuration; do not run mise uninstall for this cask.", res.Name, backup, res.Name))
	return nil
}

func isSupportedMiseReceipt(md toml.MetaData, receipt miseCaskReceipt, version string) bool {
	if receipt.SchemaVersion != 3 || receipt.Version != version {
		return false
	}
	requiredKeys := []string{"apps", "fonts", "binaries", "completions", "flight_directories", "generic", "pkg_ids"}
	for _, k := range requiredKeys {
		if !md.IsDefined(k) {
			return false
		}
	}
	if len(receipt.Apps)+len(receipt.Fonts)+len(receipt.Binaries) == 0 {
		return false
	}
	return len(receipt.FlightDirectories) == 0 && len(receipt.Generic) == 0 && len(receipt.PkgIDs) == 0
}

func inspectMiseApps(caskPath, version string, values []string) ([]string, bool, error) {
	apps := make([]string, 0, len(values))
	caskroomPrefix := filepath.Dir(caskPath) + string(os.PathSeparator)
	for _, app := range values {
		if !filepath.IsAbs(app) || !strings.HasSuffix(app, ".app") || filepath.Clean(app) != app {
			return nil, false, nil
		}
		if strings.HasPrefix(app, caskroomPrefix) {
			return nil, false, nil
		}
		staged := filepath.Join(caskPath, version, filepath.Base(app))
		stagedInfo, err := os.Lstat(staged)
		if err != nil {
			return nil, false, err
		}
		if stagedInfo.Mode()&os.ModeSymlink == 0 {
			return nil, false, nil
		}
		stagedReal, err := filepath.EvalSymlinks(staged)
		if err != nil {
			return nil, false, err
		}
		appReal, err := filepath.EvalSymlinks(app)
		if err != nil {
			return nil, false, err
		}
		appInfo, err := os.Lstat(app)
		if err != nil {
			return nil, false, err
		}
		if stagedReal != appReal || !appInfo.IsDir() {
			return nil, false, nil
		}
		apps = append(apps, app)
	}
	return apps, true, nil
}

func inspectMiseFonts(caskPath, version string, values []string) ([]string, bool, error) {
	fonts := make([]string, 0, len(values))
	caskroomPrefix := filepath.Dir(caskPath) + string(os.PathSeparator)
	for _, font := range values {
		if !filepath.IsAbs(font) || filepath.Clean(font) != font || !fontExtRe.MatchString(font) ||
			!strings.HasSuffix(filepath.Dir(font), "/Library/Fonts") || strings.HasPrefix(font, caskroomPrefix) {
			return nil, false, nil
		}
		fontInfo, err := os.Lstat(font)
		if err != nil {
			return nil, false, err
		}
		if !fontInfo.Mode().IsRegular() {
			return nil, false, nil
		}
		staged := filepath.Join(caskPath, version, filepath.Base(font))
		stagedInfo, err := os.Lstat(staged)
		if err != nil {
			return nil, false, err
		}
		if !stagedInfo.Mode().IsRegular() {
			return nil, false, nil
		}
		b1, err := os.ReadFile(staged)
		if err != nil {
			return nil, false, err
		}
		b2, err := os.ReadFile(font)
		if err != nil {
			return nil, false, err
		}
		if !bytes.Equal(b1, b2) {
			return nil, false, nil
		}
		fonts = append(fonts, font)
	}
	return fonts, true, nil
}

func inspectMiseLinks(caskPath, version string, apps, values []string) ([]MiseCaskLink, bool, error) {
	links := make([]MiseCaskLink, 0, len(values))
	stageReal, err := filepath.EvalSymlinks(filepath.Join(caskPath, version))
	if err != nil {
		return nil, false, err
	}
	roots := []string{stageReal}
	for _, app := range apps {
		appReal, err := filepath.EvalSymlinks(app)
		if err != nil {
			return nil, false, err
		}
		roots = append(roots, appReal)
	}
	stagePrefix := filepath.Join(caskPath, version) + string(os.PathSeparator)
	caskPrefix := caskPath + string(os.PathSeparator)

	for _, linkPath := range values {
		if !filepath.IsAbs(linkPath) || filepath.Clean(linkPath) != linkPath || strings.HasPrefix(linkPath, caskPrefix) {
			return nil, false, nil
		}
		info, err := os.Lstat(linkPath)
		if err != nil {
			return nil, false, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return nil, false, nil
		}
		target, err := os.Readlink(linkPath)
		if err != nil {
			return nil, false, err
		}
		resolvedTarget := target
		if !filepath.IsAbs(resolvedTarget) {
			resolvedTarget = filepath.Clean(filepath.Join(filepath.Dir(linkPath), target))
		}
		if !strings.HasPrefix(resolvedTarget, stagePrefix) {
			return nil, false, nil
		}
		dest, err := filepath.EvalSymlinks(linkPath)
		if err != nil {
			return nil, false, err
		}
		rooted := false
		for _, root := range roots {
			if strings.HasPrefix(dest, root+string(os.PathSeparator)) {
				rooted = true
				break
			}
		}
		if !rooted {
			return nil, false, nil
		}
		links = append(links, MiseCaskLink{Path: linkPath, Target: target})
	}
	return links, true, nil
}

func restoreMiseMigration(ctx context.Context, mise *MiseCask, backup string, runner Runner) error {
	if err := os.Rename(mise.Path, filepath.Join(backup, "failed-cask")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(filepath.Join(backup, "original-cask"), mise.Path); err != nil {
		return err
	}
	for i, link := range mise.Links {
		if err := restoreMiseLink(mise, backup, i, link); err != nil {
			return err
		}
	}
	for i, app := range mise.Apps {
		if err := restoreMissingArtifact(ctx, filepath.Join(backup, fmt.Sprintf("app-%d.app", i)), app, runner); err != nil {
			return err
		}
	}
	for i, font := range mise.Fonts {
		if err := restoreMissingArtifact(ctx, filepath.Join(backup, fmt.Sprintf("font-%d", i)), font, runner); err != nil {
			return err
		}
	}
	return nil
}

func restoreMiseLink(mise *MiseCask, backup string, index int, link MiseCaskLink) error {
	info, err := os.Lstat(link.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.Symlink(link.Target, link.Path)
		}
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	current, err := os.Readlink(link.Path)
	if err != nil {
		return err
	}
	dest := current
	if !filepath.IsAbs(dest) {
		dest = filepath.Clean(filepath.Join(filepath.Dir(link.Path), current))
	}
	roots := append([]string{mise.Path}, mise.Apps...)
	inRoot := false
	for _, root := range roots {
		if strings.HasPrefix(dest, root+string(os.PathSeparator)) {
			inRoot = true
			break
		}
	}
	if current != link.Target && inRoot {
		if err := os.Rename(link.Path, filepath.Join(backup, fmt.Sprintf("failed-link-%d", index))); err != nil {
			return err
		}
		return os.Symlink(link.Target, link.Path)
	}
	return nil
}

func restoreMissingArtifact(ctx context.Context, backup, target string, runner Runner) error {
	if _, err := os.Lstat(target); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err := RequireSuccess(ctx, runner, "/usr/bin/ditto", []string{backup, target}, RunOptions{StreamOutput: true})
	return err
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
