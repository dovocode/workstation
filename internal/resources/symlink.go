package resources

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dovocode/workstation/internal/ir"
)

// InspectSymlink compares the link destination and verifies that a matching link resolves.
func InspectSymlink(res ir.Resource) (Inspection, error) {
	info, err := os.Lstat(res.Target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Inspection{Present: false, Matches: false}, nil
		}
		return Inspection{}, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return Inspection{
			Present:  true,
			Matches:  false,
			Conflict: fmt.Sprintf("%s exists and is not a symbolic link", res.Target),
		}, nil
	}
	rawLink, err := os.Readlink(res.Target)
	if err != nil {
		return Inspection{}, err
	}
	actual := rawLink
	if !filepath.IsAbs(actual) {
		actual = filepath.Clean(filepath.Join(filepath.Dir(res.Target), rawLink))
	} else {
		actual = filepath.Clean(actual)
	}
	matches := false
	if actual == filepath.Clean(res.Source) {
		if _, err := os.Stat(res.Target); err == nil {
			matches = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return Inspection{}, err
		}
	}
	return Inspection{Present: true, Matches: matches}, nil
}

// InstallSymlink creates missing links or atomically replaces differing links.
func InstallSymlink(res ir.Resource) error {
	insp, err := InspectSymlink(res)
	if err != nil {
		return err
	}
	if insp.Conflict != "" {
		return fmt.Errorf("%s", insp.Conflict)
	}
	if insp.Matches {
		return nil
	}
	if _, err := os.Lstat(res.Source); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("symlink source does not exist: %s", res.Source)
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(res.Target), 0o755); err != nil {
		return err
	}
	if !insp.Present {
		return os.Symlink(res.Source, res.Target)
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(res.Target), ".workstation-symlink-")
	if err != nil {
		return err
	}
	replacement := filepath.Join(tmpDir, "link")
	defer func() {
		_ = os.Remove(replacement)
		_ = os.Remove(tmpDir)
	}()
	if err := os.Symlink(res.Source, replacement); err != nil {
		return err
	}
	current, err := InspectSymlink(res)
	if err != nil {
		return err
	}
	if current.Conflict != "" {
		return fmt.Errorf("%s", current.Conflict)
	}
	return os.Rename(replacement, res.Target)
}

// RemoveSymlink unlinks a managed symlink only when its destination still matches.
func RemoveSymlink(res ir.Resource) error {
	insp, err := InspectSymlink(res)
	if err != nil {
		return err
	}
	if !insp.Present {
		return nil
	}
	if !insp.Matches {
		detail := insp.Conflict
		if detail == "" {
			detail = res.Target
		}
		return fmt.Errorf("refusing to remove changed symlink: %s", detail)
	}
	return os.Remove(res.Target)
}
