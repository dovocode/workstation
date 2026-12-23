package persistence

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/dovocode/workstation/internal/ir"
)

type manifestDoc struct {
	Version    int               `toml:"version"`
	ID         string            `toml:"id,omitempty"`
	StateFile  string            `toml:"state_file"`
	Context    manifestContext   `toml:"context"`
	Resources  []manifestRes     `toml:"resources"`
	AfterApply []manifestCommand `toml:"after_apply,omitempty"`
}

type manifestContext struct {
	Machine   string      `toml:"machine"`
	Hostname  string      `toml:"hostname"`
	Platform  ir.Platform `toml:"platform"`
	Arch      string      `toml:"arch,omitempty"`
	User      string      `toml:"user,omitempty"`
	Home      string      `toml:"home"`
	ConfigDir string      `toml:"config_dir"`
}

type manifestCommand struct {
	Command     string            `toml:"command"`
	Args        []string          `toml:"args,omitempty"`
	Cwd         string            `toml:"cwd,omitempty"`
	Environment map[string]string `toml:"environment,omitempty"`
	Description string            `toml:"description,omitempty"`
}

type manifestRes struct {
	Kind      ir.ResourceKind `toml:"kind"`
	DependsOn []string        `toml:"depends_on,omitempty"`

	// Provision JSON envelope
	ProvisionJSON string `toml:"provision_json,omitempty"`
	// Extension JSON envelope
	ExtensionJSON string `toml:"extension_json,omitempty"`

	// Package
	Manager       ir.PackageManager          `toml:"manager,omitempty"`
	Name          string                     `toml:"name,omitempty"`
	Ownership     ir.PackageOwnership        `toml:"ownership,omitempty"`
	Version       string                     `toml:"version,omitempty"`
	LockedVersion string                     `toml:"locked_version,omitempty"`
	Flatpak       *ir.FlatpakOptions         `toml:"flatpak,omitempty"`
	Upgrade       *ir.BrewCaskUpgradeOptions `toml:"upgrade,omitempty"`

	// Symlink / GeneratedFile / CustomTool
	Source string `toml:"source,omitempty"`
	Target string `toml:"target,omitempty"`

	// GeneratedFile
	Format          ir.StructuredFormat `toml:"format,omitempty"`
	IfExists        ir.IfExistsPolicy   `toml:"if_exists,omitempty"`
	ValueJSON       string              `toml:"value_json,omitempty"`
	MiseSelectors   map[string]string   `toml:"mise_selectors,omitempty"`
	RenderedContent *string             `toml:"rendered_content,omitempty"`
	Mode            *int                `toml:"mode,omitempty"`
	HasSecrets        bool                `toml:"has_secrets,omitempty"`
	MergePath         []string            `toml:"merge_path,omitempty"`
	DeleteKeys        []string            `toml:"delete_keys,omitempty"`
	MergeDefaultsJSON string              `toml:"merge_defaults_json,omitempty"`

	// LaunchAgent / SystemdService
	Label       string            `toml:"label,omitempty"`
	Program     string            `toml:"program,omitempty"`
	Args        []string          `toml:"args,omitempty"`
	Environment map[string]string `toml:"environment,omitempty"`
	RunAtLoad   *bool             `toml:"run_at_load,omitempty"`
	KeepAlive   *bool             `toml:"keep_alive,omitempty"`
	StdoutPath  string            `toml:"stdout_path,omitempty"`
	StderrPath  string            `toml:"stderr_path,omitempty"`
	Scope       ir.SystemdScope   `toml:"scope,omitempty"`
	Description string            `toml:"description,omitempty"`
	Restart     string            `toml:"restart,omitempty"`
	WantedBy    string            `toml:"wanted_by,omitempty"`

	// CustomTool
	SourceHash string           `toml:"source_hash,omitempty"`
	Build      *manifestCommand `toml:"build,omitempty"`

	// Download / GitRepo / EditorExtension JSON envelope
	ResourceJSON string `toml:"resource_json,omitempty"`
}

// ManifestPath returns config.toml beside the private ownership state.
func ManifestPath(cfg ir.ResolvedConfig) string {
	return filepath.Join(filepath.Dir(cfg.StateFile), "config.toml")
}

// WriteManifest writes resolved declarations atomically as a private TOML manifest (mode 0o600).
func WriteManifest(path string, cfg ir.ResolvedConfig) error {
	doc := manifestDoc{
		Version:   ManifestVersion,
		ID:        cfg.ID,
		StateFile: cfg.StateFile,
		Context: manifestContext{
			Machine:   cfg.Context.Machine,
			Hostname:  cfg.Context.Hostname,
			Platform:  cfg.Context.Platform,
			Arch:      cfg.Context.Arch,
			User:      cfg.Context.User,
			Home:      cfg.Context.Home,
			ConfigDir: cfg.Context.ConfigDir,
		},
		Resources: make([]manifestRes, 0, len(cfg.Resources)),
	}
	for _, res := range cfg.Resources {
		mr, err := encodeManifestResource(res)
		if err != nil {
			return err
		}
		doc.Resources = append(doc.Resources, mr)
	}
	for _, hook := range cfg.AfterApply {
		doc.AfterApply = append(doc.AfterApply, manifestCommand{
			Command:     hook.Command,
			Args:        hook.Args,
			Cwd:         hook.Cwd,
			Environment: hook.Environment,
			Description: hook.Description,
		})
	}

	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	out := buf.String()
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	outBytes := []byte(out)
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, outBytes) {
		return nil
	}
	return atomicWriteFile(path, outBytes, 0o600)
}

// ReadManifest reads and validates a resolved config.toml manifest.
func ReadManifest(path string) (ir.ResolvedConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ir.ResolvedConfig{}, err
	}
	var doc manifestDoc
	if _, err := toml.Decode(string(raw), &doc); err != nil {
		return ir.ResolvedConfig{}, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	if doc.Version != 1 && doc.Version != ManifestVersion {
		return ir.ResolvedConfig{}, fmt.Errorf("unsupported workstation manifest version in %s", path)
	}
	if doc.StateFile == "" {
		return ir.ResolvedConfig{}, fmt.Errorf("manifest missing state_file in %s", path)
	}
	if doc.Context.Platform != ir.PlatformDarwin && doc.Context.Platform != ir.PlatformLinux {
		return ir.ResolvedConfig{}, fmt.Errorf("invalid manifest platform: %s", doc.Context.Platform)
	}
	if doc.Context.Machine == "" || doc.Context.Hostname == "" || doc.Context.Home == "" || doc.Context.ConfigDir == "" {
		return ir.ResolvedConfig{}, fmt.Errorf("manifest context incomplete in %s", path)
	}

	resources := make([]ir.Resource, 0, len(doc.Resources))
	var exts map[string]ir.ExtensionSpec
	for i, mr := range doc.Resources {
		res, err := decodeManifestResource(mr)
		if err != nil {
			return ir.ResolvedConfig{}, fmt.Errorf("manifest resources[%d]: %w", i, err)
		}
		if err := validateStoredResource(res); err != nil {
			return ir.ResolvedConfig{}, fmt.Errorf("manifest resources[%d]: %w", i, err)
		}
		if res.Kind == ir.KindExtension && res.ExtensionSpec != nil && res.Extension != "" {
			if exts == nil {
				exts = make(map[string]ir.ExtensionSpec)
			}
			exts[res.Extension] = *res.ExtensionSpec
		}
		resources = append(resources, res)
	}

	var hooks []ir.TaskDefinition
	for _, h := range doc.AfterApply {
		if strings.TrimSpace(h.Command) == "" {
			return ir.ResolvedConfig{}, fmt.Errorf("manifest after_apply command cannot be empty")
		}
		hooks = append(hooks, ir.TaskDefinition{
			Command:     h.Command,
			Args:        h.Args,
			Cwd:         h.Cwd,
			Environment: h.Environment,
			Description: h.Description,
		})
	}

	return ir.ResolvedConfig{
		ID:        doc.ID,
		StateFile: doc.StateFile,
		Context: ir.Context{
			Machine:   doc.Context.Machine,
			Hostname:  doc.Context.Hostname,
			Platform:  doc.Context.Platform,
			Arch:      doc.Context.Arch,
			User:      doc.Context.User,
			Home:      doc.Context.Home,
			ConfigDir: doc.Context.ConfigDir,
		},
		Resources:  resources,
		AfterApply: hooks,
		Extensions: exts,
	}, nil
}

func encodeManifestResource(res ir.Resource) (manifestRes, error) {
	mr := manifestRes{
		Kind:      res.Kind,
		DependsOn: res.DependsOn,
	}
	switch res.Kind {
	case ir.KindProvision:
		raw, err := json.Marshal(res)
		if err != nil {
			return manifestRes{}, err
		}
		mr.ProvisionJSON = string(raw)
	case ir.KindPackage:
		mr.Manager = res.Manager
		mr.Name = res.Name
		mr.Ownership = res.Ownership
		mr.Version = res.Version
		mr.LockedVersion = res.LockedVersion
		mr.Flatpak = res.Flatpak
		mr.Upgrade = res.Upgrade
	case ir.KindSymlink:
		mr.Source = res.Source
		mr.Target = res.Target
	case ir.KindGeneratedFile:
		rawVal, err := json.Marshal(res.Value)
		if err != nil {
			return manifestRes{}, err
		}
		mr.Target = res.Target
		mr.Format = res.Format
		mr.IfExists = res.IfExists
		mr.ValueJSON = string(rawVal)
		mr.MiseSelectors = res.MiseSelectors
		mr.RenderedContent = res.RenderedContent
		mr.Mode = res.Mode
		mr.HasSecrets = res.HasSecrets
		mr.MergePath = res.MergePath
		mr.DeleteKeys = res.DeleteKeys
		if len(res.MergeDefaults) > 0 {
			rawDef, err := json.Marshal(res.MergeDefaults)
			if err != nil {
				return manifestRes{}, err
			}
			mr.MergeDefaultsJSON = string(rawDef)
		}
	case ir.KindLaunchAgent:
		mr.Label = res.Label
		mr.Program = res.Program
		mr.Args = res.Args
		mr.Environment = res.Environment
		mr.RunAtLoad = res.RunAtLoad
		mr.KeepAlive = res.KeepAlive
		mr.StdoutPath = res.StdoutPath
		mr.StderrPath = res.StderrPath
	case ir.KindSystemdService:
		mr.Name = res.Name
		mr.Scope = res.Scope
		mr.Program = res.Program
		mr.Description = res.Description
		mr.Args = res.Args
		mr.Environment = res.Environment
		mr.Restart = res.Restart
		mr.WantedBy = res.WantedBy
	case ir.KindCustomTool:
		mr.Name = res.Name
		mr.Source = res.Source
		mr.SourceHash = res.SourceHash
		mr.Target = res.Target
		if res.Build != nil {
			mr.Build = &manifestCommand{
				Command:     res.Build.Command,
				Args:        res.Build.Args,
				Cwd:         res.Build.Cwd,
				Environment: res.Build.Environment,
			}
		}
	case ir.KindExtension:
		raw, err := json.Marshal(res)
		if err != nil {
			return manifestRes{}, err
		}
		mr.ExtensionJSON = string(raw)
	case ir.KindDownload, ir.KindGitRepo, ir.KindEditorExtension:
		raw, err := json.Marshal(res)
		if err != nil {
			return manifestRes{}, err
		}
		mr.ResourceJSON = string(raw)
	default:
		return manifestRes{}, fmt.Errorf("unknown resource kind: %s", res.Kind)
	}
	return mr, nil
}

func decodeManifestResource(mr manifestRes) (ir.Resource, error) {
	if mr.Kind == ir.KindDownload || mr.Kind == ir.KindGitRepo || mr.Kind == ir.KindEditorExtension {
		var res ir.Resource
		if err := json.Unmarshal([]byte(mr.ResourceJSON), &res); err != nil {
			return ir.Resource{}, fmt.Errorf("invalid resource_json: %w", err)
		}
		if len(mr.DependsOn) > 0 && len(res.DependsOn) == 0 {
			res.DependsOn = mr.DependsOn
		}
		return res, nil
	}
	if mr.Kind == ir.KindProvision {
		var res ir.Resource
		if err := json.Unmarshal([]byte(mr.ProvisionJSON), &res); err != nil {
			return ir.Resource{}, fmt.Errorf("invalid provision_json: %w", err)
		}
		if len(mr.DependsOn) > 0 && len(res.DependsOn) == 0 {
			res.DependsOn = mr.DependsOn
		}
		return res, nil
	}
	if mr.Kind == ir.KindExtension {
		var res ir.Resource
		if err := json.Unmarshal([]byte(mr.ExtensionJSON), &res); err != nil {
			return ir.Resource{}, fmt.Errorf("invalid extension_json: %w", err)
		}
		if len(mr.DependsOn) > 0 && len(res.DependsOn) == 0 {
			res.DependsOn = mr.DependsOn
		}
		return res, nil
	}
	res := ir.Resource{
		Kind:      mr.Kind,
		DependsOn: mr.DependsOn,
	}
	switch mr.Kind {
	case ir.KindPackage:
		res.Manager = mr.Manager
		res.Name = mr.Name
		res.Ownership = mr.Ownership
		res.Version = mr.Version
		res.LockedVersion = mr.LockedVersion
		res.Flatpak = mr.Flatpak
		res.Upgrade = mr.Upgrade
	case ir.KindSymlink:
		res.Source = mr.Source
		res.Target = mr.Target
	case ir.KindGeneratedFile:
		var val any
		if err := json.Unmarshal([]byte(mr.ValueJSON), &val); err != nil {
			return ir.Resource{}, fmt.Errorf("invalid generated-file value_json: %w", err)
		}
		res.Target = mr.Target
		res.Format = mr.Format
		res.IfExists = mr.IfExists
		res.Value = val
		res.MiseSelectors = mr.MiseSelectors
		res.RenderedContent = mr.RenderedContent
		res.Mode = mr.Mode
		res.HasSecrets = mr.HasSecrets
		res.MergePath = mr.MergePath
		res.DeleteKeys = mr.DeleteKeys
		if mr.MergeDefaultsJSON != "" {
			var defs map[string]any
			if err := json.Unmarshal([]byte(mr.MergeDefaultsJSON), &defs); err != nil {
				return ir.Resource{}, fmt.Errorf("invalid generated-file merge_defaults_json: %w", err)
			}
			res.MergeDefaults = defs
		}
	case ir.KindLaunchAgent:
		res.Label = mr.Label
		res.Program = mr.Program
		res.Args = mr.Args
		res.Environment = mr.Environment
		res.RunAtLoad = mr.RunAtLoad
		res.KeepAlive = mr.KeepAlive
		res.StdoutPath = mr.StdoutPath
		res.StderrPath = mr.StderrPath
	case ir.KindSystemdService:
		res.Name = mr.Name
		res.Scope = mr.Scope
		res.Program = mr.Program
		res.Description = mr.Description
		res.Args = mr.Args
		res.Environment = mr.Environment
		res.Restart = mr.Restart
		res.WantedBy = mr.WantedBy
	case ir.KindCustomTool:
		res.Name = mr.Name
		res.Source = mr.Source
		res.SourceHash = mr.SourceHash
		res.Target = mr.Target
		if mr.Build != nil {
			res.Build = &ir.CommandSpec{
				Command:     mr.Build.Command,
				Args:        mr.Build.Args,
				Cwd:         mr.Build.Cwd,
				Environment: mr.Build.Environment,
			}
		}
	default:
		return ir.Resource{}, fmt.Errorf("unknown manifest resource kind: %s", mr.Kind)
	}
	return res, nil
}
