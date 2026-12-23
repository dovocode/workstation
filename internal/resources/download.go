package resources

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/secrets"
)

const (
	downloadTimeout = 15 * time.Minute
	maxArchiveFiles = 4096
)

// ParseDownloadSource resolves https://, loopback http://, github:owner/repo/asset@tag,
// or hf:org/repo/path@rev into a concrete download URL and host-scoped auth provider.
func ParseDownloadSource(source string) (downloadURL string, authHost string, envAuthToken string, err error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return "", "", "", fmt.Errorf("download source cannot be empty")
	}
	if strings.HasPrefix(source, "github:") {
		rest := strings.TrimPrefix(source, "github:")
		at := strings.LastIndexByte(rest, '@')
		if at <= 0 || at == len(rest)-1 {
			return "", "", "", fmt.Errorf("github download source %q must pin a release tag with @<tag>", source)
		}
		pathPart := rest[:at]
		tag := rest[at+1:]
		segs := strings.SplitN(pathPart, "/", 3)
		if len(segs) != 3 || segs[0] == "" || segs[1] == "" || segs[2] == "" {
			return "", "", "", fmt.Errorf("github download source %q must use github:owner/repo/asset@tag", source)
		}
		u := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s", segs[0], segs[1], url.PathEscape(tag), segs[2])
		tok := os.Getenv("GITHUB_TOKEN")
		if tok == "" {
			tok = os.Getenv("GH_TOKEN")
		}
		return u, "github.com", tok, nil
	}
	if strings.HasPrefix(source, "hf:") {
		rest := strings.TrimPrefix(source, "hf:")
		at := strings.LastIndexByte(rest, '@')
		if at <= 0 || at == len(rest)-1 {
			return "", "", "", fmt.Errorf("HuggingFace download source %q must pin a revision with @<rev>", source)
		}
		pathPart := rest[:at]
		rev := rest[at+1:]
		segs := strings.SplitN(pathPart, "/", 3)
		if len(segs) != 3 || segs[0] == "" || segs[1] == "" || segs[2] == "" {
			return "", "", "", fmt.Errorf("HuggingFace download source %q must use hf:org/repo/path@rev", source)
		}
		u := fmt.Sprintf("https://huggingface.co/%s/%s/resolve/%s/%s", segs[0], segs[1], url.PathEscape(rev), segs[2])
		tok := os.Getenv("HF_TOKEN")
		if tok == "" {
			tok = os.Getenv("HUGGING_FACE_HUB_TOKEN")
		}
		return u, "huggingface.co", tok, nil
	}
	parsed, err := url.Parse(source)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid download URL %q: %w", source, err)
	}
	switch parsed.Scheme {
	case "https":
		return source, parsed.Hostname(), "", nil
	case "http":
		host := parsed.Hostname()
		if !isLoopbackHost(host) {
			return "", "", "", fmt.Errorf("plain http:// download URL %q is only allowed on loopback hosts", source)
		}
		return source, host, "", nil
	default:
		return "", "", "", fmt.Errorf("unsupported download scheme in %q (use https://, github:..., or hf:...)", source)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func effectiveDownloadSHA256(res ir.Resource) string {
	if res.SHA256 != "" {
		return strings.ToLower(strings.TrimSpace(res.SHA256))
	}
	return strings.ToLower(strings.TrimSpace(res.LockedVersion))
}

func downloadExtractMode(res ir.Resource) string {
	switch strings.ToLower(strings.TrimSpace(res.Extract)) {
	case "", "none":
		return "none"
	case "tar_gz", "tar-gz":
		return "tar-gz"
	case "tar_xz", "tar-xz":
		return "tar-xz"
	case "zip":
		return "zip"
	default:
		return strings.ToLower(strings.TrimSpace(res.Extract))
	}
}

// downloadReceipt stores verified extraction targets or file stat-cache metadata under user cache.
type downloadReceipt struct {
	SHA256 string   `json:"sha256"`
	Files  []string `json:"files,omitempty"`
	Size   int64    `json:"size,omitempty"`
	MTime  int64    `json:"mtime,omitempty"`
}

var downloadCacheMu sync.Mutex

func downloadReceiptPath(res ir.Resource) string {
	cacheDir, err := os.UserCacheDir()
	if err != nil || cacheDir == "" {
		cacheDir = filepath.Join(os.TempDir(), "workstation-cache")
	}
	sum := sha256.Sum256([]byte(ir.ResourceID(res) + "\x00" + res.Target))
	return filepath.Join(cacheDir, "workstation", "downloads", hex.EncodeToString(sum[:16])+".json")
}

func readDownloadReceipt(res ir.Resource) (downloadReceipt, bool) {
	downloadCacheMu.Lock()
	defer downloadCacheMu.Unlock()
	raw, err := os.ReadFile(downloadReceiptPath(res))
	if err != nil {
		return downloadReceipt{}, false
	}
	var rec downloadReceipt
	if err := json.Unmarshal(raw, &rec); err != nil {
		return downloadReceipt{}, false
	}
	return rec, true
}

func writeDownloadReceipt(res ir.Resource, rec downloadReceipt) {
	downloadCacheMu.Lock()
	defer downloadCacheMu.Unlock()
	p := downloadReceiptPath(res)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if raw, err := json.Marshal(rec); err == nil {
		_ = os.WriteFile(p, raw, 0o600)
	}
}

func removeDownloadReceipt(res ir.Resource) {
	downloadCacheMu.Lock()
	defer downloadCacheMu.Unlock()
	_ = os.Remove(downloadReceiptPath(res))
}

// InspectDownload checks whether the downloaded file or extracted archive is present and verified.
func InspectDownload(res ir.Resource) (Inspection, error) {
	wantSHA := effectiveDownloadSHA256(res)
	extract := downloadExtractMode(res)

	if extract != "none" {
		rec, ok := readDownloadReceipt(res)
		if !ok || len(rec.Files) == 0 {
			return Inspection{Present: false, Matches: false}, nil
		}
		for _, f := range rec.Files {
			info, err := os.Lstat(f)
			if err != nil || !info.Mode().IsRegular() {
				return Inspection{Present: false, Matches: false}, nil
			}
			if res.Mode != nil && info.Mode().Perm() != os.FileMode(*res.Mode) {
				return Inspection{Present: true, Matches: false, InstalledHash: rec.SHA256}, nil
			}
		}
		matches := wantSHA == "" || rec.SHA256 == wantSHA
		return Inspection{Present: true, Matches: matches, InstalledHash: rec.SHA256}, nil
	}

	info, err := os.Lstat(res.Target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Inspection{Present: false, Matches: false}, nil
		}
		return Inspection{}, err
	}
	if !info.Mode().IsRegular() {
		return Inspection{Present: true, Matches: false, Conflict: fmt.Sprintf("%s is not a regular file", res.Target)}, nil
	}

	// Fast-path for large artifacts (e.g. multi-GB GGUF models): skip rehashing when size & mtime match receipt.
	actualSHA := ""
	if rec, ok := readDownloadReceipt(res); ok && rec.SHA256 != "" && rec.Size == info.Size() && rec.MTime == info.ModTime().UnixNano() {
		actualSHA = rec.SHA256
	} else {
		actualSHA, err = sha256File(res.Target)
		if err != nil {
			return Inspection{}, err
		}
		writeDownloadReceipt(res, downloadReceipt{
			SHA256: actualSHA,
			Size:   info.Size(),
			MTime:  info.ModTime().UnixNano(),
		})
	}

	modeOK := res.Mode == nil || info.Mode().Perm() == os.FileMode(*res.Mode)
	matches := (wantSHA == "" || actualSHA == wantSHA) && modeOK
	return Inspection{Present: true, Matches: matches, InstalledHash: actualSHA}, nil
}

// ResolveDownloadSHA256 streams the remote artifact to compute its SHA-256 for workstation.lock pinning.
func ResolveDownloadSHA256(ctx context.Context, res ir.Resource) (string, error) {
	if res.SHA256 != "" {
		return strings.ToLower(strings.TrimSpace(res.SHA256)), nil
	}
	tmpPath, actualSHA, err := fetchToTempFile(ctx, res)
	if err != nil {
		return "", err
	}
	_ = os.Remove(tmpPath)
	return actualSHA, nil
}

// InstallDownload downloads, verifies SHA-256, and atomically installs or extracts the artifact.
func InstallDownload(ctx context.Context, res ir.Resource) (Inspection, error) {
	insp, err := InspectDownload(res)
	if err != nil {
		return Inspection{}, err
	}
	if insp.Matches {
		return insp, nil
	}
	if insp.Conflict != "" {
		return Inspection{}, fmt.Errorf("%s", insp.Conflict)
	}

	wantSHA := effectiveDownloadSHA256(res)
	tmpPath, actualSHA, err := fetchToTempFile(ctx, res)
	if err != nil {
		return Inspection{}, err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	if wantSHA != "" && actualSHA != wantSHA {
		return Inspection{}, fmt.Errorf("download %s sha256 mismatch: expected %s, got %s", res.Name, wantSHA, actualSHA)
	}

	extract := downloadExtractMode(res)
	if extract == "none" {
		if err := os.MkdirAll(filepath.Dir(res.Target), 0o755); err != nil {
			return Inspection{}, err
		}
		mode := os.FileMode(0o644)
		if res.Mode != nil {
			mode = os.FileMode(*res.Mode)
		}
		if err := moveFileAtomic(tmpPath, res.Target, mode); err != nil {
			return Inspection{}, err
		}
		if info, statErr := os.Lstat(res.Target); statErr == nil {
			writeDownloadReceipt(res, downloadReceipt{
				SHA256: actualSHA,
				Size:   info.Size(),
				MTime:  info.ModTime().UnixNano(),
			})
		}
		return Inspection{Present: true, Matches: true, InstalledHash: actualSHA}, nil
	}

	files, err := extractArchive(ctx, extract, tmpPath, res.Target, res.Include, res.Mode)
	if err != nil {
		return Inspection{}, err
	}
	writeDownloadReceipt(res, downloadReceipt{
		SHA256: actualSHA,
		Files:  files,
	})
	return Inspection{Present: true, Matches: true, InstalledHash: actualSHA}, nil
}

// RemoveDownload removes a managed downloaded file or only the extracted files recorded in its receipt.
func RemoveDownload(res ir.Resource) error {
	extract := downloadExtractMode(res)
	if extract != "none" {
		if rec, ok := readDownloadReceipt(res); ok {
			for _, f := range rec.Files {
				if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
		removeDownloadReceipt(res)
		return nil
	}
	removeDownloadReceipt(res)
	if err := os.Remove(res.Target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func fetchToTempFile(ctx context.Context, res ir.Resource) (string, string, error) {
	rawURL, authHost, envTok, err := ParseDownloadSource(res.Source)
	if err != nil {
		return "", "", err
	}
	bearer := envTok
	if res.Token != "" {
		resolvedTok, err := secrets.ResolveString(ctx, res.Token)
		if err != nil {
			return "", "", fmt.Errorf("resolve download token for %s: %w", res.Name, err)
		}
		bearer = resolvedTok
	}

	client := &http.Client{
		Timeout: downloadTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "https" && !(req.URL.Scheme == "http" && isLoopbackHost(req.URL.Hostname())) {
				return fmt.Errorf("refusing redirect to non-HTTPS URL %s", req.URL.String())
			}
			// Strip Authorization header on cross-host redirects.
			if !strings.EqualFold(req.URL.Hostname(), authHost) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "workstation-cli")
	if bearer != "" && authHost != "" && strings.EqualFold(req.URL.Hostname(), authHost) {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("download %s: %w", res.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("download %s returned HTTP %d", res.Name, resp.StatusCode)
	}

	tmpDir := filepath.Dir(res.Target)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		tmpDir = os.TempDir()
	}
	tmp, err := os.CreateTemp(tmpDir, ".workstation-dl-*")
	if err != nil {
		return "", "", err
	}
	tmpPath := tmp.Name()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("download %s stream failed: %w", res.Name, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", err
	}
	return tmpPath, hex.EncodeToString(h.Sum(nil)), nil
}

func moveFileAtomic(src, dst string, mode os.FileMode) error {
	if err := os.Chmod(src, mode); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// Cross-device fallback: copy to sibling temp file then rename.
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	sibling := fmt.Sprintf("%s.%d.tmp", dst, os.Getpid())
	out, err := os.OpenFile(sibling, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(sibling)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(sibling)
		return err
	}
	if err := os.Chmod(sibling, mode); err != nil {
		_ = os.Remove(sibling)
		return err
	}
	return os.Rename(sibling, dst)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func extractArchive(ctx context.Context, format, archivePath, targetDir string, include []string, modeOverride *int) ([]string, error) {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, err
	}
	switch format {
	case "tar-gz":
		f, err := os.Open(archivePath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("open gzip archive: %w", err)
		}
		defer gz.Close()
		return extractTarStream(tar.NewReader(gz), targetDir, include, modeOverride)
	case "tar-xz":
		cmd := exec.CommandContext(ctx, "xz", "-dc", archivePath)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("decompress tar-xz archive (requires xz): %w", err)
		}
		files, extractErr := extractTarStream(tar.NewReader(stdout), targetDir, include, modeOverride)
		waitErr := cmd.Wait()
		if extractErr != nil {
			return nil, extractErr
		}
		if waitErr != nil {
			return nil, fmt.Errorf("xz decompression failed: %w", waitErr)
		}
		return files, nil
	case "zip":
		return extractZipArchive(archivePath, targetDir, include, modeOverride)
	default:
		return nil, fmt.Errorf("unsupported archive extract format %q", format)
	}
}

func extractTarStream(tr *tar.Reader, targetDir string, include []string, modeOverride *int) ([]string, error) {
	var extracted []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		dest, ok, err := safeArchiveDest(targetDir, hdr.Name, include)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if len(extracted) >= maxArchiveFiles {
			return nil, fmt.Errorf("archive exceeds maximum extracted file limit (%d)", maxArchiveFiles)
		}
		mode := os.FileMode(hdr.Mode).Perm()
		if mode == 0 {
			mode = 0o644
		}
		if modeOverride != nil {
			mode = os.FileMode(*modeOverride)
		}
		if err := writeExtractedFile(dest, tr, mode); err != nil {
			return nil, err
		}
		extracted = append(extracted, dest)
	}
	if len(extracted) == 0 {
		return nil, fmt.Errorf("archive contained no matching files for include filter %v", include)
	}
	slices.Sort(extracted)
	return extracted, nil
}

func extractZipArchive(archivePath, targetDir string, include []string, modeOverride *int) ([]string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open zip archive: %w", err)
	}
	defer zr.Close()

	var extracted []string
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		dest, ok, err := safeArchiveDest(targetDir, f.Name, include)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if len(extracted) >= maxArchiveFiles {
			return nil, fmt.Errorf("archive exceeds maximum extracted file limit (%d)", maxArchiveFiles)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		if modeOverride != nil {
			mode = os.FileMode(*modeOverride)
		}
		wErr := writeExtractedFile(dest, rc, mode)
		_ = rc.Close()
		if wErr != nil {
			return nil, wErr
		}
		extracted = append(extracted, dest)
	}
	if len(extracted) == 0 {
		return nil, fmt.Errorf("zip archive contained no matching files for include filter %v", include)
	}
	slices.Sort(extracted)
	return extracted, nil
}

func safeArchiveDest(targetDir, entryName string, include []string) (string, bool, error) {
	clean := filepath.Clean(strings.TrimPrefix(entryName, "./"))
	if clean == "." || clean == "" || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(clean, string(filepath.Separator)+".."+string(filepath.Separator)) {
		return "", false, fmt.Errorf("refusing unsafe archive entry path %q", entryName)
	}
	if len(include) > 0 {
		base := filepath.Base(clean)
		matched := false
		for _, want := range include {
			if clean == want || base == want {
				matched = true
				// When filtering specific binaries/files by basename, place directly into targetDir.
				if !strings.ContainsRune(want, '/') {
					clean = base
				}
				break
			}
		}
		if !matched {
			return "", false, nil
		}
	}
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return "", false, err
	}
	dest := filepath.Join(absTarget, clean)
	if dest != absTarget && !strings.HasPrefix(dest, absTarget+string(filepath.Separator)) {
		return "", false, fmt.Errorf("archive entry %q escapes target directory", entryName)
	}
	return dest, true, nil
}

func writeExtractedFile(dest string, r io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", dest, os.Getpid())
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}
