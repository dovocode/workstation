package extensions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/ir"
)

func writeFakeSubprocessExtension(t *testing.T, dir string) (exePath, digest string) {
	t.Helper()
	exePath = filepath.Join(dir, "workstation-ext-kv")
	script := `#!/bin/sh
set -eu
REQ=$(cat)
STATE_FILE="${EXT_STATE_DIR}/entry.txt"
case "$REQ" in
  *'"action":"describe"'*)
    printf '%s\n' '{"protocol":1,"name":"kv","version":"1.0.0","resources":{"entry":{"description":"Key-value entry","fields":{"value":{"type":"string","required":true},"count":{"type":"int"}}}}}'
    ;;
  *'"action":"inspect"'*)
    if [ -f "$STATE_FILE" ]; then
      CUR=$(cat "$STATE_FILE")
      case "$REQ" in
        *"\"value\":\"$CUR\""*)
          printf '%s\n' '{"protocol":1,"present":true,"matches":true,"installedHash":"h-match","detail":"converged"}'
          ;;
        *)
          printf '%s\n' '{"protocol":1,"present":true,"matches":false,"installedHash":"h-drift","detail":"drifted"}'
          ;;
      esac
    else
      printf '%s\n' '{"protocol":1,"present":false,"matches":false,"detail":"missing"}'
    fi
    ;;
  *'"action":"apply"'*)
    mkdir -p "${EXT_STATE_DIR}"
    VAL=$(printf '%s' "$REQ" | sed -n 's/.*"value":"\([^"]*\)".*/\1/p')
    printf '%s' "$VAL" > "$STATE_FILE"
    printf '%s\n' '{"protocol":1,"changed":true,"installedHash":"h-match","detail":"applied"}'
    ;;
  *'"action":"remove"'*)
    rm -f "$STATE_FILE"
    printf '%s\n' '{"protocol":1,"removed":true}'
    ;;
  *)
    printf '%s\n' '{"protocol":1,"error":"unknown action"}'
    ;;
esac
`
	if err := os.WriteFile(exePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(script))
	return exePath, hex.EncodeToString(sum[:])
}

func TestSubprocessProtocolLifecycleAndSHA256Verification(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	exePath, digest := writeFakeSubprocessExtension(t, dir)

	spec := ir.ExtensionSpec{
		Name:        "kv",
		Command:     exePath,
		SHA256:      digest,
		Environment: map[string]string{"EXT_STATE_DIR": stateDir},
	}
	irCtx := ir.Context{
		Machine:   "dev",
		Hostname:  "dev.local",
		Platform:  ir.PlatformDarwin,
		Home:      dir,
		ConfigDir: dir,
	}

	// 1. Describe with valid SHA-256
	schema, err := Describe(context.Background(), spec, irCtx)
	if err != nil {
		t.Fatalf("Describe failed: %v", err)
	}
	if schema.Name != "kv" || schema.Version != "1.0.0" {
		t.Fatalf("unexpected schema: %+v", schema)
	}
	if _, ok := schema.Resources["entry"]; !ok {
		t.Fatalf("expected entry resource schema, got %+v", schema.Resources)
	}

	// 2. Fail closed on SHA-256 mismatch
	badSpec := spec
	badSpec.SHA256 = strings.Repeat("0", 64)
	if _, err := Describe(context.Background(), badSpec, irCtx); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}

	// 3. Inspect -> Apply -> Inspect (match) -> Inspect (drift) -> Remove -> Inspect (absent)
	res := ir.Resource{
		Kind:          ir.KindExtension,
		Extension:     "kv",
		ExtensionType: "entry",
		Name:          "greeting",
		Properties:    map[string]any{"value": "hello", "count": 2},
		ExtensionSpec: &spec,
		ExtensionCtx:  &irCtx,
	}

	ins0, err := Inspect(context.Background(), res)
	if err != nil || ins0.Present || ins0.Matches {
		t.Fatalf("expected initially absent, got %+v err=%v", ins0, err)
	}

	app, err := Apply(context.Background(), res)
	if err != nil || !app.Changed || app.InstalledHash != "h-match" {
		t.Fatalf("Apply failed: %+v err=%v", app, err)
	}

	ins1, err := Inspect(context.Background(), res)
	if err != nil || !ins1.Present || !ins1.Matches {
		t.Fatalf("expected present+matches after apply, got %+v err=%v", ins1, err)
	}

	// Change desired value -> detects drift
	drifted := res
	drifted.Properties = map[string]any{"value": "updated"}
	ins2, err := Inspect(context.Background(), drifted)
	if err != nil || !ins2.Present || ins2.Matches {
		t.Fatalf("expected present+drift, got %+v err=%v", ins2, err)
	}

	// Remove
	rem, err := Remove(context.Background(), res, app.InstalledHash)
	if err != nil || !rem.Removed {
		t.Fatalf("Remove failed: %+v err=%v", rem, err)
	}

	ins3, err := Inspect(context.Background(), res)
	if err != nil || ins3.Present {
		t.Fatalf("expected absent after remove, got %+v err=%v", ins3, err)
	}
}

func TestValidatePropertiesAndSchemaCache(t *testing.T) {
	schema := Schema{
		Protocol: ProtocolVersion,
		Name:     "acme",
		Resources: map[string]ResourceSchema{
			"widget": {
				Fields: map[string]FieldSchema{
					"title":   {Type: "string", Required: true},
					"retries": {Type: "int"},
					"enabled": {Type: "bool"},
					"tags":    {Type: "list"},
					"meta":    {Type: "map"},
				},
			},
		},
	}

	// Valid properties
	validProps := map[string]any{
		"title":   "demo",
		"retries": 3,
		"enabled": true,
		"tags":    []any{"a", "b"},
		"meta":    map[string]any{"k": "v"},
	}
	if issues := ValidateProperties(schema, "widget", validProps); len(issues) != 0 {
		t.Fatalf("expected no validation issues, got %+v", issues)
	}

	// Unknown resource type
	if issues := ValidateProperties(schema, "unknown", nil); len(issues) != 1 || !strings.Contains(issues[0].Message, "does not define resource type") {
		t.Fatalf("expected unknown resource type issue, got %+v", issues)
	}

	// Missing required field, unknown field, and type mismatch
	badProps := map[string]any{
		"retries": "not-an-int",
		"extra":   true,
	}
	issues := ValidateProperties(schema, "widget", badProps)
	if len(issues) != 3 {
		t.Fatalf("expected 3 validation issues (missing title, unknown extra, wrong retries type), got %+v", issues)
	}

	// Schema cache save/load round-trip
	cacheDir := t.TempDir()
	spec := ir.ExtensionSpec{Name: "acme", Command: "/usr/local/bin/acme-ext"}
	if err := SaveCachedSchema(cacheDir, spec, schema); err != nil {
		t.Fatalf("SaveCachedSchema failed: %v", err)
	}
	loaded, ok := LoadCachedSchema(cacheDir, spec)
	if !ok || loaded.Name != "acme" || len(loaded.Resources) != 1 {
		t.Fatalf("LoadCachedSchema failed: ok=%v loaded=%+v", ok, loaded)
	}
	all := LoadAllCachedSchemas(cacheDir)
	if _, ok := all["acme"]; !ok {
		t.Fatalf("LoadAllCachedSchemas missed acme: %+v", all)
	}
}

type stubProvider struct {
	state map[string]string
}

func (p *stubProvider) Describe(_ context.Context) (Schema, error) {
	return Schema{
		Protocol: ProtocolVersion,
		Name:     "mem",
		Resources: map[string]ResourceSchema{
			"item": {
				Fields: map[string]FieldSchema{
					"val": {Type: "string", Required: true},
				},
			},
		},
	}, nil
}

func (p *stubProvider) Inspect(_ context.Context, req Request) (InspectResponse, error) {
	cur, ok := p.state[req.Name]
	if !ok {
		return InspectResponse{Protocol: ProtocolVersion, Present: false}, nil
	}
	want, _ := req.Properties["val"].(string)
	return InspectResponse{
		Protocol:      ProtocolVersion,
		Present:       true,
		Matches:       cur == want,
		InstalledHash: "mem:" + cur,
	}, nil
}

func (p *stubProvider) Apply(_ context.Context, req Request) (ApplyResponse, error) {
	want, _ := req.Properties["val"].(string)
	changed := p.state[req.Name] != want
	p.state[req.Name] = want
	return ApplyResponse{
		Protocol:      ProtocolVersion,
		Changed:       changed,
		InstalledHash: "mem:" + want,
	}, nil
}

func (p *stubProvider) Remove(_ context.Context, req Request) (RemoveResponse, error) {
	delete(p.state, req.Name)
	return RemoveResponse{Protocol: ProtocolVersion, Removed: true}, nil
}

func TestInProcessRegistryDispatchAndValidateConfig(t *testing.T) {
	reg := NewRegistry()
	prov := &stubProvider{state: map[string]string{}}
	reg.Register("mem", prov)
	ctx := WithRegistry(context.Background(), reg)

	snap := reg.Snapshot()
	if len(snap) != 1 || snap["mem"] == nil {
		t.Fatalf("unexpected registry snapshot: %+v", snap)
	}

	irCtx := ir.Context{Machine: "dev", Hostname: "dev.local", Platform: ir.PlatformDarwin, Home: "/tmp", ConfigDir: "/tmp"}
	spec := ir.ExtensionSpec{Name: "mem"}
	cfg := ir.ResolvedConfig{
		Context:    irCtx,
		Extensions: map[string]ir.ExtensionSpec{"mem": spec},
		Resources: []ir.Resource{
			{
				Kind:          ir.KindExtension,
				Extension:     "mem",
				ExtensionType: "item",
				Name:          "one",
				Properties:    map[string]any{"val": "alpha"},
				ExtensionSpec: &spec,
				ExtensionCtx:  &irCtx,
			},
		},
	}

	schemas, err := ValidateConfig(ctx, cfg, "")
	if err != nil || schemas["mem"].Name != "mem" {
		t.Fatalf("ValidateConfig failed: schemas=%+v err=%v", schemas, err)
	}

	if _, err := Apply(ctx, cfg.Resources[0]); err != nil {
		t.Fatalf("in-process Apply failed: %v", err)
	}
	if prov.state["one"] != "alpha" {
		t.Fatalf("expected provider state alpha, got %q", prov.state["one"])
	}
	ins, err := Inspect(ctx, cfg.Resources[0])
	if err != nil || !ins.Present || !ins.Matches {
		t.Fatalf("in-process Inspect failed: %+v err=%v", ins, err)
	}
	if _, err := Remove(ctx, cfg.Resources[0], ins.InstalledHash); err != nil {
		t.Fatalf("in-process Remove failed: %v", err)
	}
	if _, exists := prov.state["one"]; exists {
		t.Fatal("expected provider state to be removed")
	}
}
