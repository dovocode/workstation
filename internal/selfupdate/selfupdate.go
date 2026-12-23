package selfupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/dovocode/workstation/internal/resources"
)

const DefaultReleasesURL = "https://api.github.com/repos/dovocode/workstation/releases/latest"

type releaseResponse struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// Options configures self-update behavior (overridable in tests).
type Options struct {
	CurrentVersion string
	ReleasesURL    string
	ExecutablePath string
	HTTPClient     *http.Client
	Out            io.Writer
}

// NativeAssetName maps Go GOOS/GOARCH to published release binary names.
func NativeAssetName(goos, goarch string) (string, error) {
	if goos != "darwin" && goos != "linux" {
		return "", fmt.Errorf("self-update is unsupported on %s", goos)
	}
	var releaseArch string
	switch goarch {
	case "amd64":
		releaseArch = "x64"
	case "arm64":
		releaseArch = "arm64"
	default:
		return "", fmt.Errorf("self-update is unsupported on %s", goarch)
	}
	return fmt.Sprintf("workstation-%s-%s", goos, releaseArch), nil
}

// Run updates the running native binary from GitHub Releases after verifying `--help`.
func Run(ctx context.Context, runner resources.Runner, opts Options) error {
	releasesURL := opts.ReleasesURL
	if releasesURL == "" {
		releasesURL = DefaultReleasesURL
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	execPath := opts.ExecutablePath
	if execPath == "" {
		p, err := os.Executable()
		if err != nil {
			return err
		}
		execPath, err = filepath.EvalSymlinks(p)
		if err != nil {
			return err
		}
	}

	rel, err := fetchLatestRelease(ctx, client, releasesURL)
	if err != nil {
		return err
	}
	latest := strings.TrimPrefix(rel.TagName, "v")
	if latest == "" {
		return fmt.Errorf("GitHub did not provide the latest release tag")
	}
	if latest == strings.TrimPrefix(opts.CurrentVersion, "v") {
		fmt.Fprintf(out, "Workstation %s is already the latest version.\n", opts.CurrentVersion)
		return nil
	}

	assetName, err := NativeAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}
	downloadURL := ""
	for _, a := range rel.Assets {
		if a.Name == assetName {
			downloadURL = a.BrowserDownloadURL
			break
		}
	}
	if downloadURL == "" {
		return fmt.Errorf("GitHub did not provide the download URL for %s", assetName)
	}

	fmt.Fprintf(out, "Updating Workstation %s to %s at %s...\n", opts.CurrentVersion, latest, execPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "dovocode-workstation")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("could not download %s: HTTP %d", assetName, resp.StatusCode)
	}

	tmp := fmt.Sprintf("%s.update-%d", execPath, os.Getpid())
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	res, err := runner.Run(ctx, tmp, []string{"--help"}, resources.RunOptions{})
	if err != nil {
		return fmt.Errorf("downloaded binary verification failed: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("update command failed (%d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	if err := os.Rename(tmp, execPath); err != nil {
		return err
	}
	fmt.Fprintf(out, "Workstation was updated to %s.\n", latest)
	return nil
}

func fetchLatestRelease(ctx context.Context, client *http.Client, url string) (releaseResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return releaseResponse{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "dovocode-workstation")
	if strings.EqualFold(req.URL.Hostname(), "api.github.com") {
		if tok := resources.ResolveGitHubToken(ctx); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return releaseResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return releaseResponse{}, fmt.Errorf("could not check for updates: HTTP %d", resp.StatusCode)
	}
	var rel releaseResponse
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return releaseResponse{}, err
	}
	return rel, nil
}
