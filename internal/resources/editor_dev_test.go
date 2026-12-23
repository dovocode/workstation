package resources

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/secrets"
)

func TestEditorExtensionsBatchedInspectInstallRemove(t *testing.T) {
	var listCalls atomic.Int32
	var installed []string
	var removed []string

	runner := &FakeRunner{
		Handler: func(_ context.Context, command string, args []string, _ RunOptions) (CommandResult, error) {
			if command != "code" || len(args) == 0 {
				return CommandResult{ExitCode: 1, Stderr: "unexpected command"}, nil
			}
			switch args[0] {
			case "--list-extensions":
				listCalls.Add(1)
				return CommandResult{ExitCode: 0, Stdout: "golang.go\nESBenp.prettier-vscode\n"}, nil
			case "--install-extension":
				installed = append(installed, args[1])
				return CommandResult{ExitCode: 0}, nil
			case "--uninstall-extension":
				removed = append(removed, args[1])
				return CommandResult{ExitCode: 0}, nil
			default:
				return CommandResult{ExitCode: 1}, nil
			}
		},
	}

	ctx := WithQueryCache(context.Background())
	ext1 := ir.Resource{Kind: ir.KindEditorExtension, Editor: "vscode", Name: "golang.go"}
	ext2 := ir.Resource{Kind: ir.KindEditorExtension, Editor: "vscode", Name: "esbenp.prettier-vscode"}
	ext3 := ir.Resource{Kind: ir.KindEditorExtension, Editor: "vscode", Name: "dbaeumer.vscode-eslint"}

	i1, err := InspectEditorExtension(ctx, ext1, runner)
	if err != nil || !i1.Matches {
		t.Fatalf("ext1 = (%+v, %v)", i1, err)
	}
	i2, err := InspectEditorExtension(ctx, ext2, runner)
	if err != nil || !i2.Matches {
		t.Fatalf("ext2 case-insensitive match failed: (%+v, %v)", i2, err)
	}
	i3, err := InspectEditorExtension(ctx, ext3, runner)
	if err != nil || i3.Present {
		t.Fatalf("ext3 should be absent: (%+v, %v)", i3, err)
	}
	if listCalls.Load() != 1 {
		t.Fatalf("expected 1 batched --list-extensions call, got %d", listCalls.Load())
	}

	if _, err := InstallEditorExtension(ctx, ext3, runner); err != nil {
		t.Fatalf("InstallEditorExtension: %v", err)
	}
	if err := RemoveEditorExtension(ctx, ext1, runner); err != nil {
		t.Fatalf("RemoveEditorExtension: %v", err)
	}
	if len(installed) != 1 || installed[0] != "dbaeumer.vscode-eslint" {
		t.Fatalf("unexpected installed: %v", installed)
	}
	if len(removed) != 1 || removed[0] != "golang.go" {
		t.Fatalf("unexpected removed: %v", removed)
	}
}

func TestSSHAndGitIncludeProvisions(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	runner := &FakeRunner{}

	// SSH Include prepended before existing Host block
	sshMain := filepath.Join(dir, ".ssh", "config")
	_ = os.MkdirAll(filepath.Dir(sshMain), 0o700)
	_ = os.WriteFile(sshMain, []byte("Host existing\n  HostName 10.0.0.1\n"), 0o600)

	sshRes := ir.Resource{
		Kind: ir.KindProvision,
		Name: "ssh-include",
		Operation: &ir.ProvisionOperation{
			Type:   "ssh-include",
			Target: sshMain,
			Source: "config.d/*.conf",
		},
	}
	if _, err := InstallProvision(ctx, sshRes, runner); err != nil {
		t.Fatalf("InstallProvision ssh-include: %v", err)
	}
	rawSSH, _ := os.ReadFile(sshMain)
	if !strings.HasPrefix(string(rawSSH), "Include config.d/*.conf\n") || !strings.Contains(string(rawSSH), "Host existing") {
		t.Fatalf("unexpected ~/.ssh/config: %q", string(rawSSH))
	}

	// Git includeIf appended cleanly without clobbering existing ~/.gitconfig
	gitMain := filepath.Join(dir, ".gitconfig")
	_ = os.WriteFile(gitMain, []byte("[core]\n\teditor = nvim\n"), 0o644)
	gitRes := ir.Resource{
		Kind: ir.KindProvision,
		Name: "git-include-work",
		Operation: &ir.ProvisionOperation{
			Type:   "git-include",
			Target: gitMain,
			Source: "/home/dev/.config/workstation/git/work.gitconfig",
			Key:    "gitdir:~/work/",
		},
	}
	if _, err := InstallProvision(ctx, gitRes, runner); err != nil {
		t.Fatalf("InstallProvision git-include: %v", err)
	}
	rawGit, _ := os.ReadFile(gitMain)
	if !strings.Contains(string(rawGit), `[includeIf "gitdir:~/work/"]`) || !strings.Contains(string(rawGit), "editor = nvim") {
		t.Fatalf("unexpected ~/.gitconfig: %q", string(rawGit))
	}
	// Idempotent second check
	insp, err := InspectProvision(ctx, gitRes, runner)
	if err != nil || !insp.Matches {
		t.Fatalf("expected git-include converged: (%+v, %v)", insp, err)
	}
}

func TestStructuredJSONAndTOMLMergePathLifecycle(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// JSON merge (e.g. ~/.claude.json preserving existing keys + sibling MCP servers)
	jsonPath := filepath.Join(dir, "claude.json")
	_ = os.WriteFile(jsonPath, []byte(`{"theme":"dark","mcpServers":{"keep":{"command":"keep-cli"}}}`+"\n"), 0o644)
	jsonRes := ir.Resource{
		Kind:      ir.KindGeneratedFile,
		Target:    jsonPath,
		Format:    ir.FormatJSON,
		IfExists:  ir.IfExistsMerge,
		MergePath: []string{"mcpServers", "github"},
		Value:     map[string]any{"command": "npx", "args": []any{"-y", "@mcp/github"}},
	}
	if err := InstallGeneratedFile(ctx, jsonRes, false); err != nil {
		t.Fatalf("InstallGeneratedFile json merge: %v", err)
	}
	insp, err := InspectGeneratedFile(ctx, jsonRes)
	if err != nil || !insp.Matches {
		t.Fatalf("InspectGeneratedFile json merge: (%+v, %v)", insp, err)
	}
	raw, _ := os.ReadFile(jsonPath)
	if !strings.Contains(string(raw), `"theme": "dark"`) || !strings.Contains(string(raw), `"keep"`) || !strings.Contains(string(raw), `"github"`) {
		t.Fatalf("unexpected merged json: %s", string(raw))
	}
	if err := RemoveGeneratedFile(ctx, jsonRes, nil, ""); err != nil {
		t.Fatalf("RemoveGeneratedFile json merge: %v", err)
	}
	raw, _ = os.ReadFile(jsonPath)
	if strings.Contains(string(raw), `"github"`) || !strings.Contains(string(raw), `"keep"`) || !strings.Contains(string(raw), `"theme"`) {
		t.Fatalf("unexpected json after remove: %s", string(raw))
	}

	// TOML merge (e.g. ~/.codex/config.toml)
	tomlPath := filepath.Join(dir, "config.toml")
	_ = os.WriteFile(tomlPath, []byte("model = \"gpt-5\"\n"), 0o644)
	tomlRes := ir.Resource{
		Kind:      ir.KindGeneratedFile,
		Target:    tomlPath,
		Format:    ir.FormatTOML,
		IfExists:  ir.IfExistsMerge,
		MergePath: []string{"mcp_servers", "github"},
		Value:     map[string]any{"command": "npx", "args": []any{"-y", "@mcp/github"}},
	}
	if err := InstallGeneratedFile(ctx, tomlRes, false); err != nil {
		t.Fatalf("InstallGeneratedFile toml merge: %v", err)
	}
	rawToml, _ := os.ReadFile(tomlPath)
	if !strings.Contains(string(rawToml), `model = "gpt-5"`) || !strings.Contains(string(rawToml), `[mcp_servers.github]`) {
		t.Fatalf("unexpected merged toml: %s", string(rawToml))
	}
	if err := RemoveGeneratedFile(ctx, tomlRes, nil, ""); err != nil {
		t.Fatalf("RemoveGeneratedFile toml merge: %v", err)
	}
	rawToml, _ = os.ReadFile(tomlPath)
	if strings.Contains(string(rawToml), "mcp_servers.github") || !strings.Contains(string(rawToml), `model = "gpt-5"`) {
		t.Fatalf("unexpected toml after remove: %s", string(rawToml))
	}
}

func TestStructuredDocumentDeepMergeAndDeleteKeysLifecycle(t *testing.T) {
	ctx := secrets.WithResolver(context.Background(), secrets.ResolverFunc(func(_ context.Context, ref secrets.Ref) (string, error) {
		return "resolved-" + ref.Key, nil
	}))
	tmp := t.TempDir()

	// 1. JSON deep-merge with key-order parity, delete_keys, secrets, and user-key preservation.
	jsonPath := filepath.Join(tmp, "settings.json")
	origJSON := "{\n  \"zebra\": true,\n  \"legacy\": \"remove-me\",\n  \"nested\": { \"drop\": 1, \"keep\": 2 },\n  \"env\": { \"USER_VAR\": \"keep\", \"TOKEN\": \"old\" }\n}\n"
	if err := os.WriteFile(jsonPath, []byte(origJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	mode600 := 0o600
	jsonRes := ir.Resource{
		Kind:       ir.KindGeneratedFile,
		Target:     jsonPath,
		Format:     ir.FormatJSON,
		IfExists:   ir.IfExistsMerge,
		Mode:       &mode600,
		DeleteKeys: []string{"legacy", "nested.drop"},
		MergeDefaults: map[string]any{
			"zebra":         "should-not-overwrite",
			"defaultModel":  "muse-spark-1.3",
		},
		Value: map[string]any{
			"disableConnectors": true,
			"env": map[string]any{
				"TOKEN": "new-value",
				"ADDED": "yes",
			},
		},
	}
	backup, err := BackupResource(jsonRes)
	if err != nil || backup == nil {
		t.Fatalf("BackupResource json merge: backup=%v err=%v", backup, err)
	}
	if err := InstallGeneratedFile(ctx, jsonRes, false); err != nil {
		t.Fatalf("InstallGeneratedFile json merge: %v", err)
	}
	insp, err := InspectGeneratedFile(ctx, jsonRes)
	if err != nil || !insp.Present || !insp.Matches {
		t.Fatalf("expected converged json merge, got %+v err=%v", insp, err)
	}
	rawJSON, _ := os.ReadFile(jsonPath)
	var parsed map[string]any
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatal(err)
	}
	if _, exists := parsed["legacy"]; exists {
		t.Fatalf("expected legacy key deleted, got %v", parsed)
	}
	if parsed["zebra"] != true || parsed["defaultModel"] != "muse-spark-1.3" {
		t.Fatalf("expected user key zebra preserved and defaultModel filled, got %v", parsed)
	}
	nestedMap := parsed["nested"].(map[string]any)
	if _, exists := nestedMap["drop"]; exists || nestedMap["keep"].(float64) != 2 {
		t.Fatalf("unexpected nested map: %v", nestedMap)
	}
	envMap := parsed["env"].(map[string]any)
	if envMap["USER_VAR"] != "keep" || envMap["TOKEN"] != "new-value" || envMap["ADDED"] != "yes" {
		t.Fatalf("unexpected env map: %v", envMap)
	}

	// Simulate user editing an unrelated key + reordering keys on disk: still converged!
	reordered := "{\n  \"zebra\": false,\n  \"defaultModel\": \"custom-model\",\n  \"userAdded\": 42,\n  \"disableConnectors\": true,\n  \"nested\": { \"keep\": 2 },\n  \"env\": { \"ADDED\": \"yes\", \"TOKEN\": \"new-value\", \"USER_VAR\": \"keep\" }\n}\n"
	if err := os.WriteFile(jsonPath, []byte(reordered), 0o600); err != nil {
		t.Fatal(err)
	}
	insp, err = InspectGeneratedFile(ctx, jsonRes)
	if err != nil || !insp.Matches {
		t.Fatalf("expected converged after unrelated user edit & key reorder, got %+v err=%v", insp, err)
	}

	// Remove restores overwritten & deleted keys from backup while preserving userAdded & zebra=false!
	if err := RemoveGeneratedFile(ctx, jsonRes, backup, ""); err != nil {
		t.Fatalf("RemoveGeneratedFile json merge: %v", err)
	}
	rawJSON, _ = os.ReadFile(jsonPath)
	parsed = map[string]any{}
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["zebra"] != false || parsed["userAdded"].(float64) != 42 {
		t.Fatalf("expected user edits preserved on removal, got %v", parsed)
	}
	if _, exists := parsed["disableConnectors"]; exists {
		t.Fatalf("expected managed key removed, got %v", parsed)
	}
	if parsed["legacy"] != "remove-me" {
		t.Fatalf("expected deleted legacy key restored from backup, got %v", parsed)
	}
	envMap = parsed["env"].(map[string]any)
	if envMap["TOKEN"] != "old" || envMap["USER_VAR"] != "keep" {
		t.Fatalf("expected overwritten TOKEN restored and USER_VAR preserved, got %v", envMap)
	}
	if _, exists := envMap["ADDED"]; exists {
		t.Fatalf("expected added env key removed, got %v", envMap)
	}

	// 2. TOML deep-merge with delete_keys and secret marker.
	tomlPath := filepath.Join(tmp, "config.toml")
	origTOML := "openai_base_url = \"https://old\"\nmodel = \"gpt-5\"\n\n[features]\nexisting = true\n"
	if err := os.WriteFile(tomlPath, []byte(origTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	tokenRef := secrets.Encode(secrets.Ref{Provider: secrets.ProviderOp, Key: "op://Dev/Codex/token"})
	tomlRes := ir.Resource{
		Kind:       ir.KindGeneratedFile,
		Target:     tomlPath,
		Format:     ir.FormatTOML,
		IfExists:   ir.IfExistsMerge,
		Mode:       &mode600,
		HasSecrets: true,
		DeleteKeys: []string{"openai_base_url"},
		Value: map[string]any{
			"model_provider": "cliproxy",
			"model_providers": map[string]any{
				"cliproxy": map[string]any{
					"experimental_bearer_token": tokenRef,
				},
			},
			"features": map[string]any{
				"code_mode": map[string]any{"enabled": true},
			},
		},
	}
	if b, err := BackupResource(tomlRes); err != nil || b != nil {
		t.Fatalf("secret-bearing merge file must never be backed up, got backup=%v err=%v", b, err)
	}
	if err := InstallGeneratedFile(ctx, tomlRes, false); err != nil {
		t.Fatalf("InstallGeneratedFile toml merge: %v", err)
	}
	insp, err = InspectGeneratedFile(ctx, tomlRes)
	if err != nil || !insp.Matches {
		t.Fatalf("expected converged toml merge, got %+v err=%v", insp, err)
	}
	var parsedToml map[string]any
	rawToml, _ := os.ReadFile(tomlPath)
	if _, err := toml.Decode(string(rawToml), &parsedToml); err != nil {
		t.Fatal(err)
	}
	if _, exists := parsedToml["openai_base_url"]; exists {
		t.Fatalf("expected openai_base_url deleted, got %v", parsedToml)
	}
	if parsedToml["model"] != "gpt-5" || parsedToml["model_provider"] != "cliproxy" {
		t.Fatalf("unexpected top-level toml keys: %v", parsedToml)
	}
	feats := parsedToml["features"].(map[string]any)
	if feats["existing"] != true {
		t.Fatalf("expected existing feature preserved, got %v", feats)
	}
	providers := parsedToml["model_providers"].(map[string]any)
	cliproxy := providers["cliproxy"].(map[string]any)
	if cliproxy["experimental_bearer_token"] != "resolved-op://Dev/Codex/token" {
		t.Fatalf("expected secret resolved in merged toml, got %v", cliproxy)
	}
}

func TestDiscoverSystemdUserEnv(t *testing.T) {
	// Use short temp path under /tmp so macOS Unix socket sun_path stays well under 104 bytes.
	root, err := os.MkdirTemp("/tmp", "ws-sd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	uid := os.Getuid()
	userDir := filepath.Join(root, strconv.Itoa(uid))
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}
	emptyLookup := func(string) (string, bool) { return "", false }

	// Missing bus socket -> nil
	if env := discoverSystemdUserEnv(root, uid, emptyLookup); env != nil {
		t.Fatalf("expected nil without bus socket, got %v", env)
	}

	// Regular file at bus (not a socket) -> nil
	busPath := filepath.Join(userDir, "bus")
	if err := os.WriteFile(busPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if env := discoverSystemdUserEnv(root, uid, emptyLookup); env != nil {
		t.Fatalf("expected nil when bus is regular file, got %v", env)
	}
	_ = os.Remove(busPath)

	// Real Unix socket owned by current uid -> discovers XDG_RUNTIME_DIR
	ln, err := net.Listen("unix", busPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer ln.Close()

	env := discoverSystemdUserEnv(root, uid, emptyLookup)
	if env == nil || env["XDG_RUNTIME_DIR"] != userDir {
		t.Fatalf("expected XDG_RUNTIME_DIR=%q, got %v", userDir, env)
	}

	// Already set XDG_RUNTIME_DIR or DBUS_SESSION_BUS_ADDRESS -> nil
	if got := discoverSystemdUserEnv(root, uid, func(k string) (string, bool) {
		if k == "XDG_RUNTIME_DIR" {
			return "/custom/run", true
		}
		return "", false
	}); got != nil {
		t.Fatalf("expected nil when XDG_RUNTIME_DIR is set, got %v", got)
	}
	if got := discoverSystemdUserEnv(root, uid, func(k string) (string, bool) {
		if k == "DBUS_SESSION_BUS_ADDRESS" {
			return "unix:path=/custom/bus", true
		}
		return "", false
	}); got != nil {
		t.Fatalf("expected nil when DBUS_SESSION_BUS_ADDRESS is set, got %v", got)
	}
}
