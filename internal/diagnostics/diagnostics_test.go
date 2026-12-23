package diagnostics

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/dsl/compiler"
	"github.com/dovocode/workstation/internal/ir"
)

func TestDiagnoseCoversNewBuiltinsAndSecretProviders(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	llamaBin := filepath.Join(t.TempDir(), "llama-swap")

	// Create fake executables for git, code, op, security, llama-swap; leave cursor, pass, netbird, tailscale missing.
	for _, p := range []string{
		filepath.Join(binDir, "git"),
		filepath.Join(binDir, "code"),
		filepath.Join(binDir, "op"),
		filepath.Join(binDir, "security"),
		llamaBin,
	} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	ctx := ir.Context{
		Machine:   "studio",
		Hostname:  "studio.local",
		Platform:  ir.PlatformDarwin,
		Arch:      "arm64",
		User:      "dominic",
		Home:      home,
		ConfigDir: home,
	}
	src := `workstation "diag-test" {}

git_repo "skills" {
  url    = "https://github.com/org/skills.git"
  target = "~/src/skills"
  ref    = "main"
}

editor_extensions vscode ["golang.go"]
editor_extensions cursor ["ms-python.python"]

file dotenv "~/.config/app/.env" {
  values = {
    A = secret.keychain("svc", "acct")
    B = secret.pass("dev/token")
  }
}

llama_swap "llm" {
  binary = "` + llamaBin + `"
  model "demo" {
    cmd = "llama-server --port ${PORT}"
  }
}

netbird "mesh" {
  setup_key = secret.op("op://Dev/NetBird/setup-key")
}

tailscale "ts" {
  serve "llm" {
    https_port = 8443
    target     = "http://127.0.0.1:8080"
  }
}
`
	compiled := compiler.CompileMemory(map[string]string{filepath.Join(home, "workstation.ws"): src}, filepath.Join(home, "workstation.ws"), ctx)
	if compiled.Bag.HasErrors() {
		t.Fatalf("compile failed:\n%s", compiled.Bag.FormatPretty(compiled.Sources))
	}

	msgs, err := Diagnose(*compiled.Config, binDir)
	if err != nil {
		t.Fatalf("Diagnose failed: %v", err)
	}
	joined := strings.Join(msgs, "\n")

	wantLines := []string{
		"OK git (git_repo)",
		"MISSING cursor (editor_extensions:cursor)",
		"OK code (editor_extensions:vscode)",
		"OK security (secret.keychain)",
		"OK op (secret.op)",
		"MISSING pass (secret.pass)",
		"OK " + llamaBin + " (llama_swap:llm)",
		"MISSING netbird (netbird:mesh)",
		"MISSING tailscale (tailscale:ts)",
	}
	for _, want := range wantLines {
		if !strings.Contains(joined, want) {
			t.Errorf("expected doctor output to contain %q, got:\n%s", want, joined)
		}
	}

	// Verify Linux uses secret-tool for secret.keychain.
	linuxCtx := ctx
	linuxCtx.Platform = ir.PlatformLinux
	linuxCompiled := compiler.CompileMemory(map[string]string{filepath.Join(home, "workstation.ws"): `
file dotenv "~/.env" {
  values = { K = secret.keychain("svc") }
}
`}, filepath.Join(home, "workstation.ws"), linuxCtx)
	if linuxCompiled.Bag.HasErrors() {
		t.Fatalf("linux compile failed:\n%s", linuxCompiled.Bag.FormatPretty(linuxCompiled.Sources))
	}
	linuxMsgs, err := Diagnose(*linuxCompiled.Config, binDir)
	if err != nil {
		t.Fatalf("linux Diagnose failed: %v", err)
	}
	if !strings.Contains(strings.Join(linuxMsgs, "\n"), "MISSING secret-tool (secret.keychain)") {
		t.Fatalf("expected Linux secret-tool check, got:\n%s", strings.Join(linuxMsgs, "\n"))
	}
}
