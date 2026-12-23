package resources

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/secrets"
)

func TestDownloadRawArchiveAndZipSlip(t *testing.T) {
	payload := []byte("hello-workstation-binary\n")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	var tarBuf bytes.Buffer
	gzw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gzw)
	_ = tw.WriteHeader(&tar.Header{Name: "nested/llama-swap", Mode: 0o755, Size: int64(len(payload))})
	_, _ = tw.Write(payload)
	_ = tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: 2})
	_, _ = tw.Write([]byte("hi"))
	_ = tw.Close()
	_ = gzw.Close()
	tarBytes := tarBuf.Bytes()
	tarSum := sha256.Sum256(tarBytes)
	tarSHA := hex.EncodeToString(tarSum[:])

	var badZip bytes.Buffer
	zw := zip.NewWriter(&badZip)
	zf, _ := zw.Create("../escape.txt")
	_, _ = zf.Write([]byte("evil"))
	_ = zw.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/raw":
			_, _ = w.Write(payload)
		case "/archive.tar.gz":
			_, _ = w.Write(tarBytes)
		case "/bad.zip":
			_, _ = w.Write(badZip.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	dir := t.TempDir()
	mode755 := 0o755

	// 1. Raw download with SHA-256 verification + fast stat receipt + removal.
	rawTarget := filepath.Join(dir, "tool.bin")
	rawRes := ir.Resource{
		Kind:   ir.KindDownload,
		Name:   "raw-tool",
		Source: srv.URL + "/raw",
		Target: rawTarget,
		SHA256: wantSHA,
		Mode:   &mode755,
	}
	insp, err := InstallDownload(ctx, rawRes)
	if err != nil || !insp.Matches || insp.InstalledHash != wantSHA {
		t.Fatalf("InstallDownload raw = (%+v, %v)", insp, err)
	}
	insp2, err := InspectDownload(rawRes)
	if err != nil || !insp2.Matches {
		t.Fatalf("InspectDownload raw = (%+v, %v)", insp2, err)
	}
	if err := RemoveDownload(rawRes); err != nil {
		t.Fatalf("RemoveDownload raw: %v", err)
	}
	if _, err := os.Stat(rawTarget); !os.IsNotExist(err) {
		t.Fatalf("expected raw target removed, err=%v", err)
	}

	// 2. SHA-256 mismatch must fail without writing target.
	badSHA := rawRes
	badSHA.SHA256 = strings.Repeat("0", 64)
	if _, err := InstallDownload(ctx, badSHA); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}

	// 3. Archive tar-gz extraction with include filter.
	binDir := filepath.Join(dir, "bin")
	archRes := ir.Resource{
		Kind:    ir.KindDownload,
		Name:    "llama-swap-bin",
		Source:  srv.URL + "/archive.tar.gz",
		Target:  binDir,
		SHA256:  tarSHA,
		Extract: "tar-gz",
		Include: []string{"llama-swap"},
		Mode:    &mode755,
	}
	if _, err := InstallDownload(ctx, archRes); err != nil {
		t.Fatalf("InstallDownload archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(binDir, "llama-swap")); err != nil {
		t.Fatalf("expected extracted llama-swap binary: %v", err)
	}
	if _, err := os.Stat(filepath.Join(binDir, "README.md")); !os.IsNotExist(err) {
		t.Fatalf("README.md should have been excluded")
	}
	if err := RemoveDownload(archRes); err != nil {
		t.Fatalf("RemoveDownload archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(binDir, "llama-swap")); !os.IsNotExist(err) {
		t.Fatalf("expected extracted binary removed")
	}

	// 4. ZipSlip path traversal must be rejected.
	badZipRes := ir.Resource{
		Kind:    ir.KindDownload,
		Name:    "bad-zip",
		Source:  srv.URL + "/bad.zip",
		Target:  filepath.Join(dir, "unzip"),
		Extract: "zip",
	}
	if _, err := InstallDownload(ctx, badZipRes); err == nil || !strings.Contains(err.Error(), "unsafe archive entry") {
		t.Fatalf("expected zip-slip rejection, got %v", err)
	}
}

func TestDownloadSourceParsing(t *testing.T) {
	u, host, _, err := ParseDownloadSource("github:mostlygeek/llama-swap/llama-swap_277_darwin_arm64.tar.gz@v277")
	if err != nil || host != "github.com" || !strings.Contains(u, "/releases/download/v277/") {
		t.Fatalf("github source parse failed: u=%q host=%q err=%v", u, host, err)
	}
	u, host, _, err = ParseDownloadSource("hf:Qwen/Qwen3-Coder/model.gguf@main")
	if err != nil || host != "huggingface.co" || !strings.Contains(u, "/resolve/main/model.gguf") {
		t.Fatalf("hf source parse failed: u=%q host=%q err=%v", u, host, err)
	}
	if _, _, _, err := ParseDownloadSource("http://example.com/file.bin"); err == nil {
		t.Fatalf("expected non-loopback http:// rejection")
	}
}

func TestGitRepoLifecycleAndDirtyProtection(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	origin := filepath.Join(dir, "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}

	runGit := func(cwd string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit(origin, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(origin, "README.md"), []byte("v1\n"), 0o644)
	runGit(origin, "add", ".")
	runGit(origin, "commit", "-m", "v1")
	commit1 := runGit(origin, "rev-parse", "HEAD")

	_ = os.WriteFile(filepath.Join(origin, "README.md"), []byte("v2\n"), 0o644)
	runGit(origin, "add", ".")
	runGit(origin, "commit", "-m", "v2")
	commit2 := runGit(origin, "rev-parse", "HEAD")

	ctx := context.Background()
	runner := &ProcessRunner{}
	target := filepath.Join(dir, "checkout")

	res := ir.Resource{
		Kind:          ir.KindGitRepo,
		Name:          "demo-repo",
		URL:           origin,
		Target:        target,
		Ref:           "main",
		LockedVersion: commit1,
	}

	resolved, err := ResolveGitRepoRef(ctx, ir.Resource{Kind: ir.KindGitRepo, URL: origin, Ref: "main"}, runner)
	if err != nil || resolved != commit2 {
		t.Fatalf("ResolveGitRepoRef = (%q, %v), want %q", resolved, err, commit2)
	}

	insp, err := InstallGitRepo(ctx, res, runner)
	if err != nil || !insp.Matches || insp.InstalledHash != commit1 {
		t.Fatalf("InstallGitRepo commit1 = (%+v, %v)", insp, err)
	}

	// Update to commit2
	res.LockedVersion = commit2
	insp, err = InstallGitRepo(ctx, res, runner)
	if err != nil || !insp.Matches || insp.InstalledHash != commit2 {
		t.Fatalf("InstallGitRepo commit2 = (%+v, %v)", insp, err)
	}

	// Dirty worktree must report conflict and block removal
	_ = os.WriteFile(filepath.Join(target, "README.md"), []byte("local edit\n"), 0o644)
	insp, err = InspectGitRepo(ctx, res, runner)
	if err != nil || insp.Matches || !strings.Contains(insp.Conflict, "uncommitted") {
		t.Fatalf("expected dirty conflict, got %+v err=%v", insp, err)
	}
	if err := RemoveGitRepo(ctx, res, runner); err == nil {
		t.Fatalf("expected dirty repo removal to fail")
	}

	// Clean worktree removes cleanly
	runGit(target, "checkout", "--", "README.md")
	if err := RemoveGitRepo(ctx, res, runner); err != nil {
		t.Fatalf("RemoveGitRepo clean: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("expected repo removed, err=%v", err)
	}
}

func TestSecretBearingFileSecurityAndNoBackup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, ".env")
	mode600 := 0o600
	marker := secrets.Encode(secrets.Ref{Provider: secrets.ProviderOp, Key: "op://Dev/API/key"})
	res := ir.Resource{
		Kind:       ir.KindGeneratedFile,
		Target:     target,
		Format:     ir.FormatDotenv,
		IfExists:   ir.IfExistsMerge,
		Mode:       &mode600,
		HasSecrets: true,
		Value:      map[string]any{"API_KEY": marker},
	}

	// Secret files must never be backed up into state/history.
	_ = os.WriteFile(target, []byte("OLD=1\n"), 0o600)
	if backup, err := BackupResource(res); err != nil || backup != nil {
		t.Fatalf("expected nil backup for secret file, got (%+v, %v)", backup, err)
	}

	ctx := secrets.WithResolver(context.Background(), secrets.ResolverFunc(func(_ context.Context, _ secrets.Ref) (string, error) {
		return "super-secret-value", nil
	}))
	if err := InstallGeneratedFile(ctx, res, false); err != nil {
		t.Fatalf("InstallGeneratedFile secret: %v", err)
	}
	raw, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(raw), "super-secret-value") || !strings.Contains(string(raw), "API_KEY=") {
		t.Fatalf("unexpected written dotenv: %q err=%v", string(raw), err)
	}
	info, _ := os.Stat(target)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected mode 0600, got %o", info.Mode().Perm())
	}

	// --no-secrets mode must skip resolver invocation during inspect
	noSecCtx := secrets.WithNoSecrets(context.Background(), true)
	insp, err := InspectGeneratedFile(noSecCtx, res)
	if err != nil || !insp.Present || !insp.Matches {
		t.Fatalf("InspectGeneratedFile --no-secrets = (%+v, %v)", insp, err)
	}

	// World-readable mode must be refused at runtime too.
	badMode := 0o644
	res.Mode = &badMode
	if err := InstallGeneratedFile(ctx, res, false); err == nil {
		t.Fatalf("expected refusal for 0644 secret file")
	}
}
