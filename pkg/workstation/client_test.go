package workstation_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/pkg/workstation"
)

type memoryProvider struct {
	items   map[string]string
	removed []string
}

func (m *memoryProvider) Describe(_ context.Context) (workstation.Schema, error) {
	return workstation.Schema{
		Protocol: workstation.ProtocolVersion,
		Name:     "mem",
		Version:  "0.1.0",
		Resources: map[string]workstation.ResourceSchema{
			"record": {
				Description: "In-memory record",
				Fields: map[string]workstation.FieldSchema{
					"value": {Type: "string", Required: true},
					"tier":  {Type: "int"},
				},
			},
		},
	}, nil
}

func (m *memoryProvider) Inspect(_ context.Context, req workstation.Request) (workstation.InspectResponse, error) {
	cur, ok := m.items[req.Name]
	if !ok {
		return workstation.InspectResponse{Protocol: workstation.ProtocolVersion, Present: false}, nil
	}
	want, _ := req.Properties["value"].(string)
	return workstation.InspectResponse{
		Protocol:      workstation.ProtocolVersion,
		Present:       true,
		Matches:       cur == want,
		InstalledHash: "mem:" + cur,
	}, nil
}

func (m *memoryProvider) Apply(_ context.Context, req workstation.Request) (workstation.ApplyResponse, error) {
	want, _ := req.Properties["value"].(string)
	changed := m.items[req.Name] != want
	m.items[req.Name] = want
	return workstation.ApplyResponse{
		Protocol:      workstation.ProtocolVersion,
		Changed:       changed,
		InstalledHash: "mem:" + want,
	}, nil
}

func (m *memoryProvider) Remove(_ context.Context, req workstation.Request) (workstation.RemoveResponse, error) {
	delete(m.items, req.Name)
	m.removed = append(m.removed, req.Name)
	return workstation.RemoveResponse{Protocol: workstation.ProtocolVersion, Removed: true}, nil
}

func TestEmbeddedGoSDKFullParityAndInProcessProvider(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("HOME", home)

	// Reusable parameterized .ws module on disk used by the inline source.
	modPath := filepath.Join(workDir, "feature.ws")
	modSrc := `param label: string
param tier: int = 1

ext mem.record label {
  value = "enabled-${label}"
  tier  = tier
}
`
	if err := os.WriteFile(modPath, []byte(modSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	var ranTasks []string
	runner := &resources.FakeRunner{
		Handler: func(_ context.Context, cmd string, args []string, _ resources.RunOptions) (resources.CommandResult, error) {
			if cmd == "echo" {
				ranTasks = append(ranTasks, strings.Join(args, " "))
			}
			return resources.CommandResult{ExitCode: 0, Stdout: "ok\n"}, nil
		},
	}

	ctxObj := workstation.Context{
		Machine:   "sdkbox",
		Hostname:  "sdkbox.local",
		Platform:  workstation.PlatformDarwin,
		Home:      home,
		ConfigDir: workDir,
	}

	cfgPath := filepath.Join(workDir, "workstation.ws")
	srcV1 := `workstation "sdk-demo" {}

use "./feature.ws" {
  label = "primary"
  tier  = 2
}

file json "~/.config/sdk.json" {
  value = { machine = ctx.machine }
}

task "greet" {
  description = "Say hello"
  command     = "echo"
  args        = ["hello-sdk"]
}

alias g = "greet"
`

	prov := &memoryProvider{items: map[string]string{}}
	var observedActions []workstation.Action
	client, err := workstation.New(workstation.Options{
		ConfigPath: cfgPath,
		Source:     srcV1,
		Context:    &ctxObj,
		CacheDir:   t.TempDir(),
		Runner:     runner,
		OnAction: func(a workstation.Action) {
			observedActions = append(observedActions, a)
		},
	})
	if err != nil {
		t.Fatalf("workstation.New failed: %v", err)
	}
	// Register dynamically after New(...) to verify RegisterProvider feeds both compilation & execution.
	client.RegisterProvider("mem", prov)

	// 1. PackageCapabilityMap parity
	caps := workstation.PackageCapabilityMap()
	if caps["mise"].Pins != "exact" || !caps["mise"].Bootstrap {
		t.Fatalf("unexpected capability map: %+v", caps)
	}

	// 2. Check & Configuration
	chk, err := client.Check(context.Background())
	if err != nil || len(chk.Diagnostics) > 0 {
		t.Fatalf("Check failed: err=%v pretty=%s", err, chk.PrettyError)
	}
	cfg, err := client.Configuration(context.Background())
	if err != nil {
		t.Fatalf("Configuration failed: %v", err)
	}
	if cfg.ID != "sdk-demo" || len(cfg.Resources) != 2 {
		t.Fatalf("unexpected resolved config: id=%q resources=%d", cfg.ID, len(cfg.Resources))
	}

	// 3. Plan (dry run)
	plan, err := client.Plan(context.Background(), workstation.PlanOptions{})
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if len(plan) != 2 {
		t.Fatalf("expected 2 planned actions, got %+v", plan)
	}
	if len(prov.items) != 0 {
		t.Fatal("Plan must not mutate in-process provider state")
	}

	// 4. UpdateLock
	locked, err := client.UpdateLock(context.Background())
	if err != nil || locked.Path == "" {
		t.Fatalf("UpdateLock failed: locked=%+v err=%v", locked, err)
	}

	// 5. Build
	actions, err := client.Build(context.Background(), workstation.BuildOptions{Frozen: true})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(actions) != 2 || len(observedActions) != 2 {
		t.Fatalf("expected 2 build actions, got actions=%d observed=%d", len(actions), len(observedActions))
	}
	if prov.items["primary"] != "enabled-primary" {
		t.Fatalf("expected provider item enabled-primary, got %+v", prov.items)
	}

	// 6. Status, Doctor, History, Task (via alias)
	statuses, err := client.Status(context.Background())
	if err != nil || len(statuses) != 2 {
		t.Fatalf("Status failed: %+v err=%v", statuses, err)
	}
	for _, st := range statuses {
		if st.Status != "converged" {
			t.Fatalf("expected converged status, got %+v", st)
		}
	}
	docLines, err := client.Doctor(context.Background())
	if err != nil || len(docLines) == 0 {
		t.Fatalf("Doctor failed: lines=%v err=%v", docLines, err)
	}
	hist, err := client.History(context.Background())
	if err != nil || len(hist) == 0 {
		t.Fatalf("History failed: hist=%v err=%v", hist, err)
	}
	if _, err := client.Task(context.Background(), "g", "--flag"); err != nil {
		t.Fatalf("Task via alias failed: %v", err)
	}
	if len(ranTasks) != 1 || ranTasks[0] != "hello-sdk --flag" {
		t.Fatalf("unexpected task execution: %v", ranTasks)
	}

	// 7. Second Build is a no-op (converged)
	actions2, err := client.Build(context.Background(), workstation.BuildOptions{})
	if err != nil || len(actions2) != 0 {
		t.Fatalf("expected 0 actions on converged rebuild, got %+v err=%v", actions2, err)
	}

	// 8. Removing the ext resource triggers provider.Remove(...) during Build
	srcV2 := `workstation "sdk-demo" {}

file json "~/.config/sdk.json" {
  value = { machine = ctx.machine }
}
`
	client2, err := workstation.New(workstation.Options{
		ConfigPath: cfgPath,
		Source:     srcV2,
		Context:    &ctxObj,
		CacheDir:   t.TempDir(),
		Runner:     runner,
		Providers:  map[string]workstation.Provider{"mem": prov},
	})
	if err != nil {
		t.Fatalf("workstation.New v2 failed: %v", err)
	}
	remActions, err := client2.Build(context.Background(), workstation.BuildOptions{})
	if err != nil || len(remActions) != 1 || remActions[0].Type != "remove" {
		t.Fatalf("expected 1 remove action, got %+v err=%v", remActions, err)
	}
	if len(prov.removed) != 1 || prov.removed[0] != "primary" {
		t.Fatalf("expected provider Remove for primary, got %v", prov.removed)
	}
}

func TestEmbeddedGoSDKSchemaValidationRejectsInvalidExtField(t *testing.T) {
	home := t.TempDir()
	workDir := t.TempDir()
	ctxObj := workstation.Context{
		Machine:   "sdkbox",
		Hostname:  "sdkbox.local",
		Platform:  workstation.PlatformDarwin,
		Home:      home,
		ConfigDir: workDir,
	}
	badSrc := `workstation "bad-ext" {}

ext mem.record "broken" {
  value = "ok"
  tier  = "not-an-int"
}
`
	client, err := workstation.New(workstation.Options{
		ConfigPath: filepath.Join(workDir, "workstation.ws"),
		Source:     badSrc,
		Context:    &ctxObj,
		CacheDir:   t.TempDir(),
		Providers:  map[string]workstation.Provider{"mem": &memoryProvider{items: map[string]string{}}},
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	chk, err := client.Check(context.Background())
	if err != nil {
		t.Fatalf("Check returned unexpected error: %v", err)
	}
	if len(chk.Diagnostics) == 0 || chk.Diagnostics[0].Code != "E2081" {
		t.Fatalf("expected E2081 schema validation diagnostic, got %+v", chk.Diagnostics)
	}
}
