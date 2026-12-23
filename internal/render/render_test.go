package render

import (
	"context"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/ir"
)

func TestMergeAndRestoreDotenv(t *testing.T) {
	original := "# user comment\nexport KEEP=1 # inline\r\nAPI_KEY=\"old\" # secret\r\n"
	merged, err := MergeDotenv(original, map[string]any{
		"API_KEY": "new-val",
		"ADDED":   "hello world",
	})
	if err != nil {
		t.Fatalf("MergeDotenv failed: %v", err)
	}
	wantMerged := "# user comment\nexport KEEP=1 # inline\r\nAPI_KEY='new-val' # secret\r\nADDED='hello world'\r\n"
	if merged != wantMerged {
		t.Fatalf("merged mismatch:\ngot:  %q\nwant: %q", merged, wantMerged)
	}

	restored, err := RestoreDotenv(merged, original, map[string]any{
		"API_KEY": "new-val",
		"ADDED":   "hello world",
	})
	if err != nil {
		t.Fatalf("RestoreDotenv failed: %v", err)
	}
	if restored != original {
		t.Fatalf("restored mismatch:\ngot:  %q\nwant: %q", restored, original)
	}
}

func TestDotenvRejectsInvalidSyntaxAndDuplicates(t *testing.T) {
	if _, err := MergeDotenv("A=1\nA=2\n", map[string]any{"B": "3"}); err == nil {
		t.Fatal("expected duplicate key error")
	}
	if _, err := MergeDotenv("", map[string]any{"A": "bad'quote"}); err == nil {
		t.Fatal("expected single-quote rejection")
	}
}

func TestRenderStructuredFormats(t *testing.T) {
	tomlOut, err := GeneratedFile(ir.Resource{
		Kind:   ir.KindGeneratedFile,
		Format: ir.FormatTOML,
		Value:  map[string]any{"tools": map[string]any{"node": "22.14.0"}},
	})
	if err != nil || !strings.Contains(tomlOut, `node = "22.14.0"`) || !strings.HasSuffix(tomlOut, "\n") {
		t.Fatalf("unexpected TOML output: %q err=%v", tomlOut, err)
	}

	jsonOut, err := GeneratedFile(ir.Resource{
		Kind:   ir.KindGeneratedFile,
		Format: ir.FormatJSON,
		Value:  map[string]any{"cmd": "a && b > c"},
	})
	if err != nil || strings.Contains(jsonOut, `\u0026`) || !strings.Contains(jsonOut, "a && b > c") {
		t.Fatalf("unexpected JSON output (HTML escaping leak?): %q err=%v", jsonOut, err)
	}

	yamlOut, err := GeneratedFile(ir.Resource{
		Kind:   ir.KindGeneratedFile,
		Format: ir.FormatYAML,
		Value:  map[string]any{"name": "dev", "ports": []any{8080, 9090}},
	})
	if err != nil || !strings.Contains(yamlOut, "name: dev") {
		t.Fatalf("unexpected YAML output: %q err=%v", yamlOut, err)
	}

	rendered := "{\n  // note\n  \"a\": 1\n}"
	jsoncOut, err := GeneratedFile(ir.Resource{
		Kind:            ir.KindGeneratedFile,
		Format:          ir.FormatJSONC,
		RenderedContent: &rendered,
	})
	if err != nil || jsoncOut != rendered+"\n" {
		t.Fatalf("unexpected JSONC output: %q err=%v", jsoncOut, err)
	}
}

func TestRenderLaunchAgent(t *testing.T) {
	keepAlive := true
	got := LaunchAgent(ir.Resource{
		Kind:        ir.KindLaunchAgent,
		Label:       "com.example.sync",
		Program:     "/usr/local/bin/sync",
		Args:        []string{"--flag", "a&b<c>"},
		KeepAlive:   &keepAlive,
		Environment: map[string]string{"Z": "2", "A": "1"},
		StdoutPath:  "/tmp/out.log",
	})
	for _, want := range []string{
		`<string>com.example.sync</string>`,
		`<string>a&amp;b&lt;c&gt;</string>`,
		`<key>RunAtLoad</key>`,
		`<key>KeepAlive</key>`,
		`<key>A</key>`,
		`<key>Z</key>`,
		`<key>StandardOutPath</key>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in plist:\n%s", want, got)
		}
	}
	if strings.Index(got, "<key>A</key>") > strings.Index(got, "<key>Z</key>") {
		t.Errorf("expected sorted EnvironmentVariables:\n%s", got)
	}
}

func TestRenderSystemdService(t *testing.T) {
	got, err := SystemdService(ir.Resource{
		Kind:        ir.KindSystemdService,
		Name:        "sync.service",
		Scope:       ir.SystemdUser,
		Program:     "/usr/local/bin/sync",
		Args:        []string{`--msg`, `hi "world"`},
		Environment: map[string]string{"MODE": "prod"},
	})
	if err != nil {
		t.Fatalf("SystemdService failed: %v", err)
	}
	want := strings.Join([]string{
		"[Unit]",
		"Description=sync.service",
		"",
		"[Service]",
		`ExecStart="/usr/local/bin/sync" "--msg" "hi \"world\""`,
		`Environment="MODE=prod"`,
		"Restart=on-failure",
		"",
		"[Install]",
		"WantedBy=default.target",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("systemd mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestValidateShellContent(t *testing.T) {
	res := ir.Resource{Kind: ir.KindGeneratedFile, Format: ir.FormatSh, Target: "/tmp/test.sh"}
	if err := ValidateShellContent(context.Background(), res, "export FOO='bar'\n"); err != nil {
		t.Fatalf("valid sh rejected: %v", err)
	}
	if err := ValidateShellContent(context.Background(), res, "if [ 1 -eq 1 ]; then\n"); err == nil {
		t.Fatal("invalid sh accepted")
	}
}
