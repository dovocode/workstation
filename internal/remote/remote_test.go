package remote

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestParseRefAndValidation(t *testing.T) {
	ref, err := ParseRef("github:dovocode/profiles/macos/base.ws@v1.2.3")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ref.Kind != "github" || ref.Canonical != "github:dovocode/profiles/macos/base.ws@v1.2.3" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	wantURL := "https://raw.githubusercontent.com/dovocode/profiles/v1.2.3/macos/base.ws"
	if ref.FetchURL != wantURL {
		t.Fatalf("got fetch URL %q, want %q", ref.FetchURL, wantURL)
	}

	// Branch with slash and full commit SHA both work when explicitly given after @.
	ref2, err := ParseRef("github:dovocode/profiles/base.ws@release/v2")
	if err != nil {
		t.Fatalf("expected slash git ref to succeed: %v", err)
	}
	if ref2.FetchURL != "https://raw.githubusercontent.com/dovocode/profiles/release/v2/base.ws" {
		t.Fatalf("unexpected slash ref fetch URL: %q", ref2.FetchURL)
	}

	// Missing @ref must be rejected (explicit git ref required).
	invalid := []string{
		"github:dovocode/profiles/base.ws",
		"github:dovocode/profiles/base.ws@",
		"github:dovocode/profiles@v1.0.0",
		"github:dovocode/profiles/../secret.ws@v1.0.0",
		"github:dovocode/profiles/base.ws@v1..v2",
		"http://example.com/workstation.ws",
		"https://example.com",
		"https://example.com/",
	}
	for _, raw := range invalid {
		if _, err := ParseRef(raw); err == nil {
			t.Errorf("expected ParseRef(%q) to fail", raw)
		}
	}

	// Loopback HTTP is permitted for local dev/testing.
	localRef, err := ParseRef("http://127.0.0.1:8080/workstation.ws#frag")
	if err != nil {
		t.Fatalf("expected loopback http to succeed: %v", err)
	}
	if localRef.Canonical != "http://127.0.0.1:8080/workstation.ws" {
		t.Fatalf("expected fragment stripped, got %q", localRef.Canonical)
	}
}

func TestResolveImportBoundaries(t *testing.T) {
	// Relative import inside github: stays inside same repo and git ref.
	got, err := ResolveImport("github:org/repo/profiles/base.ws@v1.0.0", "./tools.ws")
	if err != nil || got != "github:org/repo/profiles/tools.ws@v1.0.0" {
		t.Fatalf("unexpected github relative import: got=%q err=%v", got, err)
	}
	got, err = ResolveImport("github:org/repo/profiles/sub/mac.ws@v1.0.0", "../common.ws")
	if err != nil || got != "github:org/repo/profiles/common.ws@v1.0.0" {
		t.Fatalf("unexpected github parent import: got=%q err=%v", got, err)
	}
	// Escaping repo root is rejected.
	if _, err := ResolveImport("github:org/repo/base.ws@v1.0.0", "../other.ws"); err == nil {
		t.Fatal("expected repo escape to fail")
	}

	// Relative import inside HTTPS resolves against base URL.
	got, err = ResolveImport("https://example.com/ws/base.ws", "./child.ws")
	if err != nil || got != "https://example.com/ws/child.ws" {
		t.Fatalf("unexpected https relative import: got=%q err=%v", got, err)
	}

	// Remote files cannot import local filesystem paths.
	for _, forbidden := range []string{"/etc/passwd", "~/.zshrc", "file:///etc/passwd"} {
		if _, err := ResolveImport("https://example.com/ws/base.ws", forbidden); err == nil {
			t.Errorf("expected remote import of %q to be rejected", forbidden)
		}
		if _, err := ResolveImport("github:org/repo/base.ws@v1.0.0", forbidden); err == nil {
			t.Errorf("expected github import of %q to be rejected", forbidden)
		}
	}
}

func TestFetcherCachingPinningDriftAndRefresh(t *testing.T) {
	cacheDir := t.TempDir()
	var hits atomic.Int32
	body := `tools system ["git"]` + "\n"
	etag := `"v1"`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	uri := srv.URL + "/base.ws"
	hashV1 := digest(body)

	// 1. Initial fetch populates cache and returns SHA-256.
	f1 := NewFetcher(FetcherOptions{CacheDir: cacheDir})
	data, rec, err := f1.ReadRemote(uri, "")
	if err != nil {
		t.Fatalf("initial fetch failed: %v", err)
	}
	if string(data) != body || rec.SHA256 != hashV1 || hits.Load() != 1 {
		t.Fatalf("unexpected initial fetch: rec=%+v hits=%d", rec, hits.Load())
	}

	// 2. Subsequent read with locked pin serves from local cache with zero network requests.
	f2 := NewFetcher(FetcherOptions{
		CacheDir:   cacheDir,
		LockedPins: map[string]string{uri: hashV1},
		Frozen:     true,
	})
	data, rec, err = f2.ReadRemote(uri, "")
	if err != nil {
		t.Fatalf("cached frozen read failed: %v", err)
	}
	if string(data) != body || hits.Load() != 1 {
		t.Fatalf("expected zero additional HTTP hits, got %d", hits.Load())
	}

	// 3. Mismatched inline sha256 fails closed.
	wrongHash := digest("different")
	if _, _, err := f1.ReadRemote(uri, wrongHash); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}

	// 4. Upstream drifts + local cache cleared -> locked read fails closed.
	body = `tools system ["git", "jq"]` + "\n"
	etag = `"v2"`
	hashV2 := digest(body)
	if err := os.RemoveAll(filepath.Join(cacheDir, "blobs")); err != nil {
		t.Fatal(err)
	}
	fDrift := NewFetcher(FetcherOptions{
		CacheDir:   cacheDir,
		LockedPins: map[string]string{uri: hashV1},
	})
	if _, _, err := fDrift.ReadRemote(uri, ""); err == nil || !strings.Contains(err.Error(), "changed from locked sha256") {
		t.Fatalf("expected drift failure, got %v", err)
	}

	// 5. Refresh=true accepts the upstream update and updates the cache.
	fRefresh := NewFetcher(FetcherOptions{
		CacheDir:   cacheDir,
		LockedPins: map[string]string{uri: hashV1},
		Refresh:    true,
	})
	data, rec, err = fRefresh.ReadRemote(uri, "")
	if err != nil {
		t.Fatalf("refresh fetch failed: %v", err)
	}
	if string(data) != body || rec.SHA256 != hashV2 {
		t.Fatalf("unexpected refreshed result: rec=%+v", rec)
	}

	// 6. Offline mode serves cached v2 without touching network, and fails on uncached URI.
	hitsBeforeOffline := hits.Load()
	fOffline := NewFetcher(FetcherOptions{
		CacheDir: cacheDir,
		Offline:  true,
	})
	if data, _, err := fOffline.ReadRemote(uri, ""); err != nil || string(data) != body {
		t.Fatalf("expected offline cache hit, got data=%q err=%v", data, err)
	}
	if hits.Load() != hitsBeforeOffline {
		t.Fatal("offline fetcher made an HTTP request")
	}
	if _, _, err := fOffline.ReadRemote(srv.URL+"/missing.ws", ""); err == nil || !strings.Contains(err.Error(), "not cached locally") {
		t.Fatalf("expected uncached offline error, got %v", err)
	}
}

func TestFetcherGitHubTokenScoping(t *testing.T) {
	var thirdPartyAuth string
	thirdParty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		thirdPartyAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`tools system ["jq"]` + "\n"))
	}))
	defer thirdParty.Close()

	var ghAuth string
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/org/repo/v1.0.0/redirect.ws" {
			http.Redirect(w, r, thirdParty.URL+"/target.ws", http.StatusFound)
			return
		}
		ghAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`tools system ["git"]` + "\n"))
	}))
	defer ghServer.Close()

	f := NewFetcher(FetcherOptions{
		CacheDir:         t.TempDir(),
		GitHubToken:      "secret-token-123",
		GitHubRawBaseURL: ghServer.URL,
	})

	// Token IS sent to GitHub raw endpoint.
	if _, _, err := f.ReadRemote("github:org/repo/base.ws@v1.0.0", ""); err != nil {
		t.Fatalf("github fetch failed: %v", err)
	}
	if ghAuth != "Bearer secret-token-123" {
		t.Fatalf("expected GitHub Authorization header, got %q", ghAuth)
	}

	// Token is NOT sent to non-GitHub hosts.
	if _, _, err := f.ReadRemote(thirdParty.URL+"/plain.ws", ""); err != nil {
		t.Fatalf("third-party fetch failed: %v", err)
	}
	if thirdPartyAuth != "" {
		t.Fatalf("GitHub token leaked to non-GitHub host: %q", thirdPartyAuth)
	}

	// Token is stripped on cross-host redirect from GitHub to third-party.
	if _, _, err := f.ReadRemote("github:org/repo/redirect.ws@v1.0.0", ""); err != nil {
		t.Fatalf("redirect fetch failed: %v", err)
	}
	if thirdPartyAuth != "" {
		t.Fatalf("GitHub token leaked across cross-host redirect: %q", thirdPartyAuth)
	}
}
