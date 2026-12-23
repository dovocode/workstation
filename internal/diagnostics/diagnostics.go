package diagnostics

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/internal/runtime/llamaswap"
	"github.com/dovocode/workstation/internal/runtime/netbird"
	"github.com/dovocode/workstation/internal/runtime/tailscale"
	"github.com/dovocode/workstation/internal/secrets"
)

// ResourceStatus describes live status for one resource without mutating state or lockfiles.
type ResourceStatus struct {
	ID     string
	Status string // converged | drifted | untracked | declaration-changed | removed-declaration | error
	Detail string
}

// InspectStatus compares live resources against recorded ownership and pins without resolving new versions.
func InspectStatus(ctx context.Context, cfg ir.ResolvedConfig, runner resources.Runner) ([]ResourceStatus, error) {
	state, err := persistence.ReadState(cfg.StateFile, cfg.Context.Machine)
	if err != nil {
		return nil, err
	}

	desiredOrder := make([]string, 0, len(cfg.Resources))
	desiredMap := make(map[string]ir.Resource, len(cfg.Resources))
	for _, res := range cfg.Resources {
		id := ir.ResourceID(res)
		if _, dup := desiredMap[id]; dup {
			return nil, fmt.Errorf("duplicate resource declaration: %s", id)
		}
		desiredMap[id] = res
		desiredOrder = append(desiredOrder, id)
	}

	results := make([]ResourceStatus, len(desiredOrder))
	type toInspect struct {
		idx  int
		id   string
		prev persistence.StateEntry
	}
	var pending []toInspect
	var prefetchRes []ir.Resource
	for i, id := range desiredOrder {
		res := desiredMap[id]
		prev, ok := state.Resources[id]
		if !ok {
			results[i] = ResourceStatus{ID: id, Status: "untracked"}
			continue
		}
		recordedFP, err1 := ir.Fingerprint(declarationResource(prev.Resource))
		matchedRes := resources.MatchRecordedCustomToolHash(res, prev.Resource, prev.Fingerprint)
		desiredFP, err2 := ir.Fingerprint(matchedRes)
		if err1 != nil || err2 != nil || recordedFP != desiredFP {
			results[i] = ResourceStatus{ID: id, Status: "declaration-changed"}
			continue
		}
		pending = append(pending, toInspect{idx: i, id: id, prev: prev})
		prefetchRes = append(prefetchRes, prev.Resource)
	}

	inspectCtx := resources.WithQueryCache(ctx)
	resources.PrefetchPackages(inspectCtx, prefetchRes, runner, resources.PrefetchInspect)

	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup

	for _, item := range pending {
		item := item
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			insp, err := resources.InspectResource(inspectCtx, item.prev.Resource, runner)
			if err != nil {
				results[item.idx] = ResourceStatus{ID: item.id, Status: "error", Detail: err.Error()}
				return
			}
			converged := insp.Matches && (item.prev.Resource.Kind != ir.KindCustomTool || insp.InstalledHash == item.prev.InstalledHash)
			status := "drifted"
			if converged {
				status = "converged"
			}
			results[item.idx] = ResourceStatus{ID: item.id, Status: status, Detail: insp.Conflict}
		}()
	}
	wg.Wait()

	var removed []string
	for id := range state.Resources {
		if _, exists := desiredMap[id]; !exists {
			removed = append(removed, id)
		}
	}
	slices.Sort(removed)
	for _, id := range removed {
		results = append(results, ResourceStatus{ID: id, Status: "removed-declaration"})
	}
	return results, nil
}

// Diagnose checks required executables and state validity without installing or running package managers.
func Diagnose(cfg ir.ResolvedConfig, searchPath string) ([]string, error) {
	if _, err := persistence.ReadState(cfg.StateFile, cfg.Context.Machine); err != nil {
		return nil, err
	}
	if searchPath == "" {
		searchPath = os.Getenv("PATH")
	}

	seenManagers := map[ir.PackageManager]bool{}
	var managers []ir.PackageManager
	hasGitRepo := false
	type editorCheck struct {
		editor string
		binary string
	}
	seenEditors := map[editorCheck]bool{}
	secretProviders := map[secrets.Provider]bool{}
	type runtimeCheck struct {
		label  string
		binary string
	}
	seenRuntimes := map[string]runtimeCheck{}
	inspectRuntimeCmd := func(cmd string, args []string) {
		if cmd != "workstation" || len(args) < 3 || args[0] != "_runtime" {
			return
		}
		kind, payload := args[1], args[2]
		switch kind {
		case "llama-swap":
			var p llamaswap.Payload
			if json.Unmarshal([]byte(payload), &p) == nil && p.Name != "" {
				bin := p.Binary
				if bin == "" {
					bin = "llama-swap"
				}
				label := "llama_swap:" + p.Name
				seenRuntimes[label] = runtimeCheck{label: label, binary: bin}
			}
		case "netbird":
			var p netbird.Payload
			if json.Unmarshal([]byte(payload), &p) == nil && p.Name != "" {
				bin := p.Binary
				if bin == "" {
					bin = "netbird"
				}
				label := "netbird:" + p.Name
				seenRuntimes[label] = runtimeCheck{label: label, binary: bin}
			}
		case "tailscale":
			var p tailscale.Payload
			if json.Unmarshal([]byte(payload), &p) == nil && p.Name != "" {
				bin := p.Binary
				if bin == "" {
					bin = "tailscale"
				}
				label := "tailscale:" + p.Name
				seenRuntimes[label] = runtimeCheck{label: label, binary: bin}
			}
		}
	}

	for _, res := range cfg.Resources {
		secrets.CollectProviders(res.Value, secretProviders)
		secrets.CollectProviders(res.MergeDefaults, secretProviders)
		secrets.CollectProviders(res.Token, secretProviders)
		secrets.CollectProviders(res.Args, secretProviders)
		secrets.CollectProviders(res.Environment, secretProviders)
		secrets.CollectProviders(res.Properties, secretProviders)
		if res.Operation != nil {
			if res.Operation.Check != nil {
				secrets.CollectProviders(res.Operation.Check.Args, secretProviders)
				secrets.CollectProviders(res.Operation.Check.Environment, secretProviders)
				inspectRuntimeCmd(res.Operation.Check.Command, res.Operation.Check.Args)
			}
			for _, rep := range res.Operation.Repair {
				secrets.CollectProviders(rep.Args, secretProviders)
				secrets.CollectProviders(rep.Environment, secretProviders)
				inspectRuntimeCmd(rep.Command, rep.Args)
			}
		}

		switch res.Kind {
		case ir.KindPackage:
			if res.Manager == ir.ManagerSystem {
				return nil, fmt.Errorf("resolve the system manager before diagnostics")
			}
			if !seenManagers[res.Manager] {
				seenManagers[res.Manager] = true
				managers = append(managers, res.Manager)
			}
		case ir.KindGitRepo:
			hasGitRepo = true
		case ir.KindEditorExtension:
			bin := resources.EditorBinaryFor(res.Editor, res.EditorBinary)
			if bin != "" {
				seenEditors[editorCheck{editor: res.Editor, binary: bin}] = true
			}
		}
	}
	for _, task := range cfg.Tasks {
		inspectRuntimeCmd(task.Command, task.Args)
	}
	slices.SortFunc(managers, func(a, b ir.PackageManager) int {
		return strings.Compare(string(a), string(b))
	})

	var messages []string
	checkBin := func(bin, label string) {
		prefix := "MISSING"
		if findExecutable(bin, searchPath) {
			prefix = "OK"
		}
		messages = append(messages, fmt.Sprintf("%s %s (%s)", prefix, bin, label))
	}

	for _, mgr := range managers {
		capInfo, ok := resources.PackageCapabilityMap[mgr]
		if !ok {
			return nil, fmt.Errorf("unknown package manager: %s", mgr)
		}
		for _, cmd := range capInfo.Commands {
			checkBin(cmd, string(mgr))
		}
		boot := "manual"
		if capInfo.Bootstrap {
			boot = "supported"
		}
		messages = append(messages, fmt.Sprintf("%s: pins=%s; bootstrap=%s. %s", mgr, capInfo.Pins, boot, capInfo.Recovery))
	}

	if hasGitRepo {
		checkBin("git", "git_repo")
	}

	if len(seenEditors) > 0 {
		editors := make([]editorCheck, 0, len(seenEditors))
		for ec := range seenEditors {
			editors = append(editors, ec)
		}
		slices.SortFunc(editors, func(a, b editorCheck) int {
			if c := strings.Compare(a.editor, b.editor); c != 0 {
				return c
			}
			return strings.Compare(a.binary, b.binary)
		})
		for _, ec := range editors {
			checkBin(ec.binary, "editor_extensions:"+ec.editor)
		}
	}

	if len(secretProviders) > 0 {
		providers := make([]secrets.Provider, 0, len(secretProviders))
		for p := range secretProviders {
			providers = append(providers, p)
		}
		slices.SortFunc(providers, func(a, b secrets.Provider) int {
			return strings.Compare(string(a), string(b))
		})
		for _, p := range providers {
			switch p {
			case secrets.ProviderOp:
				checkBin("op", "secret.op")
			case secrets.ProviderPass:
				checkBin("pass", "secret.pass")
			case secrets.ProviderKeychain:
				if cfg.Context.Platform == ir.PlatformDarwin {
					checkBin("security", "secret.keychain")
				} else {
					checkBin("secret-tool", "secret.keychain")
				}
			}
		}
	}

	if len(seenRuntimes) > 0 {
		labels := make([]string, 0, len(seenRuntimes))
		for label := range seenRuntimes {
			labels = append(labels, label)
		}
		slices.Sort(labels)
		for _, label := range labels {
			rc := seenRuntimes[label]
			checkBin(rc.binary, rc.label)
		}
	}

	if len(cfg.Extensions) > 0 {
		extNames := make([]string, 0, len(cfg.Extensions))
		for name := range cfg.Extensions {
			extNames = append(extNames, name)
		}
		slices.Sort(extNames)
		for _, name := range extNames {
			spec := cfg.Extensions[name]
			if spec.Command == "" {
				messages = append(messages, fmt.Sprintf("OK ext:%s (in-process provider)", name))
				continue
			}
			exe, err := extensions.ResolveExecutable(spec, searchPath)
			if err != nil {
				messages = append(messages, fmt.Sprintf("MISSING ext:%s (%v)", name, err))
			} else {
				messages = append(messages, fmt.Sprintf("OK ext:%s (%s)", name, exe))
			}
		}
	}
	return messages, nil
}

func findExecutable(command, searchPath string) bool {
	if command == "" {
		return false
	}
	if strings.ContainsRune(command, filepath.Separator) {
		info, err := os.Stat(command)
		return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
	}
	for _, dir := range filepath.SplitList(searchPath) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, command)
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

func declarationResource(res ir.Resource) ir.Resource {
	recorded := res
	if recorded.Kind == ir.KindPackage {
		recorded.LockedVersion = ""
	}
	if recorded.Kind == ir.KindGeneratedFile && len(recorded.MiseSelectors) > 0 {
		if valMap, ok := recorded.Value.(map[string]any); ok {
			copied := make(map[string]any, len(valMap)+1)
			for k, v := range valMap {
				copied[k] = v
			}
			tools := make(map[string]any, len(recorded.MiseSelectors))
			for k, v := range recorded.MiseSelectors {
				tools[k] = v
			}
			copied["tools"] = tools
			recorded.Value = copied
		}
	}
	return recorded
}
