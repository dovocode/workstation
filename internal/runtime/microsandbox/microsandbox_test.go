package microsandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/resources"
)

func makeTarGz(t *testing.T, memberName string, content []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     memberName,
		Mode:     0o755,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestMicrosandboxLifecycle(t *testing.T) {
	archiveBytes, archiveSHA := makeTarGz(t, "bin/workstation", []byte("#!/bin/sh\necho guest\n"))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archiveBytes)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	owner := strings.Repeat("c", 64)
	fp := strings.Repeat("d", 64)
	image := "ghcr.io/example/ubuntu@sha256:" + strings.Repeat("e", 64)

	payload := Payload{
		Name:         "sandbox1",
		Owner:        owner,
		Image:        image,
		Architecture: "aarch64",
		CPUs:         2,
		MemoryMiB:    1024,
		Guest: GuestSpec{
			Workstation: Artifact{
				URL:    srv.URL + "/workstation.tar.gz",
				SHA256: archiveSHA,
				Member: "bin/workstation",
			},
			Config: `workstation "guest" { }`,
		},
		Fingerprint: fp,
		CLI:         "msb",
		Lock:        filepath.Join(tmp, "microsandbox-sandbox1.lock"),
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	exists := false
	status := "Stopped"
	appliedLabel := ""
	copiedConfig := ""

	fake := &resources.FakeRunner{
		Handler: func(_ context.Context, command string, args []string, opts resources.RunOptions) (resources.CommandResult, error) {
			if opts.Environment["MSB_BACKEND"] != "local" {
				t.Fatalf("expected MSB_BACKEND=local")
			}
			if len(args) == 1 && args[0] == "--version" {
				return resources.CommandResult{Stdout: "msb 0.7.2\n"}, nil
			}
			if len(args) >= 3 && args[0] == "ls" {
				if !exists {
					return resources.CommandResult{Stdout: "[]"}, nil
				}
				return resources.CommandResult{Stdout: `[{"name":"sandbox1"}]`}, nil
			}
			if len(args) >= 3 && args[0] == "inspect" {
				labels := map[string]string{"workstation.owner": owner}
				if appliedLabel != "" {
					labels["workstation.applied"] = appliedLabel
				}
				info := map[string]any{
					"name":   "sandbox1",
					"status": status,
					"config": map[string]any{
						"labels":    labels,
						"resources": map[string]any{"cpus": 2, "memory_mib": 1024},
						"image":     map[string]any{"Oci": map[string]any{"reference": image}},
					},
					"active_config": map[string]any{
						"resources": map[string]any{"cpus": 2, "memory_mib": 1024},
					},
				}
				b, _ := json.Marshal(info)
				return resources.CommandResult{Stdout: string(b)}, nil
			}
			if len(args) > 0 && args[0] == "create" {
				exists = true
				status = "Running"
				return resources.CommandResult{}, nil
			}
			if len(args) > 0 && args[0] == "modify" {
				for i, a := range args {
					if a == "--label" && i+1 < len(args) && strings.HasPrefix(args[i+1], "workstation.applied=") {
						appliedLabel = strings.TrimPrefix(args[i+1], "workstation.applied=")
					}
				}
				return resources.CommandResult{}, nil
			}
			if len(args) > 0 && args[0] == "copy" {
				if strings.HasSuffix(args[2], ":/root/guest.ws") {
					copiedConfig = args[2]
				}
				return resources.CommandResult{}, nil
			}
			if len(args) >= 6 && args[0] == "exec" {
				if args[len(args)-2] == "uname" && args[len(args)-1] == "-m" {
					return resources.CommandResult{Stdout: "aarch64\n"}, nil
				}
				return resources.CommandResult{}, nil
			}
			if len(args) > 0 && args[0] == "stop" {
				status = "Stopped"
				return resources.CommandResult{}, nil
			}
			if len(args) > 0 && args[0] == "rm" {
				exists = false
				return resources.CommandResult{}, nil
			}
			return resources.CommandResult{}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	// 1. check before up returns 1
	if code := RunWithClient(context.Background(), string(rawPayload), "check", nil, fake, srv.Client(), &stdout, &stderr); code != 1 {
		t.Fatalf("expected check before up = 1, got %d (%s)", code, stderr.String())
	}

	// 2. up creates, downloads, extracts tar.gz, provisions guest.ws, sets applied label
	stderr.Reset()
	if code := RunWithClient(context.Background(), string(rawPayload), "up", nil, fake, srv.Client(), &stdout, &stderr); code != 0 {
		t.Fatalf("up failed (code %d): %s", code, stderr.String())
	}
	if copiedConfig != "sandbox1:/root/guest.ws" {
		t.Fatalf("expected guest.ws copy, got %q", copiedConfig)
	}

	// 3. check after up returns 0
	if code := RunWithClient(context.Background(), string(rawPayload), "check", nil, fake, srv.Client(), &stdout, &stderr); code != 0 {
		t.Fatalf("check after up failed: %d (%s)", code, stderr.String())
	}

	// 4. stop transitions to Stopped; exec on stopped VM fails
	if code := RunWithClient(context.Background(), string(rawPayload), "stop", nil, fake, srv.Client(), &stdout, &stderr); code != 0 {
		t.Fatalf("stop failed: %d", code)
	}
	stderr.Reset()
	if code := RunWithClient(context.Background(), string(rawPayload), "exec", []string{"id"}, fake, srv.Client(), &stdout, &stderr); code == 0 {
		t.Fatal("expected exec on stopped VM to fail")
	}

	// 5. destroy removes VM
	if code := RunWithClient(context.Background(), string(rawPayload), "destroy", nil, fake, srv.Client(), &stdout, &stderr); code != 0 {
		t.Fatalf("destroy failed: %d", code)
	}
	if exists {
		t.Fatal("expected VM to be destroyed")
	}
}

func TestMicrosandboxRejectsOldVersionAndDowngradeRedirect(t *testing.T) {
	fake := &resources.FakeRunner{
		Handler: func(_ context.Context, _ string, args []string, _ resources.RunOptions) (resources.CommandResult, error) {
			if len(args) == 1 && args[0] == "--version" {
				return resources.CommandResult{Stdout: "msb 0.7.0\n"}, nil
			}
			return resources.CommandResult{}, nil
		},
	}
	raw, _ := json.Marshal(Payload{Name: "sb", CLI: "msb"})
	var stderr bytes.Buffer
	if code := Run(context.Background(), string(raw), "check", nil, fake, nil, &stderr); code == 0 {
		t.Fatal("expected old msb version to be rejected")
	}
	if !strings.Contains(stderr.String(), "0.7.1") {
		t.Fatalf("unexpected error: %q", stderr.String())
	}

	if GuestConfigFilename(`export default defineConfig({})`) != "guest.ts" {
		t.Fatal("expected TS guest config to select guest.ts")
	}
	if GuestConfigFilename(`workstation "guest" {}`) != "guest.ws" {
		t.Fatal("expected WS guest config to select guest.ws")
	}
}
