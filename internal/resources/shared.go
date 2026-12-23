package resources

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dovocode/workstation/internal/ir"
)

// Inspection represents the observed state of one live resource.
type Inspection struct {
	Present          bool
	Matches          bool
	InstalledVersion string
	InstalledHash    string
	Conflict         string
	Migration        string // e.g. "mise-cask"
}

// AtomicWrite writes content to a sibling temp file, sets permissions, and renames it into place.
func AtomicWrite(path, content string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, []byte(content), mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// RequireSuccess executes command and returns an error with command context on nonzero exit.
func RequireSuccess(ctx context.Context, runner Runner, command string, args []string, opts RunOptions) (CommandResult, error) {
	res, err := runner.Run(ctx, command, args, opts)
	if err != nil {
		return CommandResult{}, fmt.Errorf("%s %s failed: %w", command, strings.Join(args, " "), err)
	}
	if res.ExitCode != 0 {
		stderr := strings.TrimSpace(res.Stderr)
		if stderr != "" {
			return res, fmt.Errorf("%s %s failed (%d): %s", command, strings.Join(args, " "), res.ExitCode, stderr)
		}
		return res, fmt.Errorf("%s %s failed (%d)", command, strings.Join(args, " "), res.ExitCode)
	}
	return res, nil
}

// HashSource deterministically hashes a file or directory tree (contents, relative paths, symlink targets)
// using locale-independent UTF-8 codepoint order.
func HashSource(root string) (string, error) {
	return hashSourceWithSort(root, slices.Sort[[]string])
}

// HashSourceLegacyTS hashes a file or directory tree using the ICU/en-US `localeCompare`
// directory ordering used by Workstation TS <= 0.7.2 so existing state.json entries
// do not trigger spurious custom-tool rebuilds on migration.
func HashSourceLegacyTS(root string) (string, error) {
	return hashSourceWithSort(root, func(names []string) {
		slices.SortFunc(names, compareLegacyTSName)
	})
}

// MatchRecordedCustomToolHash keeps a legacy TS localeCompare sourceHash when a custom_tool's
// source tree and declaration are unchanged since TS <= 0.7.2 recorded it. If either the source
// tree or any declaration field changed, the canonical codepoint-sorted resource is returned
// so the next build upgrades state.json to the canonical hash.
func MatchRecordedCustomToolHash(desired, recorded ir.Resource, recordedFingerprint string) ir.Resource {
	if desired.Kind != ir.KindCustomTool || recorded.Kind != ir.KindCustomTool {
		return desired
	}
	if recorded.SourceHash == "" || desired.SourceHash == recorded.SourceHash || desired.Source == "" {
		return desired
	}
	legacyHash, err := HashSourceLegacyTS(desired.Source)
	if err != nil || legacyHash != recorded.SourceHash {
		return desired
	}
	candidate := desired
	candidate.SourceHash = recorded.SourceHash
	fp, err := ir.Fingerprint(candidate)
	if err != nil || fp != recordedFingerprint {
		return desired
	}
	return candidate
}

func hashSourceWithSort(root string, sortNames func([]string)) (string, error) {
	h := sha256.New()
	if err := addPathToHash(h, root, ".", sortNames); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func addPathToHash(h interface{ Write([]byte) (int, error) }, fullPath, relPath string, sortNames func([]string)) error {
	info, err := os.Lstat(fullPath)
	if err != nil {
		return err
	}
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 {
		target, err := os.Readlink(fullPath)
		if err != nil {
			return err
		}
		_, _ = h.Write([]byte("link\x00" + relPath + "\x00" + target + "\x00"))
		return nil
	}
	if mode.IsRegular() {
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return err
		}
		_, _ = h.Write([]byte("file\x00" + relPath + "\x00"))
		_, _ = h.Write(data)
		return nil
	}
	if !mode.IsDir() {
		return fmt.Errorf("unsupported custom tool source entry: %s", fullPath)
	}
	_, _ = h.Write([]byte("directory\x00" + relPath + "\x00"))
	entries, err := os.ReadDir(fullPath)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sortNames(names)
	for _, name := range names {
		if err := addPathToHash(h, filepath.Join(fullPath, name), relPath+"/"+name, sortNames); err != nil {
			return err
		}
	}
	return nil
}

// ucaASCIIPrimary maps printable ASCII bytes to their ICU/UCA primary collation rank
// matching Node.js String.prototype.localeCompare (en-US/root):
// punctuation (` _-,;:!?.'"()[]{}@*/\&#%`^+<=>|~$`), digits (`0-9`), then case-folded letters (`a-z`).
var ucaASCIIPrimary = func() [128]int {
	var table [128]int
	for i := range table {
		table[i] = i
	}
	const ordered = " _-,;:!?.'\"()[]{}@*/\\&#%`^+<=>|~$0123456789abcdefghijklmnopqrstuvwxyz"
	rank := 128
	for i := 0; i < len(ordered); i++ {
		c := ordered[i]
		table[c] = rank
		if c >= 'a' && c <= 'z' {
			table[c-'a'+'A'] = rank
		}
		rank++
	}
	return table
}()

func compareLegacyTSName(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	n := len(ra)
	if len(rb) < n {
		n = len(rb)
	}
	// Level 1: primary weight comparison (UCA punctuation/digit/case-folded letter order).
	for i := 0; i < n; i++ {
		wa := legacyPrimaryWeight(ra[i])
		wb := legacyPrimaryWeight(rb[i])
		if wa != wb {
			if wa < wb {
				return -1
			}
			return 1
		}
	}
	if len(ra) != len(rb) {
		if len(ra) < len(rb) {
			return -1
		}
		return 1
	}
	// Level 3: tertiary case tie-breaker (lowercase sorts before uppercase in UCA/ICU).
	for i := 0; i < len(ra); i++ {
		if ra[i] == rb[i] {
			continue
		}
		ca := legacyCaseWeight(ra[i])
		cb := legacyCaseWeight(rb[i])
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
		if ra[i] < rb[i] {
			return -1
		}
		return 1
	}
	return 0
}

func legacyPrimaryWeight(r rune) int {
	if r >= 0 && r < 128 {
		return ucaASCIIPrimary[r]
	}
	return int(r) + 1024
}

func legacyCaseWeight(r rune) int {
	if r >= 'A' && r <= 'Z' {
		return 1
	}
	return 0
}

// HydrateResources populates filesystem-derived fields that stay pure during static DSL checking:
// - custom-tool SourceHash
// - provision copy-file base64 Content
func HydrateResources(cfg ir.ResolvedConfig) (ir.ResolvedConfig, error) {
	out := make([]ir.Resource, len(cfg.Resources))
	for i, res := range cfg.Resources {
		switch res.Kind {
		case ir.KindCustomTool:
			if res.SourceHash == "" && res.Source != "" {
				hash, err := HashSource(res.Source)
				if err != nil {
					return ir.ResolvedConfig{}, fmt.Errorf("hash custom tool source %s: %w", res.Source, err)
				}
				res.SourceHash = hash
			}
		case ir.KindProvision:
			if res.Operation != nil && res.Operation.Type == "copy-file" && res.Operation.Content == "" && res.Operation.Source != "" {
				raw, err := os.ReadFile(res.Operation.Source)
				if err != nil {
					return ir.ResolvedConfig{}, fmt.Errorf("read copy-file source %s: %w", res.Operation.Source, err)
				}
				opCopy := *res.Operation
				opCopy.Content = base64.StdEncoding.EncodeToString(raw)
				res.Operation = &opCopy
			}
		}
		out[i] = res
	}
	cfg.Resources = out
	return cfg, nil
}
