package bootstrap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/ir"
)

func TestAddKnownToolPathsPlatformAndOrder(t *testing.T) {
	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatalf("mkdir .local/bin: %v", err)
	}
	linuxbrewHomeBin := filepath.Join(home, ".linuxbrew", "bin")
	if err := os.MkdirAll(linuxbrewHomeBin, 0o755); err != nil {
		t.Fatalf("mkdir .linuxbrew/bin: %v", err)
	}

	customBin := filepath.Join(t.TempDir(), "custom-bin")
	if err := os.MkdirAll(customBin, 0o755); err != nil {
		t.Fatalf("mkdir custom-bin: %v", err)
	}

	t.Run("darwin skips linuxbrew and preserves existing PATH order", func(t *testing.T) {
		t.Setenv("PATH", customBin)
		addKnownToolPaths(home, ir.PlatformDarwin)

		entries := filepath.SplitList(os.Getenv("PATH"))
		if len(entries) < 2 {
			t.Fatalf("expected custom and .local/bin in PATH, got %v", entries)
		}
		if entries[0] != customBin {
			t.Fatalf("expected existing PATH entry %q first, got %v", customBin, entries)
		}
		if entries[1] != localBin {
			t.Fatalf("expected existing candidate %q appended after existing PATH, got %v", localBin, entries)
		}
		for _, entry := range entries {
			if strings.Contains(entry, "linuxbrew") {
				t.Fatalf("darwin PATH must not contain linuxbrew path %q (full: %v)", entry, entries)
			}
			if strings.HasSuffix(entry, filepath.Join("mise", "shims")) {
				t.Fatalf("nonexistent candidate %q should not be added to PATH", entry)
			}
		}
	})

	t.Run("linux appends existing home linuxbrew bin", func(t *testing.T) {
		t.Setenv("PATH", customBin)
		addKnownToolPaths(home, ir.PlatformLinux)

		entries := filepath.SplitList(os.Getenv("PATH"))
		if entries[0] != customBin {
			t.Fatalf("expected existing PATH entry %q first, got %v", customBin, entries)
		}
		foundLocal := false
		foundLinuxbrew := false
		for _, entry := range entries {
			if entry == localBin {
				foundLocal = true
			}
			if entry == linuxbrewHomeBin {
				foundLinuxbrew = true
			}
		}
		if !foundLocal || !foundLinuxbrew {
			t.Fatalf("expected both %q and %q in linux PATH, got %v", localBin, linuxbrewHomeBin, entries)
		}
	})
}
