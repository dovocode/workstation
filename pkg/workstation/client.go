// Package workstation provides the public Go embedded SDK for Workstation,
// with full parity to TypeScript's createWorkstation(...) client plus
// in-process Go extension provider registration.
package workstation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/dovocode/workstation/internal/diagnostics"
	"github.com/dovocode/workstation/internal/dsl/compiler"
	"github.com/dovocode/workstation/internal/dsl/diag"
	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/reconcile"
	"github.com/dovocode/workstation/internal/remote"
	"github.com/dovocode/workstation/internal/resources"
)

// Public type aliases exposing Workstation's IR, reconciler, runner, and extension protocol
// without requiring external Go modules to import internal packages.
type (
	Platform            = ir.Platform
	Context             = ir.Context
	Resource            = ir.Resource
	ResourceKind        = ir.ResourceKind
	PackageManager      = ir.PackageManager
	ExtensionSpec       = ir.ExtensionSpec
	RemoteFile          = ir.RemoteFile
	ResolvedConfig      = ir.ResolvedConfig
	Action              = reconcile.Action
	ActionType          = reconcile.ActionType
	Runner              = resources.Runner
	RunOptions          = resources.RunOptions
	CommandResult       = resources.CommandResult
	ProcessRunner       = resources.ProcessRunner
	PackageCapabilities = resources.PackageCapabilities
	ResourceStatus      = diagnostics.ResourceStatus
	LockedConfigResult  = persistence.LockedConfigResult
	Diagnostic          = diag.Diagnostic

	// Extension protocol types for implementing in-process Go providers.
	Provider        = extensions.Provider
	Schema          = extensions.Schema
	ResourceSchema  = extensions.ResourceSchema
	FieldSchema     = extensions.FieldSchema
	Request         = extensions.Request
	InspectResponse = extensions.InspectResponse
	ApplyResponse   = extensions.ApplyResponse
	RemoveResponse  = extensions.RemoveResponse
)

const (
	PlatformDarwin  = ir.PlatformDarwin
	PlatformLinux   = ir.PlatformLinux
	ProtocolVersion = extensions.ProtocolVersion
)

// PackageCapabilityMap returns a copy of Workstation's package backend capability table.
func PackageCapabilityMap() map[PackageManager]PackageCapabilities {
	out := make(map[PackageManager]PackageCapabilities, len(resources.PackageCapabilityMap))
	for k, v := range resources.PackageCapabilityMap {
		out[k] = v
	}
	return out
}

// Options configures an embedded Workstation client.
type Options struct {
	// ConfigPath is a local .ws file path or remote URL/github:owner/repo/file.ws@ref.
	// Defaults to "./workstation.ws". For inline Source/Config, it provides lock/state identity.
	ConfigPath string
	// ConfigSHA256 optionally pins a remote ConfigPath.
	ConfigSHA256 string
	// Source provides inline .ws DSL text directly instead of reading ConfigPath from disk.
	Source string
	// Config provides an already-resolved IR configuration directly.
	Config *ResolvedConfig
	// Context overrides host detection (useful with inline Source/Config and isolated tests).
	Context *Context
	// Machine overrides the short hostname when Context is omitted.
	Machine string
	// Platform overrides runtime.GOOS when Context is omitted ("darwin" or "linux").
	Platform Platform
	// CacheDir overrides the local cache directory for remote .ws files and extension schemas.
	CacheDir string
	// RefreshRemote forces re-fetching cached/locked remote .ws files.
	RefreshRemote bool
	// Runner sets the command execution boundary; defaults to a silent ProcessRunner.
	Runner Runner
	// Providers registers in-process Go extension providers keyed by extension name.
	Providers map[string]Provider
	// OnAction receives each planned action just before execution during Build/Upgrade.
	OnAction func(Action)
	// OnProgress receives progress lines during inspection and reconciliation.
	OnProgress func(string)
}

// PlanOptions controls read-only planning behavior.
type PlanOptions struct {
	Frozen        bool
	RefreshRemote bool
}

// BuildOptions controls reconciliation behavior.
type BuildOptions struct {
	Frozen        bool
	NoRemove      bool
	RefreshRemote bool
}

// CheckResult holds the result of statically compiling and checking a configuration.
type CheckResult struct {
	Config      *ResolvedConfig
	Diagnostics []Diagnostic
	PrettyError string
	RemoteFiles []RemoteFile
}

// Client is an embedded Workstation instance that returns errors instead of exiting the process.
type Client struct {
	opts       Options
	configPath string
	runner     Runner
	registry   *extensions.Registry
}

// New constructs an embedded Workstation client with safe defaults.
func New(opts Options) (*Client, error) {
	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		cfgPath = "workstation.ws"
	}
	if remote.IsRemote(cfgPath) {
		ref, err := remote.ParseRef(cfgPath)
		if err != nil {
			return nil, err
		}
		cfgPath = ref.Canonical
	} else {
		abs, err := filepath.Abs(cfgPath)
		if err != nil {
			return nil, err
		}
		cfgPath = abs
	}

	runner := opts.Runner
	if runner == nil {
		runner = &resources.ProcessRunner{}
	}

	reg := extensions.NewRegistry()
	for name, prov := range opts.Providers {
		reg.Register(name, prov)
	}

	return &Client{
		opts:       opts,
		configPath: cfgPath,
		runner:     runner,
		registry:   reg,
	}, nil
}

// RegisterProvider registers an in-process Go extension provider by name.
func (c *Client) RegisterProvider(name string, provider Provider) {
	c.registry.Register(name, provider)
}

func (c *Client) withRegistry(ctx context.Context) context.Context {
	return extensions.WithRegistry(ctx, c.registry)
}

func (c *Client) resolveContext() (Context, error) {
	if c.opts.Context != nil {
		ctx := *c.opts.Context
		if ctx.ConfigDir == "" {
			if remote.IsRemote(c.configPath) {
				ctx.ConfigDir = filepath.Dir(ir.DefaultStateFile("", c.configPath, ctx.Machine, ctx.Home))
			} else {
				ctx.ConfigDir = filepath.Dir(c.configPath)
			}
		}
		if ctx.Arch == "" {
			ctx.Arch = ir.DefaultArch()
		}
		if ctx.User == "" {
			ctx.User = ir.CurrentUsername()
		}
		return ctx, nil
	}
	host, err := os.Hostname()
	if err != nil {
		return Context{}, err
	}
	machine := c.opts.Machine
	if machine == "" {
		machine = strings.Split(host, ".")[0]
	}
	plat := c.opts.Platform
	if plat == "" {
		plat = Platform(runtime.GOOS)
	}
	if plat != PlatformDarwin && plat != PlatformLinux {
		return Context{}, fmt.Errorf("unsupported platform %q (expected darwin or linux)", plat)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Context{}, err
	}
	cfgDir := filepath.Dir(c.configPath)
	if remote.IsRemote(c.configPath) {
		cfgDir = filepath.Dir(ir.DefaultStateFile("", c.configPath, machine, home))
	}
	return Context{
		Machine:   machine,
		Hostname:  host,
		Platform:  plat,
		Arch:      ir.DefaultArch(),
		User:      ir.CurrentUsername(),
		Home:      home,
		ConfigDir: cfgDir,
	}, nil
}

func (c *Client) remoteCacheDir(home string) string {
	if c.opts.CacheDir != "" {
		return filepath.Join(c.opts.CacheDir, "remote")
	}
	return remote.DefaultCacheDir(home)
}

func (c *Client) extSchemaCacheDir(home string) string {
	if c.opts.CacheDir != "" {
		return filepath.Join(c.opts.CacheDir, "extensions")
	}
	return extensions.DefaultSchemaCacheDir(home)
}

func (c *Client) loadExtensionSchemas(ctx context.Context, home string) (map[string]Schema, error) {
	schemas := extensions.LoadAllCachedSchemas(c.extSchemaCacheDir(home))
	if schemas == nil {
		schemas = make(map[string]Schema)
	}
	for name, prov := range c.registry.Snapshot() {
		s, err := prov.Describe(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe in-process provider %q: %w", name, err)
		}
		if s.Name == "" {
			s.Name = name
		}
		schemas[name] = s
	}
	return schemas, nil
}

func (c *Client) compile(ctx context.Context, frozen, refreshRemote bool) (*CheckResult, error) {
	if c.opts.Config != nil {
		cp := *c.opts.Config
		return &CheckResult{Config: &cp, RemoteFiles: cp.RemoteFiles}, nil
	}
	irCtx, err := c.resolveContext()
	if err != nil {
		return nil, err
	}
	lockPath := persistence.LockPathForConfig(c.configPath, irCtx.Machine, irCtx.Home)
	lockedRemotes, err := persistence.ReadLockedRemotes(lockPath)
	if err != nil {
		return nil, err
	}
	fetcher := remote.NewFetcher(remote.FetcherOptions{
		CacheDir:   c.remoteCacheDir(irCtx.Home),
		LockedPins: lockedRemotes,
		Refresh:    refreshRemote || c.opts.RefreshRemote,
		Frozen:     frozen,
	})
	schemas, err := c.loadExtensionSchemas(ctx, irCtx.Home)
	if err != nil {
		return nil, err
	}
	compOpts := compiler.Options{
		ReadRemote:       fetcher.ReadRemote,
		EntrySHA256:      c.opts.ConfigSHA256,
		ExtensionSchemas: schemas,
	}
	if c.opts.Source != "" {
		cleanEntry := filepath.Clean(c.configPath)
		compOpts.ReadFile = func(p string) ([]byte, error) {
			if filepath.Clean(p) == cleanEntry {
				return []byte(c.opts.Source), nil
			}
			return os.ReadFile(p)
		}
	}
	compiled := compiler.CompileFile(c.configPath, irCtx, compOpts)
	res := &CheckResult{
		Config:      compiled.Config,
		Diagnostics: compiled.Bag.Items,
		RemoteFiles: compiled.RemoteFiles,
	}
	if compiled.Bag.HasErrors() {
		res.PrettyError = compiled.Bag.FormatPretty(compiled.Sources)
	}
	return res, nil
}

// Check statically validates the configuration without touching the host.
func (c *Client) Check(ctx context.Context) (*CheckResult, error) {
	return c.compile(c.withRegistry(ctx), false, false)
}

// Configuration resolves and returns the current compiled configuration.
func (c *Client) Configuration(ctx context.Context) (ResolvedConfig, error) {
	res, err := c.compile(c.withRegistry(ctx), false, false)
	if err != nil {
		return ResolvedConfig{}, err
	}
	if len(res.Diagnostics) > 0 {
		return ResolvedConfig{}, fmt.Errorf("%s", res.PrettyError)
	}
	if res.Config == nil {
		return ResolvedConfig{}, fmt.Errorf("compilation produced no configuration")
	}
	return *res.Config, nil
}

// Plan computes reconciliation actions without installing prerequisites or writing locks/state.
func (c *Client) Plan(ctx context.Context, opts PlanOptions) ([]Action, error) {
	ctx = c.withRegistry(ctx)
	res, err := c.compile(ctx, opts.Frozen, opts.RefreshRemote)
	if err != nil {
		return nil, err
	}
	if len(res.Diagnostics) > 0 {
		return nil, fmt.Errorf("%s", res.PrettyError)
	}
	cfg := *res.Config
	if len(cfg.Extensions) > 0 {
		if _, err := extensions.ValidateConfig(ctx, cfg, c.extSchemaCacheDir(cfg.Context.Home)); err != nil {
			return nil, err
		}
	}
	hydrated, err := resources.HydrateResources(cfg)
	if err != nil {
		return nil, err
	}
	writeFalse := false
	locked, err := persistence.LockConfig(ctx, c.configPath, hydrated, func(ctx context.Context, r ir.Resource) (string, error) {
		return resources.ResolvePackageVersion(ctx, r, c.runner)
	}, persistence.LockOptions{
		Write:  &writeFalse,
		Frozen: opts.Frozen,
		Prefetch: func(ctx context.Context, pkgs []ir.Resource) context.Context {
			qctx := resources.WithQueryCache(ctx)
			resources.PrefetchPackages(qctx, pkgs, c.runner, resources.PrefetchLock)
			return qctx
		},
	})
	if err != nil {
		return nil, err
	}
	return reconcile.CreatePlan(ctx, locked.Config, c.runner, c.opts.OnProgress, nil)
}

// Build locks, manifests, and reconciles the configuration.
func (c *Client) Build(ctx context.Context, opts BuildOptions) ([]Action, error) {
	ctx = c.withRegistry(ctx)
	res, err := c.compile(ctx, opts.Frozen, opts.RefreshRemote)
	if err != nil {
		return nil, err
	}
	if len(res.Diagnostics) > 0 {
		return nil, fmt.Errorf("%s", res.PrettyError)
	}
	return reconcile.BuildConfiguration(ctx, c.configPath, *res.Config, c.runner, reconcile.BuildOptions{
		Frozen:     opts.Frozen,
		NoRemove:   opts.NoRemove,
		OnAction:   c.opts.OnAction,
		OnProgress: c.opts.OnProgress,
	})
}

// Upgrade refreshes all or selected package pins (and remote .ws pins when ids is empty) and reconciles.
func (c *Client) Upgrade(ctx context.Context, ids ...string) ([]Action, error) {
	ctx = c.withRegistry(ctx)
	refreshAll := len(ids) == 0
	res, err := c.compile(ctx, false, refreshAll)
	if err != nil {
		return nil, err
	}
	if len(res.Diagnostics) > 0 {
		return nil, fmt.Errorf("%s", res.PrettyError)
	}
	return reconcile.BuildConfiguration(ctx, c.configPath, *res.Config, c.runner, reconcile.BuildOptions{
		RefreshAll: refreshAll,
		RefreshIDs: ids,
		OnAction:   c.opts.OnAction,
		OnProgress: c.opts.OnProgress,
	})
}

// UpdateLock refreshes package and remote .ws pins in workstation.lock without installing packages.
func (c *Client) UpdateLock(ctx context.Context, ids ...string) (LockedConfigResult, error) {
	ctx = c.withRegistry(ctx)
	refreshAll := len(ids) == 0
	res, err := c.compile(ctx, false, refreshAll)
	if err != nil {
		return LockedConfigResult{}, err
	}
	if len(res.Diagnostics) > 0 {
		return LockedConfigResult{}, fmt.Errorf("%s", res.PrettyError)
	}
	hydrated, err := resources.HydrateResources(*res.Config)
	if err != nil {
		return LockedConfigResult{}, err
	}
	return persistence.LockConfig(ctx, c.configPath, hydrated, func(ctx context.Context, r ir.Resource) (string, error) {
		return resources.ResolvePackageVersion(ctx, r, c.runner)
	}, persistence.LockOptions{
		RefreshAll: refreshAll,
		RefreshIDs: ids,
		Prefetch: func(ctx context.Context, pkgs []ir.Resource) context.Context {
			qctx := resources.WithQueryCache(ctx)
			resources.PrefetchPackages(qctx, pkgs, c.runner, resources.PrefetchLock)
			return qctx
		},
	})
}

// Status inspects live resources against recorded ownership state without resolving new pins.
func (c *Client) Status(ctx context.Context) ([]ResourceStatus, error) {
	ctx = c.withRegistry(ctx)
	cfg, err := c.Configuration(ctx)
	if err != nil {
		return nil, err
	}
	hydrated, err := resources.HydrateResources(cfg)
	if err != nil {
		return nil, err
	}
	return diagnostics.InspectStatus(ctx, hydrated, c.runner)
}

// Doctor verifies required executables, extension binaries, and state validity.
func (c *Client) Doctor(ctx context.Context) ([]string, error) {
	ctx = c.withRegistry(ctx)
	cfg, err := c.Configuration(ctx)
	if err != nil {
		return nil, err
	}
	return diagnostics.Diagnose(cfg, os.Getenv("PATH"))
}

// History lists available recovery snapshot IDs.
func (c *Client) History(ctx context.Context) ([]string, error) {
	cfg, err := c.Configuration(ctx)
	if err != nil {
		return nil, err
	}
	return reconcile.ListHistory(cfg)
}

// Rollback previews or applies a compensating rollback to a recorded recovery snapshot.
func (c *Client) Rollback(ctx context.Context, snapshot string, apply bool) ([]Action, error) {
	ctx = c.withRegistry(ctx)
	cfg, err := c.Configuration(ctx)
	if err != nil {
		return nil, err
	}
	return reconcile.Rollback(ctx, cfg, snapshot, c.runner, apply)
}

// Task runs a declared named task or alias without reconciling resources.
func (c *Client) Task(ctx context.Context, name string, args ...string) (CommandResult, error) {
	ctx = c.withRegistry(ctx)
	cfg, err := c.Configuration(ctx)
	if err != nil {
		return CommandResult{}, err
	}
	return resources.RunTask(ctx, cfg, name, args, c.runner)
}
