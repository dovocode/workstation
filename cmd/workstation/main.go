package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/dovocode/workstation/internal/bootstrap"
	"github.com/dovocode/workstation/internal/diagnostics"
	"github.com/dovocode/workstation/internal/dsl/compiler"
	"github.com/dovocode/workstation/internal/dsl/format"
	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/lsp"
	"github.com/dovocode/workstation/internal/persistence"
	"github.com/dovocode/workstation/internal/reconcile"
	"github.com/dovocode/workstation/internal/remote"
	"github.com/dovocode/workstation/internal/render"
	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/internal/runtime/lima"
	"github.com/dovocode/workstation/internal/runtime/llamaswap"
	"github.com/dovocode/workstation/internal/runtime/microsandbox"
	"github.com/dovocode/workstation/internal/runtime/mobile"
	"github.com/dovocode/workstation/internal/runtime/netbird"
	"github.com/dovocode/workstation/internal/runtime/tailscale"
	"github.com/dovocode/workstation/internal/secrets"
	"github.com/dovocode/workstation/internal/selfupdate"
)

var version = "0.8.8"

const defaultConfigFile = "workstation.ws"

var verboseProgressRe = regexp.MustCompile(`^\s+(Inspect|Done):`)

type cliDeps struct {
	Stdout    io.Writer
	Stderr    io.Writer
	NewRunner func(progress, verbose bool) resources.Runner
}

func defaultDeps() cliDeps {
	return cliDeps{
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		NewRunner: func(progress, verbose bool) resources.Runner {
			return &resources.ProcessRunner{
				Progress: progress,
				Verbose:  verbose,
				Stdout:   os.Stdout,
				Stderr:   os.Stderr,
			}
		},
	}
}

func main() {
	os.Exit(runCLI(context.Background(), os.Args[1:], defaultDeps()))
}

func runCLI(ctx context.Context, args []string, deps cliDeps) int {
	if deps.Stdout == nil {
		deps.Stdout = os.Stdout
	}
	if deps.Stderr == nil {
		deps.Stderr = os.Stderr
	}
	if deps.NewRunner == nil {
		deps.NewRunner = defaultDeps().NewRunner
	}

	// Internal hidden runtime dispatch (`workstation _runtime <lima|microsandbox|mobile> <payload> <action> [args...]`).
	if len(args) > 0 && args[0] == "_runtime" {
		return runInternalRuntime(ctx, args[1:], deps)
	}

	opts, err := parseCLIArgs(args)
	if err != nil {
		fmt.Fprintln(deps.Stderr, err)
		return 1
	}
	if opts.ShowHelp {
		printHelp(deps.Stdout)
		return 0
	}
	if opts.ShowVersion {
		fmt.Fprintln(deps.Stdout, version)
		return 0
	}
	if opts.NoSecrets {
		ctx = secrets.WithNoSecrets(ctx, true)
	}
	ctx = secrets.WithResolver(ctx, secrets.ResolverFromContext(ctx))

	switch opts.Command {
	case "init":
		return runInit(opts, deps)
	case "fmt":
		return runFmt(opts, deps)
	case "lsp":
		var plat ir.Platform
		if opts.Platform != "" {
			if opts.Platform != string(ir.PlatformDarwin) && opts.Platform != string(ir.PlatformLinux) {
				fmt.Fprintf(deps.Stderr, "unsupported platform %q (expected darwin or linux)\n", opts.Platform)
				return 1
			}
			plat = ir.Platform(opts.Platform)
		}
		srv := lsp.NewServer(lsp.Options{
			Machine:  opts.Machine,
			Platform: plat,
			Version:  version,
		})
		if err := srv.Serve(ctx, os.Stdin, deps.Stdout); err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		return 0
	case "update":
		if err := selfupdate.Run(ctx, deps.NewRunner(true, true), selfupdate.Options{
			CurrentVersion: version,
			Out:            deps.Stdout,
		}); err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		return 0
	}

	// All remaining commands load workstation.ws (local file or remote URL/github: ref).
	entry, err := resolveConfigPath(opts.ConfigPath)
	if err != nil {
		fmt.Fprintln(deps.Stderr, err)
		return 1
	}
	if !opts.ListTasks && opts.Task == "" && opts.Command != "check" && opts.Command != "tools" {
		fmt.Fprintf(deps.Stdout, "Loading configuration: %s\n", entry)
	}
	irCtx, err := buildContext(entry, opts.Machine, opts.Platform)
	if err != nil {
		fmt.Fprintln(deps.Stderr, err)
		return 1
	}

	lockPath := persistence.LockPathForConfig(entry, irCtx.Machine, irCtx.Home)
	lockedRemotes, err := persistence.ReadLockedRemotes(lockPath)
	if err != nil {
		fmt.Fprintln(deps.Stderr, err)
		return 1
	}
	refreshRemote := opts.RefreshRemote ||
		(opts.Command == "lock" && len(opts.ExtraArgs) == 1 && opts.ExtraArgs[0] == "update") ||
		(opts.Command == "upgrade" && len(opts.UpgradeIDs) == 0)
	fetcher := remote.NewFetcher(remote.FetcherOptions{
		CacheDir:   remote.DefaultCacheDir(irCtx.Home),
		LockedPins: lockedRemotes,
		Refresh:    refreshRemote,
		Frozen:     opts.Frozen,
		Version:    version,
	})

	extCacheDir := extensions.DefaultSchemaCacheDir(irCtx.Home)
	compiled := compiler.CompileFile(entry, irCtx, compiler.Options{
		ReadRemote:       fetcher.ReadRemote,
		EntrySHA256:      opts.ConfigSHA256,
		ExtensionSchemas: extensions.LoadAllCachedSchemas(extCacheDir),
	})
	if compiled.Bag.HasErrors() {
		fmt.Fprint(deps.Stderr, compiled.Bag.FormatPretty(compiled.Sources))
		fmt.Fprintf(deps.Stderr, "\nFound %d error(s).\n", len(compiled.Bag.Items))
		return 1
	}
	if compiled.Config == nil {
		fmt.Fprintln(deps.Stderr, "compilation produced no configuration")
		return 1
	}
	cfg := *compiled.Config

	if opts.Command == "check" {
		if opts.VerifyExtensions && len(cfg.Extensions) > 0 {
			if _, err := extensions.ValidateConfig(ctx, cfg, extCacheDir); err != nil {
				fmt.Fprintln(deps.Stderr, err)
				return 1
			}
		}
		return runCheckOutput(entry, cfg, opts, deps)
	}
	if opts.Command == "tools" {
		return runToolsDoc(cfg, deps)
	}
	if opts.ListTasks {
		return runListTasks(cfg, deps)
	}
	if opts.Command == "migrate-state" {
		return runMigrateState(ctx, entry, cfg, opts, deps)
	}
	if opts.Command == "history" {
		if len(opts.ExtraArgs) > 0 {
			fmt.Fprintln(deps.Stderr, "history accepts no arguments")
			return 1
		}
		history, err := reconcile.ListHistory(cfg)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		if len(history) == 0 {
			fmt.Fprintln(deps.Stdout, "No recovery snapshots.")
		} else {
			fmt.Fprintln(deps.Stdout, strings.Join(history, "\n"))
		}
		return 0
	}

	runner := deps.NewRunner(true, opts.Verbose)

	switch opts.Command {
	case "doctor":
		if len(opts.ExtraArgs) > 0 {
			fmt.Fprintln(deps.Stderr, "doctor accepts no arguments")
			return 1
		}
		msgs, err := diagnostics.Diagnose(cfg, os.Getenv("PATH"))
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		missing := false
		for _, m := range msgs {
			fmt.Fprintln(deps.Stdout, m)
			if strings.HasPrefix(m, "MISSING") {
				missing = true
			}
		}
		if missing {
			return 1
		}
		return 0

	case "status":
		if len(opts.ExtraArgs) > 0 {
			fmt.Fprintln(deps.Stderr, "status accepts no arguments")
			return 1
		}
		hydrated, err := resources.HydrateResources(cfg)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		statuses, err := diagnostics.InspectStatus(ctx, hydrated, runner)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		converged := 0
		for _, st := range statuses {
			detail := ""
			if st.Detail != "" {
				detail = fmt.Sprintf(" (%s)", st.Detail)
			}
			fmt.Fprintf(deps.Stdout, "%s: %s%s\n", st.Status, st.ID, detail)
			if st.Status == "converged" {
				converged++
			}
		}
		fmt.Fprintf(deps.Stdout, "%d/%d resources converged.\n", converged, len(statuses))
		if converged != len(statuses) {
			return 1
		}
		return 0

	case "lock":
		if len(opts.ExtraArgs) == 0 || opts.ExtraArgs[0] != "update" {
			fmt.Fprintln(deps.Stderr, "Usage: workstation [--config PATH] lock update [package:manager:name ...]")
			return 1
		}
		hydrated, err := resources.HydrateResources(cfg)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		ids := opts.ExtraArgs[1:]
		lockOpts := persistence.LockOptions{
			RefreshAll: len(ids) == 0,
			RefreshIDs: ids,
			Prefetch: func(ctx context.Context, pkgs []ir.Resource) context.Context {
				qctx := resources.WithQueryCache(ctx)
				resources.PrefetchPackages(qctx, pkgs, runner, resources.PrefetchLock)
				return qctx
			},
		}
		res, err := persistence.LockConfig(ctx, entry, hydrated, func(ctx context.Context, r ir.Resource) (string, error) {
			return resources.ResolvePackageVersion(ctx, r, runner)
		}, lockOpts)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		statusWord := "unchanged"
		if res.Changed {
			statusWord = "updated"
		}
		fmt.Fprintf(deps.Stdout, "Lock %s: %s. No packages installed.\n", statusWord, res.Path)
		return 0

	case "rollback":
		if len(opts.ExtraArgs) < 1 || len(opts.ExtraArgs) > 2 || (len(opts.ExtraArgs) == 2 && opts.ExtraArgs[1] != "--apply") {
			fmt.Fprintln(deps.Stderr, "Usage: workstation [--config PATH] rollback RUN [--apply]")
			return 1
		}
		snapshot := opts.ExtraArgs[0]
		apply := len(opts.ExtraArgs) == 2 && opts.ExtraArgs[1] == "--apply"
		actions, err := reconcile.Rollback(ctx, cfg, snapshot, runner, apply)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		for _, a := range actions {
			printAction(deps.Stdout, a)
		}
		if apply {
			fmt.Fprintf(deps.Stdout, "Rolled back %d action(s).\n", len(actions))
		} else {
			fmt.Fprintf(deps.Stdout, "Rollback preview: %d action(s).\n", len(actions))
		}
		return 0

	case "plan":
		if len(cfg.Extensions) > 0 {
			if _, err := extensions.ValidateConfig(ctx, cfg, extCacheDir); err != nil {
				fmt.Fprintln(deps.Stderr, err)
				return 1
			}
		}
		hydrated, err := resources.HydrateResources(cfg)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		writeFalse := false
		locked, err := persistence.LockConfig(ctx, entry, hydrated, func(ctx context.Context, r ir.Resource) (string, error) {
			return resources.ResolvePackageVersion(ctx, r, runner)
		}, persistence.LockOptions{
			Write:  &writeFalse,
			Frozen: opts.Frozen,
			Prefetch: func(ctx context.Context, pkgs []ir.Resource) context.Context {
				qctx := resources.WithQueryCache(ctx)
				resources.PrefetchPackages(qctx, pkgs, runner, resources.PrefetchLock)
				return qctx
			},
		})
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		actions, err := reconcile.CreatePlan(ctx, locked.Config, runner, nil, nil)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		for _, a := range actions {
			printAction(deps.Stdout, a)
		}
		fmt.Fprintf(deps.Stdout, "Plan: %d action(s). No changes applied.\n", len(actions))
		return 0

	case "build", "upgrade":
		buildOpts := reconcile.BuildOptions{
			Frozen:     opts.Frozen,
			NoRemove:   opts.NoRemove,
			RefreshAll: opts.Command == "upgrade" && len(opts.UpgradeIDs) == 0,
			RefreshIDs: opts.UpgradeIDs,
			OnAction:   func(a reconcile.Action) { printAction(deps.Stdout, a) },
			OnProgress: func(msg string) {
				if opts.Verbose || !verboseProgressRe.MatchString(msg) {
					fmt.Fprintln(deps.Stdout, msg)
				}
			},
		}
		actions, err := reconcile.BuildConfiguration(ctx, entry, cfg, runner, buildOpts)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		if len(actions) > 0 {
			fmt.Fprintf(deps.Stdout, "Reconciled %d action(s).\n", len(actions))
		} else {
			fmt.Fprintln(deps.Stdout, "Workstation is already converged.")
		}
		return 0
	}

	// Custom task execution
	if opts.Task != "" {
		if err := bootstrap.EnsurePrerequisites(ctx, cfg, runner, opts.Task, nil); err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		taskRunner := deps.NewRunner(true, true)
		res, err := resources.RunTask(ctx, cfg, opts.Task, opts.TaskArgs, taskRunner)
		if err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		return res.ExitCode
	}

	printHelp(deps.Stdout)
	return 0
}

func runInternalRuntime(ctx context.Context, args []string, deps cliDeps) int {
	if len(args) < 3 {
		fmt.Fprintln(deps.Stderr, "Usage: workstation _runtime <lima|microsandbox|mobile> <payload-json> <action> [args...]")
		return 1
	}
	kind, payload, action, extra := args[0], args[1], args[2], args[3:]
	runner := deps.NewRunner(false, false)
	switch kind {
	case "lima":
		return lima.Run(ctx, payload, action, extra, runner, deps.Stdout, deps.Stderr)
	case "llama-swap":
		return llamaswap.Run(ctx, payload, action, extra, runner, deps.Stdout, deps.Stderr)
	case "microsandbox":
		return microsandbox.Run(ctx, payload, action, extra, runner, deps.Stdout, deps.Stderr)
	case "mobile":
		return mobile.Run(ctx, payload, action, extra, runner, deps.Stdout, deps.Stderr)
	case "netbird":
		return netbird.Run(ctx, payload, action, extra, runner, deps.Stdout, deps.Stderr)
	case "tailscale":
		return tailscale.Run(ctx, payload, action, extra, runner, deps.Stdout, deps.Stderr)
	default:
		fmt.Fprintf(deps.Stderr, "unknown internal runtime: %s\n", kind)
		return 1
	}
}

func printAction(w io.Writer, a reconcile.Action) {
	fmt.Fprintf(w, "> %-6s %s (%s)\n", a.Type, a.ID, a.Reason)
}

func printHelp(w io.Writer) {
	fmt.Fprintf(w, `Usage: workstation <command> [options]
       workstation <task> [--] [args...]

Loads workstation.ws, updates workstation.lock, writes a resolved
config.toml, and reconciles it.

Commands:
  help              Show command help
  init              Create a starter workstation.ws without overwriting
  check             Statically type-check and resolve a workstation.ws file
  fmt               Format .ws configuration files canonically
  lsp               Run the .ws Language Server Protocol server over stdio
  tools             Print the generated per-machine TOOLS.md inventory for agents
  build             Reconcile the workstation
  upgrade [IDs]     Refresh package pins and reconcile the workstation
  plan              Preview reconciliation without writing locks or state
  status            Inspect drift against recorded state and pins
  doctor            Check executables and explain backend capabilities
  history           List recovery snapshot IDs
  rollback RUN      Preview file or pinned mise restoration; --apply executes
  lock update [IDs] Refresh package pins without installation
  migrate-state     Migrate v1 TypeScript ownership state and claims to v2
  update            Update Workstation itself

Options:
  --version         Show the Workstation version without loading configuration
  --frozen-lockfile Reject missing or changed lock pins (packages and remote .ws files)
  --no-remove       Reject plans containing resource removals
  --no-secrets      Skip external secret provider lookups during plan/status
  --refresh-remote     Re-fetch cached or locked remote .ws files
  --verify-extensions  Query declared extensions (describe) and validate ext schemas during check
  --config PATH        Local .ws path or remote https:// / github:owner/repo/file.ws@ref
  --sha256 HEX      Expected SHA-256 digest when --config is a remote .ws file
  --machine NAME    Override the short hostname
  --platform OS     Override target platform for check (darwin or linux)
  --list-tasks      List configured tasks and aliases
  -v, --verbose     Also stream inspection and version-query output
  -h, --help        Show this help
`)
}

func runCheckOutput(entry string, cfg ir.ResolvedConfig, opts cliOptions, deps cliDeps) int {
	if opts.JSONOut {
		enc := json.NewEncoder(deps.Stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		if err := enc.Encode(cfg); err != nil {
			fmt.Fprintln(deps.Stderr, err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(deps.Stdout, "OK %s (%s/%s): %d resource(s), %d task(s), %d alias(es)\n",
		entry, cfg.Context.Platform, cfg.Context.Machine,
		len(cfg.Resources), len(cfg.Tasks), len(cfg.Aliases))
	return 0
}

func runToolsDoc(cfg ir.ResolvedConfig, deps cliDeps) int {
	for _, r := range cfg.Resources {
		if r.Kind == ir.KindGeneratedFile && r.Format == ir.FormatText && filepath.Base(r.Target) == "TOOLS.md" {
			if s, ok := r.Value.(string); ok && s != "" {
				fmt.Fprint(deps.Stdout, s)
				return 0
			}
		}
	}
	fmt.Fprint(deps.Stdout, render.AgentToolsMarkdown(cfg, render.AgentToolsOptions{}))
	return 0
}

func runListTasks(cfg ir.ResolvedConfig, deps cliDeps) int {
	taskNames := make([]string, 0, len(cfg.Tasks))
	for name := range cfg.Tasks {
		taskNames = append(taskNames, name)
	}
	slices.Sort(taskNames)
	for _, name := range taskNames {
		t := cfg.Tasks[name]
		if t.Description != "" {
			fmt.Fprintf(deps.Stdout, "%s  %s\n", name, t.Description)
		} else {
			fmt.Fprintln(deps.Stdout, name)
		}
	}
	aliasNames := make([]string, 0, len(cfg.Aliases))
	for name := range cfg.Aliases {
		aliasNames = append(aliasNames, name)
	}
	slices.Sort(aliasNames)
	for _, name := range aliasNames {
		fmt.Fprintf(deps.Stdout, "%s -> %s\n", name, cfg.Aliases[name])
	}
	return 0
}

func runMigrateState(ctx context.Context, entry string, cfg ir.ResolvedConfig, opts cliOptions, deps cliDeps) int {
	fromState := opts.FromStateFile
	if fromState == "" {
		fromCfg := opts.FromConfig
		if fromCfg == "" {
			fromCfg = filepath.Join(filepath.Dir(entry), "workstation.config.ts")
		}
		fromState = ir.DefaultStateFile("", fromCfg, cfg.Context.Machine, cfg.Context.Home)
	}
	res, err := persistence.MigrateState(ctx, persistence.MigrateStateOptions{
		FromStateFile: fromState,
		ToConfig:      cfg,
		Force:         opts.Force,
	})
	if err != nil {
		fmt.Fprintln(deps.Stderr, err)
		return 1
	}
	fmt.Fprintf(deps.Stdout, "Migrated %d resource(s), %d claim(s), and %d history snapshot(s) from %s to %s.\n",
		res.ResourcesMigrated, res.ClaimsUpdated, res.HistoryCopied, res.FromStateFile, res.ToStateFile)
	return 0
}

func runFmt(opts cliOptions, deps cliDeps) int {
	targets := opts.ExtraArgs
	if len(targets) == 0 {
		targets = []string{defaultConfigFile}
	}
	unformatted := 0
	for _, path := range targets {
		if remote.IsRemote(path) {
			fmt.Fprintf(deps.Stderr, "cannot format remote .ws file: %s\n", path)
			return 1
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(deps.Stderr, "cannot read %s: %v\n", path, err)
			return 1
		}
		formatted, bag := format.Source(path, string(raw))
		if bag.HasErrors() {
			fmt.Fprint(deps.Stderr, bag.FormatPretty(map[string]string{path: string(raw)}))
			return 1
		}
		if opts.FmtCheck {
			if formatted != string(raw) {
				fmt.Fprintln(deps.Stderr, path)
				unformatted++
			}
			continue
		}
		if opts.FmtWrite {
			if formatted != string(raw) {
				if err := os.WriteFile(path, []byte(formatted), 0o644); err != nil {
					fmt.Fprintf(deps.Stderr, "cannot write %s: %v\n", path, err)
					return 1
				}
			}
			continue
		}
		fmt.Fprint(deps.Stdout, formatted)
	}
	if opts.FmtCheck && unformatted > 0 {
		return 1
	}
	return 0
}

func runInit(opts cliOptions, deps cliDeps) int {
	target := opts.ConfigPath
	if target == "" {
		target = defaultConfigFile
	}
	if remote.IsRemote(target) {
		fmt.Fprintf(deps.Stderr, "cannot initialize a remote configuration URL: %s\n", target)
		return 1
	}
	if _, err := os.Stat(target); err == nil {
		fmt.Fprintf(deps.Stderr, "Refusing to overwrite existing configuration: %s\n", target)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		fmt.Fprintf(deps.Stderr, "cannot create parent directory: %v\n", err)
		return 1
	}
	if err := os.WriteFile(target, []byte(starterTemplate), 0o644); err != nil {
		fmt.Fprintf(deps.Stderr, "cannot write %s: %v\n", target, err)
		return 1
	}
	fmt.Fprintf(deps.Stdout, "Created %s\n", target)
	fmt.Fprintln(deps.Stdout, "Edit the configuration, then run workstation build with the same --config path if provided.")
	fmt.Fprintln(deps.Stdout, "No tools installed or setup applied.")
	return 0
}

func resolveConfigPath(explicit string) (string, error) {
	if explicit != "" {
		if remote.IsRemote(explicit) {
			ref, err := remote.ParseRef(explicit)
			if err != nil {
				return "", err
			}
			return ref.Canonical, nil
		}
		return filepath.Abs(explicit)
	}
	abs, err := filepath.Abs(defaultConfigFile)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err == nil {
		return abs, nil
	}
	if _, err := os.Stat("workstation.config.ts"); err == nil {
		return "", fmt.Errorf("no %s found, but legacy workstation.config.ts exists; migrate to workstation.ws or pass --config PATH", defaultConfigFile)
	}
	return "", fmt.Errorf("no configuration found (%s)", defaultConfigFile)
}

func buildContext(entryPath, machineOverride, platformOverride string) (ir.Context, error) {
	host, err := os.Hostname()
	if err != nil {
		return ir.Context{}, err
	}
	machine := machineOverride
	if machine == "" {
		machine = strings.Split(host, ".")[0]
	}
	platStr := platformOverride
	if platStr == "" {
		platStr = runtime.GOOS
	}
	if platStr != string(ir.PlatformDarwin) && platStr != string(ir.PlatformLinux) {
		return ir.Context{}, fmt.Errorf("unsupported platform %q (expected darwin or linux)", platStr)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ir.Context{}, err
	}
	configDir := filepath.Dir(entryPath)
	if remote.IsRemote(entryPath) {
		configDir = filepath.Dir(ir.DefaultStateFile("", entryPath, machine, home))
	}
	return ir.Context{
		Machine:   machine,
		Hostname:  host,
		Platform:  ir.Platform(platStr),
		Arch:      ir.DefaultArch(),
		User:      ir.CurrentUsername(),
		Home:      home,
		ConfigDir: configDir,
	}, nil
}

const starterTemplate = `// Starter Workstation configuration
workstation "my-workstation" {
  managers {
    darwin = brew
    linux  = apt
  }

  package_ownership {
    mise = own
  }
}

let versions: map[string, string] = { node = "lts" }

tools mise versions

tools system ["git", "jq"]

file mise "~/.config/mise/config.toml" {
  tools = versions
}

task "hi" {
  description = "Print a greeting"
  command     = "echo"
  args        = ["hello from ${ctx.machine}"]
}

alias h = "hi"
`
