package llamaswap

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/resources"
)

func TestRunValidateAndStatusWithFakeServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte("ok"))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen3-coder"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	listen := strings.TrimPrefix(srv.URL, "http://")
	cfgPath := filepath.Join(t.TempDir(), "local.yaml")
	_ = os.WriteFile(cfgPath, []byte("healthCheckTimeout: 60\nmodels: {}\n"), 0o644)

	runner := &resources.FakeRunner{
		Handler: func(_ context.Context, command string, args []string, _ resources.RunOptions) (resources.CommandResult, error) {
			if command == "llama-swap" && len(args) >= 3 && args[0] == "-validate" {
				return resources.CommandResult{ExitCode: 0}, nil
			}
			return resources.CommandResult{ExitCode: 1, Stderr: "unexpected"}, nil
		},
	}

	payload, _ := json.Marshal(Payload{
		Name:       "local-llm",
		Binary:     "llama-swap",
		ConfigPath: cfgPath,
		Listen:     listen,
	})

	var out, errBuf bytes.Buffer
	if rc := Run(context.Background(), string(payload), "status", nil, runner, &out, &errBuf); rc != 0 {
		t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "healthy") {
		t.Fatalf("expected healthy output, got %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := Run(context.Background(), string(payload), "models", nil, runner, &out, &errBuf); rc != 0 {
		t.Fatalf("models rc=%d stderr=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "qwen3-coder") {
		t.Fatalf("expected model list output, got %q", out.String())
	}
}

func TestHostLlamaSwapValidateGeneratedYAML(t *testing.T) {
	bin, err := exec.LookPath("llama-swap")
	if err != nil {
		t.Skip("llama-swap not installed on host")
	}
	cfgPath := filepath.Join(t.TempDir(), "llama-swap.yaml")
	yamlDoc := `healthCheckTimeout: 120
macros:
  llama_server: /opt/homebrew/bin/llama-server
models:
  qwen3-coder:
    cmd: ${llama_server} --port ${PORT} -m /tmp/model.gguf
    aliases:
      - coder
    ttl: 300
    checkEndpoint: /health
    env:
      - GGML_METAL_ENABLE_DEBUG=0
groups:
  coding:
    swap: true
    exclusive: true
    persistent: false
    members:
      - qwen3-coder
`
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(Payload{
		Name:       "validate-test",
		Binary:     bin,
		ConfigPath: cfgPath,
		Listen:     "127.0.0.1:8080",
	})
	var out, errBuf bytes.Buffer
	if rc := Run(context.Background(), string(payload), "validate", nil, &resources.ProcessRunner{}, &out, &errBuf); rc != 0 {
		t.Fatalf("real llama-swap -validate failed (rc=%d): %s", rc, errBuf.String())
	}
}
