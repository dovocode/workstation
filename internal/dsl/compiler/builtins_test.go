package compiler

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/dsl/format"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/render"
	"github.com/dovocode/workstation/internal/secrets"
)

func TestAllBuiltInExtensionsCompileAndFormat(t *testing.T) {
	src := `workstation "full-stack" {
  managers {
    darwin = brew
    linux  = apt
  }
}

let qwen = download "qwen3-coder" {
  source = "hf:Qwen/Qwen3-Coder-30B-GGUF/qwen3-q4.gguf@main"
  target = "~/.local/share/models/qwen3-q4.gguf"
  token  = secret.op("op://Dev/HuggingFace/token")
}

let skills = git_repo "agent-skills" {
  url    = "https://github.com/org/skills.git"
  target = "~/src/skills"
  ref    = "v1.4.0"
  depth  = 1
}

file dotenv "~/.config/app/.env" {
  mode = 0o600
  values = {
    API_KEY = secret.op("op://Dev/OpenAI/credential")
    KC_KEY  = secret.keychain("npm", "dominic")
    PASS    = secret.pass("dev/token")
    ENV_VAR = secret.env("MY_SECRET")
  }
}

let llm = llama_swap "local-llm" {
  version = "v277"
  listen  = "127.0.0.1:8080"
  macros = {
    llama_server = "/opt/homebrew/bin/llama-server"
  }

  model "qwen3-coder" {
    file    = qwen
    cmd     = "${llama_server} --port ${PORT} -m ${MODEL} -ngl 99"
    aliases = ["coder"]
    ttl     = 300
    check_endpoint = "/health"
  }

  group "coding" {
    swap      = true
    exclusive = true
    members   = ["qwen3-coder"]
  }
}

mcp_server "github" {
  clients = [claude_code, cursor, vscode, codex, antigravity]
  command = "npx"
  args    = ["-y", "@modelcontextprotocol/server-github"]
  env     = { GITHUB_TOKEN = secret.op("op://Dev/GitHub/mcp-token") }
}

mcp_server "linear" {
  clients = [claude_code, cursor]
  url     = "https://mcp.linear.app/sse"
  headers = { Authorization = "Bearer ${secret.op("op://Dev/Linear/key")}" }
}

editor_extensions vscode ["golang.go", "esbenp.prettier-vscode"] {
  ownership = own
}

ssh_config "work" {
  host "studio" {
    hostname      = "studio.netbird.cloud"
    user          = "dominic"
    port          = 22
    identity_file = "~/.ssh/id_ed25519"
    forward_agent = true
  }
}

git_config "work" {
  include_if = "gitdir:~/work/"
  user {
    name        = "Dominic"
    email       = "dominic@example.com"
    signing_key = "~/.ssh/id_ed25519.pub"
  }
  settings = {
    "gpg.format"     = "ssh"
    "commit.gpgsign" = "true"
  }
}

netbird "mesh" {
  profile               = "work"
  management_url        = "https://api.netbird.io:443"
  hostname              = ctx.machine
  setup_key             = secret.op("op://Dev/NetBird/setup-key")
  allow_server_ssh      = true
  disable_client_routes = false
}

tailscale "ts" {
  hostname = ctx.machine
  serve "llm" {
    https_port = 8443
    target     = "http://127.0.0.1:8080"
    depends_on = [llm]
  }
}
`
	ctx := ir.Context{
		Machine:   "studio",
		Hostname:  "studio.local",
		Platform:  ir.PlatformDarwin,
		Home:      "/Users/dev",
		ConfigDir: "/Users/dev/setup",
	}

	// Verify formatter round-trip is idempotent.
	formatted, fbag := format.Source("workstation.ws", src)
	if fbag.HasErrors() {
		t.Fatalf("format errors: %s", fbag.FormatPretty(map[string]string{"workstation.ws": src}))
	}
	formatted2, fbag2 := format.Source("workstation.ws", formatted)
	if fbag2.HasErrors() || formatted2 != formatted {
		t.Fatalf("formatter not idempotent")
	}

	res := CompileMemory(map[string]string{"/Users/dev/setup/workstation.ws": formatted}, "/Users/dev/setup/workstation.ws", ctx)
	if res.Bag.HasErrors() {
		t.Fatalf("compile errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}

	// Check key resources and tasks were emitted cleanly.
	byID := map[string]ir.Resource{}
	for _, r := range res.Config.Resources {
		byID[ir.ResourceID(r)] = r
	}
	for _, wantID := range []string{
		"download:qwen3-coder",
		"download:llama-swap-local-llm-bin",
		"git-repo:agent-skills",
		"file:/Users/dev/.config/app/.env",
		"file:/Users/dev/.config/workstation/llama-swap/local-llm.yaml",
		"launch-agent:dev.workstation.llama-swap.local-llm",
		"file-merge:/Users/dev/.claude.json#mcpServers.github",
		"file-merge:/Users/dev/.codex/config.toml#mcp_servers.github",
		"file-merge:/Users/dev/.gemini/antigravity/mcp_config.json#mcpServers.github",
		"editor-extension:vscode:golang.go",
		"editor-extension:vscode:esbenp.prettier-vscode",
		"file:/Users/dev/.ssh/config.d/work.conf",
		"file:/Users/dev/.config/workstation/git/work.gitconfig",
		"provision:git-config-include-work",
		"provision:netbird-mesh",
		"provision:tailscale-ts",
	} {
		if _, ok := byID[wantID]; !ok {
			t.Errorf("missing expected resource %q", wantID)
		}
	}

	envFile := byID["file:/Users/dev/.config/app/.env"]
	if !envFile.HasSecrets || envFile.Mode == nil || *envFile.Mode != 0o600 {
		t.Fatalf("expected secret file HasSecrets=true mode=0600, got %+v", envFile)
	}
	claudeGithub := byID["file-merge:/Users/dev/.claude.json#mcpServers.github"]
	if !claudeGithub.HasSecrets || !secrets.ContainsAny(claudeGithub.Value) {
		t.Fatalf("expected mcp_server github to track HasSecrets")
	}

	for _, wantTask := range []string{
		"local-llm:validate", "local-llm:status", "local-llm:models",
		"mesh:status", "mesh:up", "mesh:down", "mesh:networks",
		"ts:status", "ts:up", "ts:serve",
	} {
		if _, ok := res.Config.Tasks[wantTask]; !ok {
			t.Errorf("missing expected task %q", wantTask)
		}
	}

	// Render the compiled llama_swap YAML and validate it with the host llama-swap binary when installed.
	llamaRes := byID["file:/Users/dev/.config/workstation/llama-swap/local-llm.yaml"]
	renderedYAML, err := render.GeneratedFile(llamaRes)
	if err != nil {
		t.Fatalf("render llama_swap yaml: %v", err)
	}
	if !strings.Contains(renderedYAML, "${llama_server} --port ${PORT} -m /Users/dev/.local/share/models/qwen3-q4.gguf") {
		t.Fatalf("unexpected rendered llama_swap YAML:\n%s", renderedYAML)
	}
	if bin, err := exec.LookPath("llama-swap"); err == nil {
		tmpYAML := filepath.Join(t.TempDir(), "local-llm.yaml")
		if err := os.WriteFile(tmpYAML, []byte(renderedYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(bin, "-validate", "-config", tmpYAML).CombinedOutput(); err != nil {
			t.Fatalf("compiled llama_swap YAML failed host llama-swap -validate: %v\n%s\nYAML:\n%s", err, string(out), renderedYAML)
		}
	}
}

func TestBuiltInExtensionsStaticValidationErrors(t *testing.T) {
	ctx := ir.Context{
		Machine:   "studio",
		Hostname:  "studio.local",
		Platform:  ir.PlatformDarwin,
		Home:      "/Users/dev",
		ConfigDir: "/Users/dev/setup",
	}

	cases := []struct {
		name    string
		src     string
		wantErr string
	}{
		{
			name: "secret file rejects 0644",
			src: `file dotenv "~/.env" {
  mode = 0o644
  values = { K = secret.op("op://Dev/App/key") }
}`,
			wantErr: "group- or world-readable",
		},
		{
			name: "invalid op ref rejected",
			src: `file dotenv "~/.env" {
  values = { K = secret.op("invalid-ref") }
}`,
			wantErr: "invalid 1Password secret reference",
		},
		{
			name: "llama_swap unknown group member rejected",
			src: `llama_swap "llm" {
  model "a" { cmd = "llama-server" }
  group "g" { members = ["missing"] }
}`,
			wantErr: `unknown model "missing"`,
		},
		{
			name: "mcp_server rejects both command and url",
			src: `mcp_server "bad" {
  clients = [cursor]
  command = "npx"
  url     = "https://example.com/sse"
}`,
			wantErr: "either 'command' (stdio) or 'url'",
		},
		{
			name: "download rejects non-loopback http",
			src: `download "bad" {
  source = "http://example.com/file.bin"
  target = "~/.local/bin/file"
}`,
			wantErr: "only allowed on loopback",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := CompileMemory(map[string]string{"/Users/dev/setup/workstation.ws": tc.src}, "/Users/dev/setup/workstation.ws", ctx)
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

func TestFileMiseSupportsEnv(t *testing.T) {
	ctx := ir.Context{
		Machine:   "studio",
		Hostname:  "studio.local",
		Platform:  ir.PlatformDarwin,
		Home:      "/Users/dev",
		ConfigDir: "/Users/dev/setup",
	}
	src := `tools mise { node = "26.8.1" }
file mise "~/.config/mise/config.toml" {
  tools = { node = "26.8.1" }
  env = { ANDROID_CLI_BIN = "${ctx.home}/.local/bin/android" }
  settings = { experimental = true }
}`
	res := CompileMemory(map[string]string{"/Users/dev/setup/workstation.ws": src}, "/Users/dev/setup/workstation.ws", ctx)
	if res.Bag.HasErrors() {
		t.Fatalf("unexpected compile errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}
	if len(res.Config.Resources) != 2 {
		t.Fatalf("expected 2 resources, got %d", len(res.Config.Resources))
	}
	val, ok := res.Config.Resources[1].Value.(map[string]any)
	if !ok {
		t.Fatalf("expected map value, got %T", res.Config.Resources[0].Value)
	}
	envMap, ok := val["env"].(map[string]any)
	if !ok || envMap["ANDROID_CLI_BIN"] != "/Users/dev/.local/bin/android" {
		t.Fatalf("expected mise env to be preserved, got %#v", val["env"])
	}
}

func TestCtxArchUserFileMergeAndLlamaSwapConfigPath(t *testing.T) {
	ctx := ir.Context{
		Machine:   "studio",
		Hostname:  "studio.local",
		Platform:  ir.PlatformDarwin,
		Arch:      "arm64",
		User:      "dominic",
		Home:      "/Users/dev",
		ConfigDir: "/Users/dev/setup",
	}
	src := `workstation "tier12" {}

file json "~/.claude/settings.json" {
  if_exists = merge
  mode      = 0o600
  delete_keys = ["legacy_flag", "nested.old"]
  value = {
    arch = ctx.arch
    user = ctx.user
    env = {
      ANTHROPIC_BASE_URL = "https://proxy.example"
    }
  }
}

file toml "~/.codex/config.toml" {
  if_exists   = merge
  mode        = 0o600
  delete_keys = ["openai_base_url"]
  value = {
    model_provider = "cliproxy"
    features = { code_mode = { enabled = true } }
  }
}

llama_swap "custom" {
  config_path = "~/.config/llama-swap/custom.yaml"
  version     = "v277"
  model "demo" {
    cmd = "llama-server --port ${PORT}"
  }
}
`
	res := CompileMemory(map[string]string{"/Users/dev/setup/workstation.ws": src}, "/Users/dev/setup/workstation.ws", ctx)
	if res.Bag.HasErrors() {
		t.Fatalf("unexpected compile errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}

	var foundClaude, foundCodex, foundLlamaCfg, foundLlamaSvc, foundLlamaBin bool
	for _, r := range res.Config.Resources {
		switch {
		case r.Kind == ir.KindGeneratedFile && r.Target == "/Users/dev/.claude/settings.json":
			foundClaude = true
			if r.IfExists != ir.IfExistsMerge {
				t.Fatalf("expected claude if_exists=merge, got %s", r.IfExists)
			}
			if len(r.DeleteKeys) != 2 || r.DeleteKeys[0] != "legacy_flag" || r.DeleteKeys[1] != "nested.old" {
				t.Fatalf("unexpected claude delete_keys: %#v", r.DeleteKeys)
			}
			m := r.Value.(map[string]any)
			if m["arch"] != "arm64" || m["user"] != "dominic" {
				t.Fatalf("expected ctx.arch=arm64 and ctx.user=dominic, got %#v", m)
			}
		case r.Kind == ir.KindGeneratedFile && r.Target == "/Users/dev/.codex/config.toml":
			foundCodex = true
			if r.IfExists != ir.IfExistsMerge || len(r.DeleteKeys) != 1 || r.DeleteKeys[0] != "openai_base_url" {
				t.Fatalf("unexpected codex resource: %#v", r)
			}
		case r.Kind == ir.KindGeneratedFile && r.Target == "/Users/dev/.config/llama-swap/custom.yaml":
			foundLlamaCfg = true
		case r.Kind == ir.KindLaunchAgent && r.Label == "dev.workstation.llama-swap.custom":
			foundLlamaSvc = true
			joined := strings.Join(r.Args, " ")
			if !strings.Contains(joined, "-config /Users/dev/.config/llama-swap/custom.yaml") {
				t.Fatalf("expected LaunchAgent args to use custom config_path, got %v", r.Args)
			}
		case r.Kind == ir.KindDownload && r.Name == "llama-swap-custom-bin":
			foundLlamaBin = true
			if !strings.Contains(r.Source, "darwin_arm64") {
				t.Fatalf("expected llama-swap download to use ctx.arch, got %s", r.Source)
			}
		}
	}
	if !foundClaude || !foundCodex || !foundLlamaCfg || !foundLlamaSvc || !foundLlamaBin {
		t.Fatalf("missing expected resources: claude=%v codex=%v cfg=%v svc=%v bin=%v", foundClaude, foundCodex, foundLlamaCfg, foundLlamaSvc, foundLlamaBin)
	}

	// Validation error cases for merge & delete_keys.
	errCases := []struct {
		name    string
		src     string
		wantErr string
	}{
		{
			name: "delete_keys requires merge",
			src: `file json "~/.app.json" {
  delete_keys = ["old"]
  value = { a = 1 }
}`,
			wantErr: "'delete_keys' requires 'if_exists = merge'",
		},
		{
			name: "json merge requires map",
			src: `file json "~/.app.json" {
  if_exists = merge
  value = [1, 2, 3]
}`,
			wantErr: "requires a map value",
		},
		{
			name: "yaml rejects merge",
			src: `file yaml "~/.app.yaml" {
  if_exists = merge
  value = { a = 1 }
}`,
			wantErr: "only valid for file dotenv, json, or toml",
		},
		{
			name: "invalid delete_keys path",
			src: `file toml "~/.app.toml" {
  if_exists   = merge
  delete_keys = ["a..b"]
  value = { a = 1 }
}`,
			wantErr: "invalid delete_keys entry",
		},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			r := CompileMemory(map[string]string{"/Users/dev/setup/workstation.ws": tc.src}, "/Users/dev/setup/workstation.ws", ctx)
			if !r.Bag.HasErrors() || !strings.Contains(r.Bag.FormatPretty(r.Sources), tc.wantErr) {
				t.Fatalf("expected error containing %q, got:\n%s", tc.wantErr, r.Bag.FormatPretty(r.Sources))
			}
		})
	}
}

func TestReadJsonReadTomlAndMergeDefaults(t *testing.T) {
	ctx := ir.Context{
		Machine:   "studio",
		Hostname:  "studio.local",
		Platform:  ir.PlatformDarwin,
		Arch:      "arm64",
		User:      "dominic",
		Home:      "/Users/dev",
		ConfigDir: "/Users/dev/setup",
	}
	files := map[string]string{
		"/Users/dev/setup/auth.json":   `{"claude":"tok-claude","nested":{"count":3}}`,
		"/Users/dev/setup/defs.toml":   "model = \"muse-spark-1.3\"\n",
		"/Users/dev/setup/workstation.ws": `workstation "read-test" {}
let auth = read_json("auth.json")
let defs = read_toml("defs.toml")

file json "~/.config/muse/settings.json" {
  if_exists = merge
  mode      = 0o600
  defaults  = { model = defs.model }
  value = {
    token = auth.claude
    count = auth.nested.count
  }
}
`,
	}
	res := CompileMemory(files, "/Users/dev/setup/workstation.ws", ctx)
	if res.Bag.HasErrors() {
		t.Fatalf("unexpected compile errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}
	r := res.Config.Resources[0]
	if r.MergeDefaults["model"] != "muse-spark-1.3" {
		t.Fatalf("expected merge defaults model, got %#v", r.MergeDefaults)
	}
	val := r.Value.(map[string]any)
	if val["token"] != "tok-claude" || val["count"] != int64(3) {
		t.Fatalf("unexpected read_json values: %#v", val)
	}

	// Reject path traversal outside config_dir.
	bad := CompileMemory(map[string]string{
		"/Users/dev/setup/workstation.ws": `let x = read_json("../secret.json")`,
	}, "/Users/dev/setup/workstation.ws", ctx)
	if !bad.Bag.HasErrors() || !strings.Contains(bad.Bag.FormatPretty(bad.Sources), "escapes config_dir") {
		t.Fatalf("expected path escape error, got:\n%s", bad.Bag.FormatPretty(bad.Sources))
	}
}
