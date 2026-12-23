package selfupdate

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/resources"
)

func TestSelfUpdateDownloadsVerifiesAndReplaces(t *testing.T) {
	assetName, err := NativeAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}

	dir := t.TempDir()
	execPath := filepath.Join(dir, "workstation")
	if err := os.WriteFile(execPath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"tag_name":"v1.1.0","assets":[{"name":%q,"browser_download_url":%q}]}`, assetName, srv.URL+"/download")
		case "/download":
			_, _ = w.Write([]byte("new-binary-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	runner := &resources.FakeRunner{
		Handler: func(ctx context.Context, cmd string, args []string, opts resources.RunOptions) (resources.CommandResult, error) {
			if len(args) == 1 && args[0] == "--help" {
				return resources.CommandResult{ExitCode: 0}, nil
			}
			return resources.CommandResult{ExitCode: 1}, nil
		},
	}

	var out bytes.Buffer
	err = Run(context.Background(), runner, Options{
		CurrentVersion: "1.0.0",
		ReleasesURL:    srv.URL + "/latest",
		ExecutablePath: execPath,
		HTTPClient:     srv.Client(),
		Out:            &out,
	})
	if err != nil {
		t.Fatalf("selfupdate Run failed: %v", err)
	}
	got, _ := os.ReadFile(execPath)
	if string(got) != "new-binary-bytes" {
		t.Fatalf("binary was not replaced: got %q", string(got))
	}
	if !strings.Contains(out.String(), "updated to 1.1.0") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}
