package remote

import (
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
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// MaxRemoteFileBytes caps downloaded .ws source files to avoid unbounded reads.
	MaxRemoteFileBytes = 4 << 20 // 4 MiB
	defaultHTTPTimeout = 20 * time.Second
)

var (
	sha256Re  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ghIdentRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// Ref represents a validated remote .ws source reference.
type Ref struct {
	// Kind is "https", "http", or "github".
	Kind string
	// Canonical is the normalized stable identifier stored in lockfiles and IR.
	// Examples:
	//   https://example.com/workstation/base.ws
	//   github:dovocode/profiles/macos.ws@v1.2.0
	Canonical string
	// FetchURL is the concrete HTTP(S) URL fetched over the network.
	FetchURL string

	// GitHub-specific components when Kind == "github".
	Owner  string
	Repo   string
	Path   string
	GitRef string
}

// Record captures one remote file loaded during compilation.
type Record struct {
	URI    string
	URL    string
	SHA256 string
}

// IsRemote reports whether raw uses a remote .ws specifier (`https://`, `http://`, or `github:`).
func IsRemote(raw string) bool {
	return strings.HasPrefix(raw, "https://") ||
		strings.HasPrefix(raw, "http://") ||
		strings.HasPrefix(raw, "github:")
}

// ValidSHA256 reports whether s is a lowercase 64-character hexadecimal SHA-256 digest.
func ValidSHA256(s string) bool {
	return sha256Re.MatchString(strings.ToLower(strings.TrimSpace(s)))
}

// NormalizeSHA256 lowercases and trims a SHA-256 digest string.
func NormalizeSHA256(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// ParseRef validates and canonicalizes a remote .ws reference (`https://...` or `github:owner/repo/path.ws@ref`).
// Plain `http://` is rejected unless host is loopback (127.0.0.1, ::1, localhost).
func ParseRef(raw string) (Ref, error) {
	return parseRef(raw, false)
}

func parseRef(raw string, allowInsecureHTTP bool) (Ref, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Ref{}, fmt.Errorf("empty remote .ws reference")
	}
	if strings.HasPrefix(raw, "github:") {
		return parseGitHubRef(raw)
	}
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
		return parseHTTPURL(raw, allowInsecureHTTP)
	}
	return Ref{}, fmt.Errorf("unsupported remote .ws specifier %q (use https://... or github:owner/repo/path.ws@ref)", raw)
}

func parseGitHubRef(raw string) (Ref, error) {
	body := strings.TrimPrefix(raw, "github:")
	at := strings.LastIndex(body, "@")
	if at <= 0 {
		return Ref{}, fmt.Errorf("github remote specifier %q must include an explicit git ref (e.g. github:owner/repo/file.ws@v1.0.0)", raw)
	}
	repoAndPath := body[:at]
	gitRef := strings.TrimSpace(body[at+1:])
	if gitRef == "" {
		return Ref{}, fmt.Errorf("github remote specifier %q has an empty git ref after '@'", raw)
	}
	if strings.ContainsAny(gitRef, " \t\r\n?#") || strings.Contains(gitRef, "..") {
		return Ref{}, fmt.Errorf("invalid git ref %q in %q", gitRef, raw)
	}

	parts := strings.SplitN(repoAndPath, "/", 3)
	if len(parts) < 3 {
		return Ref{}, fmt.Errorf("github remote specifier %q must have format github:owner/repo/path.ws@ref", raw)
	}
	owner, repo, relPath := parts[0], parts[1], parts[2]
	if !ghIdentRe.MatchString(owner) || owner == "." || owner == ".." {
		return Ref{}, fmt.Errorf("invalid GitHub owner %q in %q", owner, raw)
	}
	if !ghIdentRe.MatchString(repo) || repo == "." || repo == ".." {
		return Ref{}, fmt.Errorf("invalid GitHub repository %q in %q", repo, raw)
	}
	cleanPath, err := cleanRemoteRepoPath(relPath)
	if err != nil {
		return Ref{}, fmt.Errorf("invalid path in %q: %w", raw, err)
	}

	canonical := fmt.Sprintf("github:%s/%s/%s@%s", owner, repo, cleanPath, gitRef)
	fetchURL := fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s/%s",
		url.PathEscape(owner),
		url.PathEscape(repo),
		escapePathSegments(gitRef),
		escapePathSegments(cleanPath),
	)
	return Ref{
		Kind:      "github",
		Canonical: canonical,
		FetchURL:  fetchURL,
		Owner:     owner,
		Repo:      repo,
		Path:      cleanPath,
		GitRef:    gitRef,
	}, nil
}

func parseHTTPURL(raw string, allowInsecureHTTP bool) (Ref, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return Ref{}, fmt.Errorf("invalid remote URL %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return Ref{}, fmt.Errorf("unsupported URL scheme %q in %q (expected https)", u.Scheme, raw)
	}
	if u.Host == "" {
		return Ref{}, fmt.Errorf("remote URL %q is missing a host", raw)
	}
	if scheme == "http" && !allowInsecureHTTP && !isLoopbackHost(u.Hostname()) {
		return Ref{}, fmt.Errorf("insecure http:// remote URL %q is not allowed (use https://)", raw)
	}
	if u.Path == "" || u.Path == "/" {
		return Ref{}, fmt.Errorf("remote URL %q must include a file path", raw)
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	canonical := u.String()
	return Ref{
		Kind:      scheme,
		Canonical: canonical,
		FetchURL:  canonical,
	}, nil
}

func cleanRemoteRepoPath(p string) (string, error) {
	if p == "" || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path must be relative inside repository")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("path cannot contain empty, '.', or '..' segments")
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("path escapes repository root")
	}
	return cleaned, nil
}

func escapePathSegments(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ResolveImport resolves an import target relative to baseFile.
// Remote base files cannot import local filesystem paths (absolute, ~/, or file://).
func ResolveImport(baseFile, target string) (string, error) {
	return resolveImport(baseFile, target, false)
}

func resolveImport(baseFile, target string, allowInsecureHTTP bool) (string, error) {
	if IsRemote(target) {
		ref, err := parseRef(target, allowInsecureHTTP)
		if err != nil {
			return "", err
		}
		return ref.Canonical, nil
	}
	if !IsRemote(baseFile) {
		if filepath.IsAbs(target) {
			return filepath.Clean(target), nil
		}
		return filepath.Clean(filepath.Join(filepath.Dir(baseFile), target)), nil
	}

	// Base is remote, target is non-remote: only allow relative paths inside the same remote origin/repo.
	if strings.HasPrefix(target, "/") || strings.HasPrefix(target, "~") || strings.HasPrefix(strings.ToLower(target), "file:") {
		return "", fmt.Errorf("remote file %q cannot import local filesystem path %q", baseFile, target)
	}
	baseRef, err := parseRef(baseFile, allowInsecureHTTP)
	if err != nil {
		return "", err
	}
	if baseRef.Kind == "github" {
		joined := path.Clean(path.Join(path.Dir(baseRef.Path), target))
		if joined == "." || joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
			return "", fmt.Errorf("remote import %q escapes repository root of %q", target, baseRef.Canonical)
		}
		return fmt.Sprintf("github:%s/%s/%s@%s", baseRef.Owner, baseRef.Repo, joined, baseRef.GitRef), nil
	}

	baseURL, err := url.Parse(baseRef.FetchURL)
	if err != nil {
		return "", err
	}
	relURL, err := url.Parse(target)
	if err != nil {
		return "", fmt.Errorf("invalid relative import %q from %q: %w", target, baseFile, err)
	}
	if relURL.IsAbs() {
		return "", fmt.Errorf("unsupported remote import scheme in %q", target)
	}
	resolved := baseURL.ResolveReference(relURL)
	ref, err := parseHTTPURL(resolved.String(), allowInsecureHTTP)
	if err != nil {
		return "", err
	}
	return ref.Canonical, nil
}

// DefaultCacheDir returns the default local cache directory for remote .ws blobs.
func DefaultCacheDir(home string) string {
	if override := strings.TrimSpace(os.Getenv("WORKSTATION_CACHE_DIR")); override != "" {
		return filepath.Join(override, "remote")
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "workstation", "remote")
	}
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	return filepath.Join(home, ".cache", "workstation", "remote")
}

// FetcherOptions configures remote .ws fetching, verification, and caching.
type FetcherOptions struct {
	CacheDir          string
	LockedPins        map[string]string // canonical URI -> locked sha256 from workstation.lock
	Refresh           bool              // bypass cache and re-fetch upstream
	Frozen            bool              // require locked pin match; reject unpinned or changed remote files
	Offline           bool              // never touch the network; serve only from local cache
	AllowInsecureHTTP bool              // allow non-loopback http:// (tests only)
	HTTPClient        *http.Client
	Version           string
	GitHubToken       string // overrides GITHUB_TOKEN/GH_TOKEN when non-empty
	GitHubRawBaseURL  string // overrides https://raw.githubusercontent.com (tests only)
}

type cacheIndex struct {
	Entries map[string]cacheEntry `json:"entries"`
}

type cacheEntry struct {
	SHA256    string `json:"sha256"`
	ETag      string `json:"etag,omitempty"`
	URL       string `json:"url"`
	FetchedAt string `json:"fetched_at"`
}

// Fetcher loads, verifies, and caches remote .ws files.
type Fetcher struct {
	opts FetcherOptions

	mu      sync.Mutex
	records map[string]Record
}

// NewFetcher constructs a Fetcher with safe defaults.
func NewFetcher(opts FetcherOptions) *Fetcher {
	if opts.CacheDir == "" {
		opts.CacheDir = DefaultCacheDir("")
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{
			Timeout: defaultHTTPTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				// Strip Authorization header if redirected to a different host.
				if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
					req.Header.Del("Authorization")
				}
				return nil
			},
		}
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	return &Fetcher{
		opts:    opts,
		records: make(map[string]Record),
	}
}

// Records returns all remote files loaded during this Fetcher's lifetime.
func (f *Fetcher) Records() []Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Record, 0, len(f.records))
	for _, r := range f.records {
		out = append(out, r)
	}
	return out
}

// CachedBlobPath returns the local cached blob file path for a remote URI if present in the cache.
func (f *Fetcher) CachedBlobPath(rawURI string) (string, bool) {
	ref, err := parseRef(rawURI, f.opts.AllowInsecureHTTP)
	if err != nil {
		return "", false
	}
	if pin := NormalizeSHA256(f.opts.LockedPins[ref.Canonical]); ValidSHA256(pin) {
		p := f.blobPath(pin)
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	idx := f.loadIndex()
	if entry, ok := idx.Entries[ref.Canonical]; ok && ValidSHA256(entry.SHA256) {
		p := f.blobPath(entry.SHA256)
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

// ReadRemote fetches (or serves from verified local cache) a remote .ws file.
// expectedSHA256 is the optional inline `sha256 = "..."` from an import block.
func (f *Fetcher) ReadRemote(rawURI, expectedSHA256 string) ([]byte, Record, error) {
	ref, err := parseRef(rawURI, f.opts.AllowInsecureHTTP)
	if err != nil {
		return nil, Record{}, err
	}
	fetchURL := ref.FetchURL
	if ref.Kind == "github" && f.opts.GitHubRawBaseURL != "" {
		base := strings.TrimRight(f.opts.GitHubRawBaseURL, "/")
		fetchURL = fmt.Sprintf("%s/%s/%s/%s/%s",
			base,
			url.PathEscape(ref.Owner),
			url.PathEscape(ref.Repo),
			escapePathSegments(ref.GitRef),
			escapePathSegments(ref.Path),
		)
	}

	inlinePin := NormalizeSHA256(expectedSHA256)
	if inlinePin != "" && !ValidSHA256(inlinePin) {
		return nil, Record{}, fmt.Errorf("invalid sha256 %q for %s (expected 64 hex characters)", expectedSHA256, ref.Canonical)
	}

	lockedPin := NormalizeSHA256(f.opts.LockedPins[ref.Canonical])
	if lockedPin != "" && !ValidSHA256(lockedPin) {
		lockedPin = ""
	}

	if f.opts.Frozen {
		if lockedPin == "" {
			return nil, Record{}, fmt.Errorf("frozen lock cannot fetch unpinned remote file %s; run 'workstation lock update' first", ref.Canonical)
		}
		if inlinePin != "" && inlinePin != lockedPin {
			return nil, Record{}, fmt.Errorf("frozen lock mismatch for %s: inline sha256 %s differs from locked sha256 %s", ref.Canonical, inlinePin, lockedPin)
		}
	}

	// Choose the target pin we can serve directly from content-addressed cache.
	// When Refresh is true, bypass lockedPin unless an explicit inline sha256 pins exact bytes.
	targetPin := inlinePin
	if targetPin == "" && !f.opts.Refresh {
		targetPin = lockedPin
	}

	if targetPin != "" {
		if data, ok := f.readVerifiedBlob(targetPin); ok {
			rec := Record{URI: ref.Canonical, URL: fetchURL, SHA256: targetPin}
			f.record(rec)
			return data, rec, nil
		}
	}

	idx := f.loadIndex()
	cachedEntry, hasCached := idx.Entries[ref.Canonical]

	// Offline mode: serve verified cache entry if available; never hit network.
	if f.opts.Offline {
		if hasCached {
			if inlinePin != "" && cachedEntry.SHA256 != inlinePin {
				return nil, Record{}, fmt.Errorf("cached remote file %s has sha256 %s, expected %s; run 'workstation check' to fetch", ref.Canonical, cachedEntry.SHA256, inlinePin)
			}
			if data, ok := f.readVerifiedBlob(cachedEntry.SHA256); ok {
				rec := Record{URI: ref.Canonical, URL: fetchURL, SHA256: cachedEntry.SHA256}
				f.record(rec)
				return data, rec, nil
			}
		}
		return nil, Record{}, fmt.Errorf("remote file %s is not cached locally; run 'workstation check' or 'workstation lock update' to fetch it", ref.Canonical)
	}

	// If not refreshing and not pinned yet, serve existing cache entry when valid.
	if !f.opts.Refresh && targetPin == "" && hasCached {
		if data, ok := f.readVerifiedBlob(cachedEntry.SHA256); ok {
			rec := Record{URI: ref.Canonical, URL: fetchURL, SHA256: cachedEntry.SHA256}
			f.record(rec)
			return data, rec, nil
		}
	}

	// Fetch over HTTP(S).
	reqETag := ""
	if hasCached && (targetPin == "" || cachedEntry.SHA256 == targetPin) {
		reqETag = cachedEntry.ETag
	}
	data, etag, notModified, err := f.httpGet(fetchURL, ref.Kind == "github", reqETag)
	if err != nil {
		return nil, Record{}, fmt.Errorf("fetching remote .ws file %s: %w", ref.Canonical, err)
	}
	if notModified && hasCached {
		if cachedBytes, ok := f.readVerifiedBlob(cachedEntry.SHA256); ok {
			data = cachedBytes
		} else {
			// Blob vanished; re-fetch without ETag.
			data, etag, _, err = f.httpGet(fetchURL, ref.Kind == "github", "")
			if err != nil {
				return nil, Record{}, fmt.Errorf("fetching remote .ws file %s: %w", ref.Canonical, err)
			}
		}
	}

	actual := sha256Hex(data)
	if inlinePin != "" && actual != inlinePin {
		return nil, Record{}, fmt.Errorf("sha256 mismatch for %s: expected %s, got %s", ref.Canonical, inlinePin, actual)
	}
	if f.opts.Frozen && actual != lockedPin {
		return nil, Record{}, fmt.Errorf("frozen lock mismatch for %s: locked sha256 %s, fetched %s", ref.Canonical, lockedPin, actual)
	}
	if lockedPin != "" && !f.opts.Refresh && inlinePin == "" && actual != lockedPin {
		return nil, Record{}, fmt.Errorf("remote file %s changed from locked sha256 %s to %s; run 'workstation lock update' or pass '--refresh-remote'", ref.Canonical, lockedPin, actual)
	}

	if err := f.writeBlobAndIndex(ref.Canonical, fetchURL, actual, etag, data); err != nil {
		return nil, Record{}, err
	}
	rec := Record{URI: ref.Canonical, URL: fetchURL, SHA256: actual}
	f.record(rec)
	return data, rec, nil
}

func (f *Fetcher) httpGet(fetchURL string, isGitHub bool, etag string) ([]byte, string, bool, error) {
	req, err := http.NewRequest(http.MethodGet, fetchURL, nil)
	if err != nil {
		return nil, "", false, err
	}
	req.Header.Set("User-Agent", "workstation/"+f.opts.Version)
	req.Header.Set("Accept", "text/plain, */*")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if isGitHub || isGitHubHost(req.URL.Hostname()) {
		if tok := f.githubToken(); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}

	resp, err := f.opts.HTTPClient.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, fmt.Errorf("HTTP %d from %s", resp.StatusCode, fetchURL)
	}

	limited := io.LimitReader(resp.Body, MaxRemoteFileBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", false, err
	}
	if len(data) > MaxRemoteFileBytes {
		return nil, "", false, fmt.Errorf("remote file exceeds maximum allowed size (%d bytes)", MaxRemoteFileBytes)
	}
	return data, resp.Header.Get("ETag"), false, nil
}

func (f *Fetcher) githubToken() string {
	if t := strings.TrimSpace(f.opts.GitHubToken); t != "" {
		return t
	}
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return t
	}
	return strings.TrimSpace(os.Getenv("GH_TOKEN"))
}

func isGitHubHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "raw.githubusercontent.com" || h == "api.github.com" || h == "github.com"
}

func (f *Fetcher) blobPath(hash string) string {
	return filepath.Join(f.opts.CacheDir, "blobs", hash+".ws")
}

func (f *Fetcher) indexPath() string {
	return filepath.Join(f.opts.CacheDir, "index.json")
}

func (f *Fetcher) readVerifiedBlob(hash string) ([]byte, bool) {
	if !ValidSHA256(hash) {
		return nil, false
	}
	raw, err := os.ReadFile(f.blobPath(hash))
	if err != nil {
		return nil, false
	}
	if sha256Hex(raw) != hash {
		return nil, false
	}
	return raw, true
}

func (f *Fetcher) loadIndex() cacheIndex {
	idx := cacheIndex{Entries: map[string]cacheEntry{}}
	raw, err := os.ReadFile(f.indexPath())
	if err != nil {
		return idx
	}
	_ = json.Unmarshal(raw, &idx)
	if idx.Entries == nil {
		idx.Entries = map[string]cacheEntry{}
	}
	return idx
}

func (f *Fetcher) writeBlobAndIndex(uri, fetchURL, hash, etag string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	blobsDir := filepath.Join(f.opts.CacheDir, "blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		return fmt.Errorf("creating remote cache directory: %w", err)
	}
	if err := writeAtomic(f.blobPath(hash), data, 0o644); err != nil {
		return fmt.Errorf("writing remote cache blob: %w", err)
	}

	idx := f.loadIndex()
	idx.Entries[uri] = cacheEntry{
		SHA256:    hash,
		ETag:      etag,
		URL:       fetchURL,
		FetchedAt: time.Now().UTC().Format(time.RFC3339),
	}
	encoded, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if err := writeAtomic(f.indexPath(), encoded, 0o644); err != nil {
		return fmt.Errorf("writing remote cache index: %w", err)
	}
	return nil
}

func (f *Fetcher) record(rec Record) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records[rec.URI] = rec
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeAtomic(dst string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	ok = true
	return nil
}
