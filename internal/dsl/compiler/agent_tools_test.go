package compiler

import (
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/ir"
)

func TestAgentToolsGeneratesPerMachineMarkdownAcrossClients(t *testing.T) {
	ws := `workstation "demo" {}

// Declared BEFORE tools and services to verify finalize() captures the full inventory.
agent_tools "default" {
  clients    = [agents, codex, claude_code, gemini, antigravity, opencode, grok]
  title      = "Demo Tools"
  intro      = "Machine-specific inventory."
  extra_file = "extra.md"
  notes = {
    "agent-python" = "Locked uv Python environment for image and PDF scripts."
    "ripgrep"      = "Fast code search (rg)."
  }
}

symlink "bin/agent-python" -> "~/.local/bin/agent-python"

tools mise {
  ripgrep = "latest"
  jq      = "latest"
}

on darwin {
  tools brew_cask ["zed"]
  launch_agent "com.example.sync" {
    program = "/usr/local/bin/sync"
  }
}

on linux {
  tools apt ["curl"]
  systemd_service "t3code" {
    scope   = user
    program = "/usr/bin/t3"
  }
}

task "check-all" {
  description = "Validate everything"
  command     = "echo"
  args        = ["ok"]
}
`
	files := map[string]string{
		"/repo/workstation.ws": ws,
		"/repo/extra.md":       "## Private Notes\n\nUse `with-secrets` for credentials.\n",
	}

	darwinRes := CompileMemory(files, "/repo/workstation.ws", ir.Context{
		Machine:   "mac-studio",
		Hostname:  "mac-studio.local",
		Platform:  ir.PlatformDarwin,
		Arch:      "arm64",
		Home:      "/Users/dev",
		ConfigDir: "/repo",
	})
	if darwinRes.Bag.HasErrors() {
		t.Fatalf("unexpected darwin compile errors:\n%s", darwinRes.Bag.FormatPretty(darwinRes.Sources))
	}

	wantTargets := []string{
		"/Users/dev/.agents/TOOLS.md",
		"/Users/dev/.codex/TOOLS.md",
		"/Users/dev/.claude/TOOLS.md",
		"/Users/dev/.gemini/TOOLS.md",
		"/Users/dev/.gemini/antigravity-cli/TOOLS.md",
		"/Users/dev/.config/opencode/TOOLS.md",
		"/Users/dev/.grok/TOOLS.md",
	}
	var darwinDoc string
	found := map[string]bool{}
	for _, r := range darwinRes.Config.Resources {
		if r.Kind == ir.KindGeneratedFile && r.Format == ir.FormatText && strings.HasSuffix(r.Target, "TOOLS.md") {
			found[r.Target] = true
			if s, ok := r.Value.(string); ok {
				darwinDoc = s
			}
		}
	}
	for _, target := range wantTargets {
		if !found[target] {
			t.Fatalf("missing generated TOOLS.md target %s", target)
		}
	}
	for _, want := range []string{
		"# Demo Tools",
		"`mac-studio`",
		"`darwin` (`arm64`)",
		"`agent-python` — Locked uv Python environment",
		"`ripgrep` — Fast code search (rg).",
		"`jq`",
		"`zed`",
		"`com.example.sync`",
		"`workstation check-all` — Validate everything",
		"Use `with-secrets` for credentials.",
	} {
		if !strings.Contains(darwinDoc, want) {
			t.Fatalf("expected darwin TOOLS.md to contain %q, got:\n%s", want, darwinDoc)
		}
	}
	if strings.Contains(darwinDoc, "t3code") || strings.Contains(darwinDoc, "`curl`") {
		t.Fatalf("darwin TOOLS.md should not include linux-only resources:\n%s", darwinDoc)
	}

	linuxRes := CompileMemory(files, "/repo/workstation.ws", ir.Context{
		Machine:   "cod",
		Hostname:  "cod.local",
		Platform:  ir.PlatformLinux,
		Arch:      "x86_64",
		Home:      "/home/dev",
		ConfigDir: "/repo",
	})
	if linuxRes.Bag.HasErrors() {
		t.Fatalf("unexpected linux compile errors:\n%s", linuxRes.Bag.FormatPretty(linuxRes.Sources))
	}
	var linuxDoc string
	for _, r := range linuxRes.Config.Resources {
		if r.Kind == ir.KindGeneratedFile && r.Target == "/home/dev/.agents/TOOLS.md" {
			linuxDoc, _ = r.Value.(string)
		}
	}
	for _, want := range []string{"`cod`", "`linux` (`x86_64`)", "`curl`", "`t3code.service` (systemd (user))"} {
		if !strings.Contains(linuxDoc, want) {
			t.Fatalf("expected linux TOOLS.md to contain %q, got:\n%s", want, linuxDoc)
		}
	}
	if strings.Contains(linuxDoc, "`zed`") || strings.Contains(linuxDoc, "com.example.sync") {
		t.Fatalf("linux TOOLS.md should not include darwin-only resources:\n%s", linuxDoc)
	}
}

func TestAgentToolsValidationErrors(t *testing.T) {
	ctx := ir.Context{
		Machine:   "studio",
		Hostname:  "studio.local",
		Platform:  ir.PlatformDarwin,
		Home:      "/Users/dev",
		ConfigDir: "/repo",
	}
	cases := []struct {
		name    string
		src     string
		wantErr string
	}{
		{
			name:    "requires clients or targets",
			src:     `agent_tools "empty" {}`,
			wantErr: "at least one client",
		},
		{
			name: "rejects unknown client",
			src: `agent_tools "bad" {
  clients = [not_a_client]
}`,
			wantErr: "invalid value",
		},
		{
			name: "rejects extra_file outside config_dir",
			src: `agent_tools "escape" {
  clients    = [agents]
  extra_file = "../secret.md"
}`,
			wantErr: "must stay within config_dir",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := CompileMemory(map[string]string{"/repo/workstation.ws": tc.src}, "/repo/workstation.ws", ctx)
			if !res.Bag.HasErrors() {
				t.Fatalf("expected error containing %q, got none", tc.wantErr)
			}
			pretty := res.Bag.FormatPretty(res.Sources)
			if !strings.Contains(pretty, tc.wantErr) {
				t.Fatalf("expected error containing %q, got:\n%s", tc.wantErr, pretty)
			}
		})
	}
}
