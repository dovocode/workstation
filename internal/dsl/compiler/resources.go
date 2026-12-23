package compiler

import (
	"encoding/base64"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/dsl/diag"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/secrets"
)

func (c *compiler) evalResourceForHandle(stmt ast.Stmt, sc *evalScope) Value {
	switch s := stmt.(type) {
	case *ast.ToolsStmt:
		return c.evalTools(s, sc)
	case *ast.EditorExtensionsStmt:
		return c.evalEditorExtensions(s, sc)
	case *ast.FileStmt:
		return c.evalFile(s, sc)
	case *ast.ShellStmt:
		return c.evalShell(s, sc)
	case *ast.SymlinkStmt:
		return c.evalSymlink(s, sc)
	case *ast.ResourceBlockStmt:
		return c.evalResourceBlock(s, sc)
	case *ast.ExtResourceStmt:
		return c.evalExtResource(s, sc)
	default:
		c.bag.Add(stmt.GetSpan(), "E2050", "only resource declarations can be bound with 'let'", "")
		return invalidVal()
	}
}

func (c *compiler) resolveManager(raw string, span diag.Span, sc *evalScope) (ir.PackageManager, bool) {
	mgr := normalizeManagerName(raw)
	if mgr == ir.ManagerSystem {
		plat := c.effectivePlatform(sc)
		if configured, ok := c.managers[plat]; ok {
			return configured, true
		}
		if plat == ir.PlatformDarwin {
			return ir.ManagerBrew, true
		}
		return c.opts.DetectLinuxManager(), true
	}
	if !isConcreteManager(mgr) {
		c.bag.Add(span, "E2051", fmt.Sprintf("unknown package manager %q", raw), "valid managers: mise, brew, brew_cask, apt, dnf, yum, pacman, flatpak, mas, system")
		return "", false
	}
	return mgr, true
}

func (c *compiler) evalTools(s *ast.ToolsStmt, sc *evalScope) Value {
	mgr, ok := c.resolveManager(s.Manager, s.Span, sc)
	if !ok {
		return invalidVal()
	}

	// Platform compatibility checks.
	if mgr == ir.ManagerMas {
		c.requirePlatform(ir.PlatformDarwin, "tools mas", s.Span, sc)
	}
	if mgr == ir.ManagerPacman || mgr == ir.ManagerFlatpak {
		c.requirePlatform(ir.PlatformLinux, fmt.Sprintf("tools %s", s.Manager), s.Span, sc)
	}

	// Parse optional options block.
	var ownership ir.PackageOwnership
	var upgrade *ir.BrewCaskUpgradeOptions
	var flatpakOpts *ir.FlatpakOptions
	var dependsOn []string

	for _, f := range s.Fields {
		switch f.Key {
		case "ownership":
			pol, ok := c.evalEnum(f.Value, sc, []string{"adopt", "own"})
			if ok {
				ownership = ir.PackageOwnership(pol)
			}
		case "greedy":
			if mgr != ir.ManagerBrewCask {
				c.bag.Add(f.KeySpan, "E2052", "'greedy' is only valid for tools brew_cask", "")
				continue
			}
			b, ok := c.evalBool(f.Value, sc, "greedy")
			if ok {
				if upgrade == nil {
					upgrade = &ir.BrewCaskUpgradeOptions{}
				}
				upgrade.Greedy = &b
			}
		case "force":
			if mgr != ir.ManagerBrewCask {
				c.bag.Add(f.KeySpan, "E2052", "'force' is only valid for tools brew_cask", "")
				continue
			}
			b, ok := c.evalBool(f.Value, sc, "force")
			if ok {
				if upgrade == nil {
					upgrade = &ir.BrewCaskUpgradeOptions{}
				}
				upgrade.Force = &b
			}
		case "scope":
			if mgr != ir.ManagerFlatpak {
				c.bag.Add(f.KeySpan, "E2052", "'scope' is only valid for tools flatpak", "")
				continue
			}
			scopeVal, ok := c.evalEnum(f.Value, sc, []string{"user", "system"})
			if ok {
				if flatpakOpts == nil {
					flatpakOpts = &ir.FlatpakOptions{}
				}
				flatpakOpts.Scope = scopeVal
			}
		case "remote":
			if mgr != ir.ManagerFlatpak {
				c.bag.Add(f.KeySpan, "E2052", "'remote' is only valid for tools flatpak", "")
				continue
			}
			rem, ok := c.evalString(f.Value, sc, "remote")
			if ok {
				if !ir.ValidFlatpakToken(rem) {
					c.bag.Add(f.Value.GetSpan(), "E2052", fmt.Sprintf("invalid Flatpak remote %q", rem), "")
					continue
				}
				if flatpakOpts == nil {
					flatpakOpts = &ir.FlatpakOptions{}
				}
				flatpakOpts.Remote = rem
			}
		case "branch":
			if mgr != ir.ManagerFlatpak {
				c.bag.Add(f.KeySpan, "E2052", "'branch' is only valid for tools flatpak", "")
				continue
			}
			br, ok := c.evalString(f.Value, sc, "branch")
			if ok {
				if !ir.ValidFlatpakToken(br) {
					c.bag.Add(f.Value.GetSpan(), "E2052", fmt.Sprintf("invalid Flatpak branch %q", br), "")
					continue
				}
				if flatpakOpts == nil {
					flatpakOpts = &ir.FlatpakOptions{}
				}
				flatpakOpts.Branch = br
			}
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2053", fmt.Sprintf("unknown option %q in tools %s", f.Key, s.Manager), "")
		}
	}

	if ownership == "" {
		ownership = c.ownership[mgr]
	}
	if mgr == ir.ManagerFlatpak {
		if flatpakOpts == nil {
			flatpakOpts = &ir.FlatpakOptions{}
		}
		if flatpakOpts.Scope == "" {
			flatpakOpts.Scope = "user"
		}
		if flatpakOpts.Remote == "" {
			flatpakOpts.Remote = "flathub"
		}
		if flatpakOpts.Branch == "" {
			flatpakOpts.Branch = "stable"
		}
	}

	pkgsVal := c.evalExpr(s.Packages, sc)
	if pkgsVal.Kind == ValInvalid {
		return invalidVal()
	}

	type pkgSpec struct {
		name    string
		version string
	}
	var specs []pkgSpec

	switch pkgsVal.Kind {
	case ValList:
		for _, item := range pkgsVal.List {
			switch item.Kind {
			case ValString:
				ver := ""
				if mgr == ir.ManagerMise {
					ver = "latest"
				}
				specs = append(specs, pkgSpec{name: item.Str, version: ver})
			case ValInt:
				if mgr != ir.ManagerMas {
					c.bag.Add(s.Packages.GetSpan(), "E2054", fmt.Sprintf("tools %s expects string package names, got int", s.Manager), "")
					continue
				}
				if item.Int <= 0 {
					c.bag.Add(s.Packages.GetSpan(), "E2054", fmt.Sprintf("invalid Mac App Store ID: %d", item.Int), "MAS IDs must be positive integers")
					continue
				}
				specs = append(specs, pkgSpec{name: strconv.FormatInt(item.Int, 10)})
			case ValInvalid:
				continue
			default:
				c.bag.Add(s.Packages.GetSpan(), "E2054", fmt.Sprintf("invalid package entry of type %s", item.Kind), "")
			}
		}
	case ValMap:
		if mgr != ir.ManagerMise {
			c.bag.Add(s.Packages.GetSpan(), "E2054", fmt.Sprintf("only tools mise accepts a version map; tools %s requires a list", s.Manager), "pass a list like [\"git\", \"jq\"]")
			return invalidVal()
		}
		for _, name := range pkgsVal.MapKeys {
			v := pkgsVal.Map[name]
			if v.Kind != ValString {
				if v.Kind != ValInvalid {
					c.bag.Add(s.Packages.GetSpan(), "E2054", fmt.Sprintf("version for mise tool %q must be string, got %s", name, v.Kind), "")
				}
				continue
			}
			specs = append(specs, pkgSpec{name: name, version: v.Str})
		}
	default:
		c.bag.Add(s.Packages.GetSpan(), "E2054", fmt.Sprintf("tools %s expects a list or version map, got %s", s.Manager, pkgsVal.Kind), "")
		return invalidVal()
	}

	byName := make(map[string]string, len(specs))
	ids := make([]string, 0, len(specs))
	for _, sp := range specs {
		if !ir.ValidPackageName(mgr, sp.name) {
			c.bag.Add(s.Packages.GetSpan(), "E2055", fmt.Sprintf("invalid %s package ID %q", mgr, sp.name), "")
			continue
		}
		res := ir.Resource{
			Kind:      ir.KindPackage,
			Manager:   mgr,
			Name:      sp.name,
			Version:   sp.version,
			Ownership: ownership,
			Upgrade:   upgrade,
			Flatpak:   flatpakOpts,
			DependsOn: dependsOn,
		}
		id := c.addResource(res, s.Override, s.Span, sc)
		byName[sp.name] = id
		ids = append(ids, id)
	}
	return Value{Kind: ValResourceGroup, ResourceIDs: ids, ResourceBy: byName}
}

func (c *compiler) evalFile(s *ast.FileStmt, sc *evalScope) Value {
	targetStr, ok := c.evalString(s.Target, sc, "target")
	if !ok {
		return invalidVal()
	}
	target := ir.ExpandPath(targetStr, c.ctx, false)

	var (
		format          ir.StructuredFormat
		ifExists        ir.IfExistsPolicy
		mode            *int
		value           any
		hasValue        bool
		renderedContent *string
		miseSelectors   map[string]string
		miseSettings    map[string]any
		miseEnv         map[string]any
		injectStart     string
		injectEnd       string
		injectContent   string
		deleteKeys      []string
		deleteKeysSpan  diag.Span
		mergeDefaults   map[string]any
		defaultsSpan    diag.Span
		valueSpan       diag.Span
		valueKind       ValKind
		dependsOn       []string
	)

	// Map DSL file format to IR format and defaults.
	switch s.Format {
	case "toml", "yaml", "json", "jsonc":
		format = ir.StructuredFormat(s.Format)
		ifExists = ir.IfExistsOverwrite
	case "dotenv":
		format = ir.FormatDotenv
		ifExists = ir.IfExistsMerge
		m := 0o600
		mode = &m
	case "mise":
		format = ir.FormatTOML
		ifExists = ir.IfExistsOverwrite
		miseSettings = map[string]any{}
	case "inject":
		format = ir.FormatBash
		ifExists = ir.IfExistsInject
	default:
		c.bag.Add(s.Span, "E2060", fmt.Sprintf("unknown file format %q", s.Format), "valid formats: toml, yaml, json, jsonc, dotenv, mise, inject")
		return invalidVal()
	}

	allowNull := s.Format == "json" || s.Format == "yaml" || s.Format == "jsonc"

	for _, blk := range s.Blocks {
		c.bag.Add(blk.Span, "E2061", fmt.Sprintf("unexpected nested block %q in file %s", blk.Name, s.Format), "use 'key = { ... }' for structured fields")
	}

	for _, f := range s.Fields {
		switch f.Key {
		case "if_exists":
			if s.Format == "inject" {
				c.bag.Add(f.KeySpan, "E2062", "'if_exists' is fixed to 'inject' for file inject", "")
				continue
			}
			pol, ok := c.evalEnum(f.Value, sc, []string{"overwrite", "update", "ignore", "merge"})
			if !ok {
				continue
			}
			if pol == "merge" && s.Format != "dotenv" && s.Format != "json" && s.Format != "toml" {
				c.bag.Add(f.Value.GetSpan(), "E2062", "'if_exists = merge' is only valid for file dotenv, json, or toml", "use overwrite, update, or ignore")
				continue
			}
			ifExists = ir.IfExistsPolicy(pol)
		case "delete_keys":
			if s.Format != "json" && s.Format != "toml" {
				c.bag.Add(f.KeySpan, "E2063", "'delete_keys' is only valid for file json or file toml with if_exists = merge", "")
				continue
			}
			if keys, ok := c.evalStringList(f.Value, sc, "delete_keys"); ok {
				for _, k := range keys {
					if strings.TrimSpace(k) == "" || strings.HasPrefix(k, ".") || strings.HasSuffix(k, ".") || strings.Contains(k, "..") {
						c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("invalid delete_keys entry %q", k), "use a non-empty key or dot-separated path such as \"features.legacy\"")
					}
				}
				deleteKeys = keys
				deleteKeysSpan = f.KeySpan
			}
		case "defaults":
			if s.Format != "json" && s.Format != "toml" {
				c.bag.Add(f.KeySpan, "E2063", "'defaults' is only valid for file json or file toml with if_exists = merge", "")
				continue
			}
			v := c.evalExpr(f.Value, sc)
			if v.Kind == ValInvalid {
				continue
			}
			if v.Kind != ValMap {
				c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("file %s 'defaults' must be a map, got %s", s.Format, v.Kind), "")
				continue
			}
			cv, err := v.ToConfigValue(allowNull)
			if err != nil {
				c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("invalid %s defaults: %v", s.Format, err), "")
				continue
			}
			mergeDefaults = cv.(map[string]any)
			defaultsSpan = f.KeySpan
		case "mode":
			m, ok := c.evalOctalMode(f.Value, sc)
			if ok {
				mode = &m
			}
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		case "value":
			if s.Format == "dotenv" || s.Format == "mise" || s.Format == "inject" {
				c.bag.Add(f.KeySpan, "E2063", fmt.Sprintf("file %s does not accept 'value'", s.Format), "")
				continue
			}
			v := c.evalExpr(f.Value, sc)
			if v.Kind == ValInvalid {
				continue
			}
			if s.Format == "toml" && v.Kind != ValMap {
				c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("file toml 'value' must be a map, got %s", v.Kind), "")
				continue
			}
			cv, err := v.ToConfigValue(allowNull)
			if err != nil {
				c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("invalid %s value: %v", s.Format, err), "")
				continue
			}
			value = cv
			hasValue = true
			valueKind = v.Kind
			valueSpan = f.Value.GetSpan()
		case "content":
			str, ok := c.evalString(f.Value, sc, "content")
			if !ok {
				continue
			}
			switch s.Format {
			case "jsonc":
				cp := str
				renderedContent = &cp
				hasValue = true
			case "inject":
				injectContent = str
				hasValue = true
			default:
				c.bag.Add(f.KeySpan, "E2063", fmt.Sprintf("'content' is only valid for file jsonc or file inject (not file %s)", s.Format), "")
			}
		case "values":
			if s.Format != "dotenv" {
				c.bag.Add(f.KeySpan, "E2063", "'values' is only valid for file dotenv", "use 'value = { ... }' for structured files")
				continue
			}
			sm, ok := c.evalStringMap(f.Value, sc, "values")
			if ok {
				for k, v := range sm {
					if strings.ContainsAny(v, "\x00\r\n'") {
						c.bag.Add(f.Value.GetSpan(), "E2064", fmt.Sprintf("dotenv value for %q cannot contain newlines, NUL, or single quotes", k), "")
					}
				}
				m := make(map[string]any, len(sm))
				for k, v := range sm {
					m[k] = v
				}
				value = m
				hasValue = true
			}
		case "tools":
			if s.Format != "mise" {
				c.bag.Add(f.KeySpan, "E2063", "'tools' is only valid for file mise", "")
				continue
			}
			sm, ok := c.evalStringMap(f.Value, sc, "tools")
			if ok {
				miseSelectors = sm
				hasValue = true
			}
		case "settings":
			if s.Format != "mise" {
				c.bag.Add(f.KeySpan, "E2063", "'settings' is only valid for file mise", "")
				continue
			}
			v := c.evalExpr(f.Value, sc)
			if v.Kind == ValMap {
				cv, err := v.ToConfigValue(false)
				if err != nil {
					c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("invalid mise settings: %v", err), "")
				} else if m, ok := cv.(map[string]any); ok {
					miseSettings = m
				}
			} else if v.Kind != ValInvalid {
				c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("mise settings must be a map, got %s", v.Kind), "")
			}
		case "env":
			if s.Format != "mise" {
				c.bag.Add(f.KeySpan, "E2063", "'env' is only valid for file mise", "")
				continue
			}
			v := c.evalExpr(f.Value, sc)
			if v.Kind == ValMap {
				cv, err := v.ToConfigValue(false)
				if err != nil {
					c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("invalid mise env: %v", err), "")
				} else if m, ok := cv.(map[string]any); ok {
					miseEnv = m
				}
			} else if v.Kind != ValInvalid {
				c.bag.Add(f.Value.GetSpan(), "E2063", fmt.Sprintf("mise env must be a map, got %s", v.Kind), "")
			}
		case "start":
			if s.Format != "inject" {
				c.bag.Add(f.KeySpan, "E2063", "'start' marker is only valid for file inject", "")
				continue
			}
			if str, ok := c.evalString(f.Value, sc, "start"); ok {
				injectStart = str
			}
		case "end":
			if s.Format != "inject" {
				c.bag.Add(f.KeySpan, "E2063", "'end' marker is only valid for file inject", "")
				continue
			}
			if str, ok := c.evalString(f.Value, sc, "end"); ok {
				injectEnd = str
			}
		default:
			c.bag.Add(f.KeySpan, "E2065", fmt.Sprintf("unknown field %q in file %s", f.Key, s.Format), "")
		}
	}

	// Required field checks per format.
	switch s.Format {
	case "mise":
		if miseSelectors == nil {
			c.bag.Add(s.Span, "E2066", "file mise requires 'tools = { ... }'", "")
			return invalidVal()
		}
		toolsAny := make(map[string]any, len(miseSelectors))
		for k, v := range miseSelectors {
			toolsAny[k] = v
		}
		miseVal := map[string]any{"settings": miseSettings, "tools": toolsAny}
		if len(miseEnv) > 0 {
			miseVal["env"] = miseEnv
		}
		value = miseVal
		if sc.active {
			c.miseFiles = append(c.miseFiles, miseFileCheck{target: target, selectors: miseSelectors, span: s.Span})
		}
	case "inject":
		if injectStart == "" || injectEnd == "" || !hasValue {
			c.bag.Add(s.Span, "E2066", "file inject requires 'start', 'end', and 'content'", "")
			return invalidVal()
		}
		value = map[string]any{"content": injectContent, "start": injectStart, "end": injectEnd}
	default:
		if !hasValue {
			if ifExists == ir.IfExistsMerge && (len(deleteKeys) > 0 || len(mergeDefaults) > 0) {
				value = map[string]any{}
				valueKind = ValMap
				hasValue = true
			} else {
				c.bag.Add(s.Span, "E2066", fmt.Sprintf("file %s requires content or value", s.Format), "")
				return invalidVal()
			}
		}
	}

	if len(deleteKeys) > 0 && ifExists != ir.IfExistsMerge {
		c.bag.Add(deleteKeysSpan, "E2063", "'delete_keys' requires 'if_exists = merge'", "")
	}
	if len(mergeDefaults) > 0 && ifExists != ir.IfExistsMerge {
		c.bag.Add(defaultsSpan, "E2063", "'defaults' requires 'if_exists = merge'", "")
	}
	if ifExists == ir.IfExistsMerge && (s.Format == "json" || s.Format == "toml") && valueKind != ValMap {
		c.bag.Add(valueSpan, "E2063", fmt.Sprintf("file %s with 'if_exists = merge' requires a map value, got %s", s.Format, valueKind), "")
	}

	hasSecrets := secrets.ContainsAny(value) || secrets.ContainsAny(mergeDefaults)
	if hasSecrets {
		if mode == nil {
			m := 0o600
			mode = &m
		} else if *mode&0o077 != 0 {
			c.bag.Add(s.Span, "E2068", fmt.Sprintf("file containing secrets must not be group- or world-readable (got 0o%o)", *mode), "set mode = 0o600")
		}
	}

	res := ir.Resource{
		Kind:            ir.KindGeneratedFile,
		Target:          target,
		Format:          format,
		Value:           value,
		IfExists:        ifExists,
		Mode:            mode,
		MiseSelectors:   miseSelectors,
		RenderedContent: renderedContent,
		HasSecrets:      hasSecrets,
		DeleteKeys:      deleteKeys,
		MergeDefaults:   mergeDefaults,
		DependsOn:       dependsOn,
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalShell(s *ast.ShellStmt, sc *evalScope) Value {
	var (
		targetPath string
		shellFmt   ir.Shell
	)
	switch s.Target {
	case "zshenv":
		targetPath, shellFmt = "~/.zshenv", ir.ShellZsh
	case "zprofile":
		targetPath, shellFmt = "~/.zprofile", ir.ShellZsh
	case "zshrc":
		targetPath, shellFmt = "~/.zshrc", ir.ShellZsh
	case "bashrc":
		targetPath, shellFmt = "~/.bashrc", ir.ShellBash
	case "bash_profile":
		targetPath, shellFmt = "~/.bash_profile", ir.ShellBash
	case "profile":
		targetPath, shellFmt = "~/.profile", ir.ShellSh
	default:
		c.bag.Add(s.Span, "E2070", fmt.Sprintf("unknown shell target %q", s.Target), "valid targets: zshenv, zprofile, zshrc, bashrc, bash_profile, profile")
		return invalidVal()
	}

	ifExists := ir.IfExistsOverwrite
	defaultMode := 0o644
	mode := &defaultMode
	var dependsOn []string

	for _, f := range s.Fields {
		switch f.Key {
		case "if_exists":
			pol, ok := c.evalEnum(f.Value, sc, []string{"overwrite", "update", "ignore"})
			if ok {
				ifExists = ir.IfExistsPolicy(pol)
			}
		case "mode":
			if m, ok := c.evalOctalMode(f.Value, sc); ok {
				mode = &m
			}
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2071", fmt.Sprintf("unknown option %q in shell %s", f.Key, s.Target), "valid options: if_exists, mode, depends_on")
		}
	}

	stmts := c.evalShellItems(s.Body, shellFmt, sc)
	rendered, err := ir.RenderShell(stmts, shellFmt)
	if err != nil {
		c.bag.Add(s.Span, "E2072", err.Error(), "")
		return invalidVal()
	}

	res := ir.Resource{
		Kind:      ir.KindGeneratedFile,
		Target:    ir.ExpandPath(targetPath, c.ctx, false),
		Format:    ir.StructuredFormat(shellFmt),
		Value:     rendered,
		IfExists:  ifExists,
		Mode:      mode,
		DependsOn: dependsOn,
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalShellItems(items []ast.ShellItem, target ir.Shell, sc *evalScope) []ir.ShellStatement {
	out := make([]ir.ShellStatement, 0, len(items))
	for _, item := range items {
		switch item.Kind {
		case "export", "assign":
			if !ir.ValidateShellVar(item.Name) {
				c.bag.Add(item.Span, "E2073", fmt.Sprintf("invalid shell variable name %q", item.Name), "use [A-Za-z_][A-Za-z0-9_]*")
				continue
			}
			sv, ok := c.evalShellValue(item.Expr, sc)
			if !ok {
				continue
			}
			kind := ir.ShellStmtExport
			if item.Kind == "assign" {
				kind = ir.ShellStmtAssign
			}
			out = append(out, ir.ShellStatement{Kind: kind, Name: item.Name, Value: &sv})

		case "unset":
			names, ok := c.evalStringList(item.Expr, sc, "unset")
			if !ok {
				continue
			}
			if len(names) == 0 {
				c.bag.Add(item.Span, "E2073", "unset requires at least one variable name", "")
				continue
			}
			for _, n := range names {
				if !ir.ValidateShellVar(n) {
					c.bag.Add(item.Span, "E2073", fmt.Sprintf("invalid shell variable name %q", n), "")
				}
			}
			out = append(out, ir.ShellStatement{Kind: ir.ShellStmtUnset, Names: names})

		case "prepend_path", "keep_path_first":
			if item.Kind == "keep_path_first" && target == ir.ShellSh {
				c.bag.Add(item.Span, "E2074", "'keep_path_first' requires Bash or Zsh (not POSIX sh profile)", "")
				continue
			}
			vals, ok := c.evalShellValueList(item.Expr, sc)
			if !ok {
				continue
			}
			kind := ir.ShellStmtPrependPath
			if item.Kind == "keep_path_first" {
				kind = ir.ShellStmtKeepPathFirst
			}
			out = append(out, ir.ShellStatement{Kind: kind, Values: vals})

		case "alias":
			if !ir.ValidateShellAlias(item.Name) {
				c.bag.Add(item.Span, "E2073", fmt.Sprintf("invalid shell alias %q", item.Name), "")
				continue
			}
			cmdStr, ok := c.evalString(item.Expr, sc, "alias command")
			if !ok {
				continue
			}
			out = append(out, ir.ShellStatement{Kind: ir.ShellStmtAlias, Name: item.Name, CommandStr: cmdStr})

		case "eval":
			cmdName, ok := c.evalString(item.Expr, sc, "eval command")
			if !ok {
				continue
			}
			if cmdName == "" || strings.ContainsAny(cmdName, "\x00\n") {
				c.bag.Add(item.Expr.GetSpan(), "E2073", "invalid shell command in eval", "")
				continue
			}
			var args []ir.ShellValue
			if item.Args != nil {
				args, ok = c.evalShellValueList(item.Args, sc)
				if !ok {
					continue
				}
			}
			stderrMode := ""
			for _, f := range item.Fields {
				if f.Key == "stderr" {
					if v, ok := c.evalEnum(f.Value, sc, []string{"inherit", "ignore"}); ok {
						stderrMode = v
					}
				} else {
					c.bag.Add(f.KeySpan, "E2073", fmt.Sprintf("unknown eval option %q", f.Key), "valid option: stderr = inherit | ignore")
				}
			}
			out = append(out, ir.ShellStatement{
				Kind:    ir.ShellStmtEval,
				Command: &ir.ShellCommand{Command: cmdName, Args: args, Stderr: stderrMode},
			})

		case "source":
			pVal, ok := c.evalShellValue(item.Expr, sc)
			if !ok {
				continue
			}
			ifExists := false
			for _, f := range item.Fields {
				if f.Key == "if_exists" {
					if b, ok := c.evalBool(f.Value, sc, "if_exists"); ok {
						ifExists = b
					}
				} else {
					c.bag.Add(f.KeySpan, "E2073", fmt.Sprintf("unknown source option %q", f.Key), "valid option: if_exists = true | false")
				}
			}
			out = append(out, ir.ShellStatement{Kind: ir.ShellStmtSource, Path: &pVal, IfExists: ifExists})

		case "setopt":
			if target != ir.ShellZsh {
				c.bag.Add(item.Span, "E2074", fmt.Sprintf("'setopt' is only valid in Zsh configuration (not %s)", target), "")
				continue
			}
			opts, ok := c.evalStringList(item.Expr, sc, "setopt")
			if !ok {
				continue
			}
			if len(opts) == 0 {
				c.bag.Add(item.Span, "E2073", "setopt requires at least one option", "")
				continue
			}
			for _, opt := range opts {
				if !ir.ValidateZshSetopt(opt) {
					c.bag.Add(item.Span, "E2073", fmt.Sprintf("invalid Zsh setopt option %q", opt), "use uppercase letters and underscores, e.g. HIST_IGNORE_DUPS")
				}
			}
			out = append(out, ir.ShellStatement{Kind: ir.ShellStmtZshSetopt, Options: opts})

		case "raw":
			code, ok := c.evalString(item.Expr, sc, "raw")
			if !ok {
				continue
			}
			out = append(out, ir.ShellStatement{Kind: ir.ShellStmtRaw, Code: code})

		case "if":
			cond, ok := c.evalShellCond(item.Cond, sc)
			if !ok {
				continue
			}
			body := c.evalShellItems(item.Body, target, sc)
			if len(body) == 0 {
				c.bag.Add(item.Span, "E2073", "shell 'if' block requires at least one statement", "")
				continue
			}
			out = append(out, ir.ShellStatement{Kind: ir.ShellStmtIf, Condition: &cond, Statements: body})
		}
	}
	return out
}

func (c *compiler) evalShellValue(expr ast.Expr, sc *evalScope) (ir.ShellValue, bool) {
	v := c.evalExpr(expr, sc)
	switch v.Kind {
	case ValString:
		return ir.ShellValue{Kind: ir.ShellValLiteral, Literal: v.Str}, true
	case ValShellExpr:
		return *v.ShellVal, true
	case ValInvalid:
		return ir.ShellValue{}, false
	default:
		c.bag.Add(expr.GetSpan(), "E2075", fmt.Sprintf("expected string or shell expression (sh.home/sh.var/sh.capture), got %s", v.Kind), "")
		return ir.ShellValue{}, false
	}
}

func (c *compiler) evalShellValueList(expr ast.Expr, sc *evalScope) ([]ir.ShellValue, bool) {
	v := c.evalExpr(expr, sc)
	if v.Kind == ValInvalid {
		return nil, false
	}
	if v.Kind != ValList {
		c.bag.Add(expr.GetSpan(), "E2075", fmt.Sprintf("expected list of shell values, got %s", v.Kind), "")
		return nil, false
	}
	out := make([]ir.ShellValue, 0, len(v.List))
	for _, item := range v.List {
		switch item.Kind {
		case ValString:
			out = append(out, ir.ShellValue{Kind: ir.ShellValLiteral, Literal: item.Str})
		case ValShellExpr:
			out = append(out, *item.ShellVal)
		case ValInvalid:
			continue
		default:
			c.bag.Add(expr.GetSpan(), "E2075", fmt.Sprintf("expected string or shell expression in list, got %s", item.Kind), "")
		}
	}
	return out, true
}

func (c *compiler) evalShellCond(expr ast.Expr, sc *evalScope) (ir.ShellCondition, bool) {
	switch e := expr.(type) {
	case *ast.UnaryExpr:
		if e.Op == "!" || e.Op == "not" {
			inner, ok := c.evalShellCond(e.Expr, sc)
			if !ok {
				return ir.ShellCondition{}, false
			}
			return ir.ShellCondition{Kind: ir.ShellCondNot, Condition: &inner}, true
		}
	case *ast.BinaryExpr:
		if e.Op == "&&" || e.Op == "and" || e.Op == "||" || e.Op == "or" {
			l, lok := c.evalShellCond(e.Left, sc)
			r, rok := c.evalShellCond(e.Right, sc)
			if !lok || !rok {
				return ir.ShellCondition{}, false
			}
			kind := ir.ShellCondAnd
			if e.Op == "||" || e.Op == "or" {
				kind = ir.ShellCondOr
			}
			return ir.ShellCondition{Kind: kind, Conditions: []ir.ShellCondition{l, r}}, true
		}
	case *ast.CallExpr:
		if id, ok := e.Callee.(*ast.IdentExpr); ok {
			switch id.Name {
			case "command_exists":
				if len(e.Args) != 1 || len(e.Named) > 0 {
					c.bag.Add(e.Span, "E2076", "command_exists() takes exactly 1 string argument", "")
					return ir.ShellCondition{}, false
				}
				cmd, ok := c.evalString(e.Args[0], sc, "command")
				if !ok || cmd == "" || strings.ContainsAny(cmd, "\x00\n") {
					c.bag.Add(e.Args[0].GetSpan(), "E2076", "invalid command name in command_exists()", "")
					return ir.ShellCondition{}, false
				}
				return ir.ShellCondition{Kind: ir.ShellCondCommandExists, Command: cmd}, true
			case "executable", "file", "directory":
				if len(e.Args) != 1 || len(e.Named) > 0 {
					c.bag.Add(e.Span, "E2076", fmt.Sprintf("%s() takes exactly 1 path argument", id.Name), "")
					return ir.ShellCondition{}, false
				}
				sv, ok := c.evalShellValue(e.Args[0], sc)
				if !ok {
					return ir.ShellCondition{}, false
				}
				return ir.ShellCondition{Kind: ir.ShellConditionKind(id.Name), Path: &sv}, true
			case "empty", "non_empty":
				if len(e.Args) != 1 || len(e.Named) > 0 {
					c.bag.Add(e.Span, "E2076", fmt.Sprintf("%s() takes exactly 1 value argument", id.Name), "")
					return ir.ShellCondition{}, false
				}
				sv, ok := c.evalShellValue(e.Args[0], sc)
				if !ok {
					return ir.ShellCondition{}, false
				}
				kind := ir.ShellCondEmpty
				if id.Name == "non_empty" {
					kind = ir.ShellCondNonEmpty
				}
				return ir.ShellCondition{Kind: kind, Value: &sv}, true
			}
		}
	}
	c.bag.Add(expr.GetSpan(), "E2076", "invalid shell condition", "use command_exists(...), executable(...), file(...), directory(...), empty(...), non_empty(...), and boolean operators &&, ||, !")
	return ir.ShellCondition{}, false
}

func (c *compiler) evalSymlink(s *ast.SymlinkStmt, sc *evalScope) Value {
	src, sok := c.evalString(s.Source, sc, "source")
	dst, dok := c.evalString(s.Target, sc, "target")
	if !sok || !dok {
		return invalidVal()
	}
	var dependsOn []string
	for _, f := range s.Fields {
		if f.Key == "depends_on" {
			dependsOn = c.evalDependsOn(f.Value, sc)
		} else {
			c.bag.Add(f.KeySpan, "E2080", fmt.Sprintf("unknown field %q in symlink", f.Key), "valid field: depends_on")
		}
	}
	res := ir.Resource{
		Kind:      ir.KindSymlink,
		Source:    ir.ExpandPath(src, c.ctx, true),
		Target:    ir.ExpandPath(dst, c.ctx, false),
		DependsOn: dependsOn,
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalResourceBlock(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	switch s.Kind {
	case "launch_agent":
		return c.evalLaunchAgent(s, sc)
	case "systemd_service":
		return c.evalSystemdService(s, sc)
	case "custom_tool":
		return c.evalCustomTool(s, sc)
	case "provision":
		return c.evalProvision(s, sc)
	case "download":
		return c.evalDownload(s, sc)
	case "git_repo":
		return c.evalGitRepo(s, sc)
	case "llama_swap":
		return c.evalLlamaSwap(s, sc)
	case "mcp_server":
		return c.evalMCPServer(s, sc)
	case "agent_tools":
		return c.evalAgentTools(s, sc)
	case "ssh_config":
		return c.evalSSHConfig(s, sc)
	case "git_config":
		return c.evalGitConfig(s, sc)
	case "netbird":
		return c.evalNetBird(s, sc)
	case "tailscale":
		return c.evalTailscale(s, sc)
	case "lima":
		return c.evalLima(s, sc)
	case "firecracker":
		return c.evalFirecracker(s, sc)
	case "microsandbox":
		return c.evalMicrosandbox(s, sc)
	case "microvm":
		return c.evalMicrovm(s, sc)
	case "android_emulator":
		return c.evalAndroidEmulator(s, sc)
	case "ios_simulator":
		return c.evalIOSSimulator(s, sc)
	case "npm_health":
		return c.evalNPMHealth(s, sc)
	default:
		c.bag.Add(s.Span, "E2081", fmt.Sprintf("unknown resource kind %q", s.Kind), "")
		return invalidVal()
	}
}

func (c *compiler) evalLaunchAgent(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	c.requirePlatform(ir.PlatformDarwin, "launch_agent", s.Span, sc)
	label, ok := c.evalString(s.Name, sc, "label")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidLaunchLabel(label) {
		c.bag.Add(s.Name.GetSpan(), "E2082", fmt.Sprintf("invalid launch_agent label %q", label), "use letters, digits, '.', and '-'")
	}
	res := ir.Resource{Kind: ir.KindLaunchAgent, Label: label}
	for _, blk := range s.Blocks {
		c.bag.Add(blk.Span, "E2082", fmt.Sprintf("unexpected nested block %q in launch_agent", blk.Name), "")
	}
	for _, f := range s.Fields {
		switch f.Key {
		case "program":
			if v, ok := c.evalString(f.Value, sc, "program"); ok {
				res.Program = ir.ExpandPath(v, c.ctx, true)
			}
		case "args":
			if v, ok := c.evalStringList(f.Value, sc, "args"); ok {
				res.Args = v
			}
		case "env", "environment":
			if v, ok := c.evalStringMap(f.Value, sc, f.Key); ok {
				res.Environment = v
			}
		case "run_at_load":
			if b, ok := c.evalBool(f.Value, sc, "run_at_load"); ok {
				res.RunAtLoad = &b
			}
		case "keep_alive":
			if b, ok := c.evalBool(f.Value, sc, "keep_alive"); ok {
				res.KeepAlive = &b
			}
		case "stdout", "stdout_path":
			if v, ok := c.evalString(f.Value, sc, f.Key); ok {
				res.StdoutPath = ir.ExpandPath(v, c.ctx, false)
			}
		case "stderr", "stderr_path":
			if v, ok := c.evalString(f.Value, sc, f.Key); ok {
				res.StderrPath = ir.ExpandPath(v, c.ctx, false)
			}
		case "depends_on":
			res.DependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2082", fmt.Sprintf("unknown field %q in launch_agent", f.Key), "")
		}
	}
	if res.Program == "" {
		c.bag.Add(s.Span, "E2082", "launch_agent requires 'program'", "")
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalSystemdService(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	c.requirePlatform(ir.PlatformLinux, "systemd_service", s.Span, sc)
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidSystemdName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2083", fmt.Sprintf("invalid systemd service name %q", name), "")
	}
	if !strings.HasSuffix(name, ".service") {
		name += ".service"
	}
	res := ir.Resource{Kind: ir.KindSystemdService, Name: name, Scope: ir.SystemdUser}
	for _, blk := range s.Blocks {
		c.bag.Add(blk.Span, "E2083", fmt.Sprintf("unexpected nested block %q in systemd_service", blk.Name), "")
	}
	for _, f := range s.Fields {
		switch f.Key {
		case "scope":
			if v, ok := c.evalEnum(f.Value, sc, []string{"user", "system"}); ok {
				res.Scope = ir.SystemdScope(v)
			}
		case "description":
			if v, ok := c.evalString(f.Value, sc, "description"); ok {
				res.Description = v
			}
		case "program":
			if v, ok := c.evalString(f.Value, sc, "program"); ok {
				res.Program = ir.ExpandPath(v, c.ctx, true)
			}
		case "args":
			if v, ok := c.evalStringList(f.Value, sc, "args"); ok {
				res.Args = v
			}
		case "env", "environment":
			if v, ok := c.evalStringMap(f.Value, sc, f.Key); ok {
				res.Environment = v
			}
		case "restart":
			if v, ok := c.evalEnum(f.Value, sc, []string{"no", "on_failure", "on-failure", "always"}); ok {
				if v == "on_failure" {
					v = "on-failure"
				}
				res.Restart = v
			}
		case "wanted_by":
			if v, ok := c.evalString(f.Value, sc, "wanted_by"); ok {
				res.WantedBy = v
			}
		case "depends_on":
			res.DependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2083", fmt.Sprintf("unknown field %q in systemd_service", f.Key), "")
		}
	}
	if res.Program == "" {
		c.bag.Add(s.Span, "E2083", "systemd_service requires 'program'", "")
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalCustomTool(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidCustomToolName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2084", fmt.Sprintf("invalid custom_tool name %q", name), "")
	}
	res := ir.Resource{Kind: ir.KindCustomTool, Name: name}
	for _, f := range s.Fields {
		switch f.Key {
		case "source":
			if v, ok := c.evalString(f.Value, sc, "source"); ok {
				res.Source = ir.ExpandPath(v, c.ctx, true)
			}
		case "target":
			if v, ok := c.evalString(f.Value, sc, "target"); ok {
				res.Target = ir.ExpandPath(v, c.ctx, false)
			}
		case "depends_on":
			res.DependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2084", fmt.Sprintf("unknown field %q in custom_tool", f.Key), "")
		}
	}
	for _, blk := range s.Blocks {
		if blk.Name == "build" {
			spec := c.evalCommandSpec(blk.Fields, blk.Span, sc, true)
			res.Build = &spec
		} else {
			c.bag.Add(blk.Span, "E2084", fmt.Sprintf("unknown nested block %q in custom_tool", blk.Name), "expected 'build { ... }'")
		}
	}
	if res.Source == "" || res.Target == "" || res.Build == nil {
		c.bag.Add(s.Span, "E2084", "custom_tool requires 'source', 'target', and 'build { ... }'", "")
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalProvision(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2085", fmt.Sprintf("invalid provision name %q", name), "")
	}

	var dependsOn []string
	var op ir.ProvisionOperation

	switch s.SubKind {
	case "brew_tap":
		c.requirePlatform(ir.PlatformDarwin, "provision brew_tap", s.Span, sc)
		op = ir.ProvisionOperation{Type: "brew-tap"}
		for _, f := range s.Fields {
			switch f.Key {
			case "tap":
				if v, ok := c.evalString(f.Value, sc, "tap"); ok {
					if !ir.ValidBrewTap(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", fmt.Sprintf("invalid brew tap %q (expected owner/repo)", v), "")
					}
					op.Tap = v
				}
			case "url":
				if v, ok := c.evalString(f.Value, sc, "url"); ok {
					if !ir.ValidHTTPSURL(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", "brew_tap url must be a credential-free HTTPS URL", "")
					}
					op.URL = v
				}
			case "trust":
				if b, ok := c.evalBool(f.Value, sc, "trust"); ok {
					op.Trust = &b
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision brew_tap", f.Key), "")
			}
		}
		if op.Tap == "" {
			c.bag.Add(s.Span, "E2085", "provision brew_tap requires 'tap'", "")
		}

	case "apt_repository":
		c.requirePlatform(ir.PlatformLinux, "provision apt_repository", s.Span, sc)
		op = ir.ProvisionOperation{Type: "apt-repository", Name: name}
		for _, f := range s.Fields {
			switch f.Key {
			case "name":
				if v, ok := c.evalString(f.Value, sc, "name"); ok {
					if !ir.ValidProvisionName(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", fmt.Sprintf("invalid apt repository name %q", v), "")
					}
					op.Name = v
				}
			case "uri":
				if v, ok := c.evalString(f.Value, sc, "uri"); ok {
					if !ir.ValidHTTPSURL(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", "apt_repository uri must be a credential-free HTTPS URL", "")
					}
					op.URI = v
				}
			case "suite":
				if v, ok := c.evalString(f.Value, sc, "suite"); ok {
					if !ir.ValidRepoToken(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", fmt.Sprintf("invalid suite %q", v), "")
					}
					op.Suite = v
				}
			case "components":
				if list, ok := c.evalStringList(f.Value, sc, "components"); ok {
					if len(list) == 0 {
						c.bag.Add(f.Value.GetSpan(), "E2085", "apt_repository components cannot be empty", "")
					}
					for _, comp := range list {
						if !ir.ValidRepoToken(comp) {
							c.bag.Add(f.Value.GetSpan(), "E2085", fmt.Sprintf("invalid component %q", comp), "")
						}
					}
					op.Components = list
				}
			case "architecture":
				if v, ok := c.evalString(f.Value, sc, "architecture"); ok {
					if !ir.ValidRepoToken(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", fmt.Sprintf("invalid architecture %q", v), "")
					}
					op.Architecture = v
				}
			case "key_url":
				if v, ok := c.evalString(f.Value, sc, "key_url"); ok {
					if !ir.ValidHTTPSURL(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", "apt_repository key_url must be a credential-free HTTPS URL", "")
					}
					op.KeyURL = v
				}
			case "key_sha256":
				if v, ok := c.evalString(f.Value, sc, "key_sha256"); ok {
					if !ir.ValidSHA256(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", "key_sha256 must be a 64-character hex SHA-256 digest", "")
					}
					op.KeySHA256 = v
				}
			case "conflicts":
				if list, ok := c.evalStringList(f.Value, sc, "conflicts"); ok {
					op.Conflicts = list
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision apt_repository", f.Key), "")
			}
		}
		if op.URI == "" || op.Suite == "" || len(op.Components) == 0 || op.Architecture == "" || op.KeyURL == "" || op.KeySHA256 == "" {
			c.bag.Add(s.Span, "E2085", "provision apt_repository requires uri, suite, components, architecture, key_url, and key_sha256", "")
		}

	case "copy_file":
		op = ir.ProvisionOperation{Type: "copy-file"}
		for _, f := range s.Fields {
			switch f.Key {
			case "source":
				if v, ok := c.evalString(f.Value, sc, "source"); ok {
					op.Source = ir.ExpandPath(v, c.ctx, true)
				}
			case "target":
				if v, ok := c.evalString(f.Value, sc, "target"); ok {
					op.Target = ir.ExpandPath(v, c.ctx, false)
				}
			case "mode":
				if m, ok := c.evalOctalMode(f.Value, sc); ok {
					op.Mode = &m
				}
			case "seed":
				if b, ok := c.evalBool(f.Value, sc, "seed"); ok {
					op.Seed = &b
				}
			case "migrate_symlink":
				if b, ok := c.evalBool(f.Value, sc, "migrate_symlink"); ok {
					op.MigrateSymlink = &b
				}
			case "privileged":
				if b, ok := c.evalBool(f.Value, sc, "privileged"); ok {
					op.Privileged = &b
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision copy_file", f.Key), "")
			}
		}
		if op.Source == "" || op.Target == "" {
			c.bag.Add(s.Span, "E2085", "provision copy_file requires 'source' and 'target'", "")
		} else if sc.active {
			if raw, err := c.opts.ReadFile(op.Source); err == nil {
				op.Content = base64.StdEncoding.EncodeToString(raw)
			}
		}

	case "macos_default":
		c.requirePlatform(ir.PlatformDarwin, "provision macos_default", s.Span, sc)
		op = ir.ProvisionOperation{Type: "macos-default"}
		hasVal := false
		for _, f := range s.Fields {
			switch f.Key {
			case "domain":
				if v, ok := c.evalString(f.Value, sc, "domain"); ok {
					op.Domain = v
				}
			case "key":
				if v, ok := c.evalString(f.Value, sc, "key"); ok {
					op.Key = v
				}
			case "value":
				v := c.evalExpr(f.Value, sc)
				switch v.Kind {
				case ValString:
					op.Value = v.Str
					hasVal = true
				case ValInt:
					op.Value = v.Int
					hasVal = true
				case ValBool:
					op.Value = v.Bool
					hasVal = true
				case ValInvalid:
				default:
					c.bag.Add(f.Value.GetSpan(), "E2085", fmt.Sprintf("macos_default value must be string, int, or bool; got %s", v.Kind), "")
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision macos_default", f.Key), "")
			}
		}
		if op.Domain == "" || op.Key == "" || !hasVal {
			c.bag.Add(s.Span, "E2085", "provision macos_default requires 'domain', 'key', and 'value'", "")
		}

	case "macos_installer":
		c.requirePlatform(ir.PlatformDarwin, "provision macos_installer", s.Span, sc)
		op = ir.ProvisionOperation{Type: "macos-installer"}
		for _, f := range s.Fields {
			switch f.Key {
			case "url":
				if v, ok := c.evalString(f.Value, sc, "url"); ok {
					if !ir.ValidHTTPSURL(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", "macos_installer url must be a credential-free HTTPS URL", "")
					}
					op.URL = v
				}
			case "team_id":
				if v, ok := c.evalString(f.Value, sc, "team_id"); ok {
					if !ir.ValidTeamID(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", "macos_installer team_id must be 10 uppercase alphanumeric characters", "")
					}
					op.TeamID = v
				}
			case "installed_path":
				if v, ok := c.evalString(f.Value, sc, "installed_path"); ok {
					op.InstalledPath = ir.ExpandPath(v, c.ctx, false)
				}
			case "version":
				if v, ok := c.evalString(f.Value, sc, "version"); ok {
					op.Version = v
				}
			case "sha256":
				if v, ok := c.evalString(f.Value, sc, "sha256"); ok {
					if !ir.ValidSHA256(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", "sha256 must be a 64-character hex digest", "")
					}
					op.SHA256 = v
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision macos_installer", f.Key), "")
			}
		}
		if op.URL == "" || op.TeamID == "" || op.InstalledPath == "" {
			c.bag.Add(s.Span, "E2085", "provision macos_installer requires 'url', 'team_id', and 'installed_path'", "")
		}

	case "linger":
		c.requirePlatform(ir.PlatformLinux, "provision linger", s.Span, sc)
		op = ir.ProvisionOperation{Type: "linger"}
		for _, f := range s.Fields {
			switch f.Key {
			case "user":
				if v, ok := c.evalString(f.Value, sc, "user"); ok {
					if !ir.ValidProvisionName(v) {
						c.bag.Add(f.Value.GetSpan(), "E2085", fmt.Sprintf("invalid user %q", v), "")
					}
					op.User = v
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision linger", f.Key), "")
			}
		}
		if op.User == "" {
			c.bag.Add(s.Span, "E2085", "provision linger requires 'user'", "")
		}

	case "group_member":
		c.requirePlatform(ir.PlatformLinux, "provision group_member", s.Span, sc)
		op = ir.ProvisionOperation{Type: "group-member"}
		for _, f := range s.Fields {
			switch f.Key {
			case "user":
				if v, ok := c.evalString(f.Value, sc, "user"); ok {
					op.User = v
				}
			case "group":
				if v, ok := c.evalString(f.Value, sc, "group"); ok {
					op.Group = v
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision group_member", f.Key), "")
			}
		}
		if op.User == "" || op.Group == "" {
			c.bag.Add(s.Span, "E2085", "provision group_member requires 'user' and 'group'", "")
		}

	case "service":
		op = ir.ProvisionOperation{Type: "service"}
		for _, f := range s.Fields {
			switch f.Key {
			case "manager":
				if v, ok := c.evalEnum(f.Value, sc, []string{"systemd", "launchd"}); ok {
					op.Manager = v
				}
			case "scope":
				if v, ok := c.evalEnum(f.Value, sc, []string{"user", "system"}); ok {
					op.Scope = v
				}
			case "name":
				if v, ok := c.evalString(f.Value, sc, "name"); ok {
					op.Name = v
				}
			case "plist":
				if v, ok := c.evalString(f.Value, sc, "plist"); ok {
					op.Plist = ir.ExpandPath(v, c.ctx, false)
				}
			case "optional_session":
				if b, ok := c.evalBool(f.Value, sc, "optional_session"); ok {
					op.OptionalSession = &b
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision service", f.Key), "")
			}
		}
		if op.Manager == "launchd" {
			c.requirePlatform(ir.PlatformDarwin, "provision service (launchd)", s.Span, sc)
			if op.Plist == "" {
				c.bag.Add(s.Span, "E2085", "launchd service provision requires 'plist'", "")
			}
		}
		if op.Manager == "" || op.Scope == "" || op.Name == "" {
			c.bag.Add(s.Span, "E2085", "provision service requires 'manager', 'scope', and 'name'", "")
		}

	case "check":
		op = ir.ProvisionOperation{Type: "check"}
		for _, f := range s.Fields {
			switch f.Key {
			case "requires_file":
				if v, ok := c.evalString(f.Value, sc, "requires_file"); ok {
					op.RequiresFile = ir.ExpandPath(v, c.ctx, false)
				}
			case "restart_on_change":
				if b, ok := c.evalBool(f.Value, sc, "restart_on_change"); ok {
					op.RestartOnChange = &b
				}
			case "depends_on":
				dependsOn = c.evalDependsOn(f.Value, sc)
			default:
				c.bag.Add(f.KeySpan, "E2085", fmt.Sprintf("unknown field %q in provision check", f.Key), "")
			}
		}
		for _, blk := range s.Blocks {
			switch blk.Name {
			case "check":
				spec := c.evalCommandSpec(blk.Fields, blk.Span, sc, false)
				op.Check = &spec
			case "repair":
				spec := c.evalCommandSpec(blk.Fields, blk.Span, sc, false)
				op.Repair = append(op.Repair, spec)
			default:
				c.bag.Add(blk.Span, "E2085", fmt.Sprintf("unknown block %q in provision check", blk.Name), "expected 'check { ... }' and one or more 'repair { ... }' blocks")
			}
		}
		if op.Check == nil || len(op.Repair) == 0 {
			c.bag.Add(s.Span, "E2085", "provision check requires a 'check { ... }' block and at least one 'repair { ... }' block", "")
		}

	default:
		c.bag.Add(s.Span, "E2085", fmt.Sprintf("unknown provision operation %q", s.SubKind), "valid operations: brew_tap, apt_repository, copy_file, macos_default, macos_installer, linger, group_member, service, check")
		return invalidVal()
	}

	res := ir.Resource{
		Kind:      ir.KindProvision,
		Name:      name,
		Operation: &op,
		DependsOn: dependsOn,
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalTask(s *ast.TaskStmt, sc *evalScope) {
	name, ok := c.evalString(s.Name, sc, "task name")
	if !ok {
		return
	}
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, "\x00\r\n") {
		c.bag.Add(s.Name.GetSpan(), "E2090", fmt.Sprintf("invalid task name %q", name), "")
		return
	}
	if s.Expr != nil {
		v := c.evalExpr(s.Expr, sc)
		if v.Kind == ValTask && v.Task != nil {
			def := *v.Task
			if def.Cwd != "" && !filepath.IsAbs(def.Cwd) {
				def.Cwd = ir.ExpandPath(def.Cwd, c.ctx, true)
			}
			c.addTask(name, def, s.Override, s.Span, sc)
		} else if v.Kind != ValInvalid {
			c.bag.Add(s.Expr.GetSpan(), "E2090", fmt.Sprintf("task assignment expects a task builder expression (e.g. docker.run(...)), got %s", v.Kind), "")
		}
		return
	}
	var desc string
	var cmdFields []ast.Field
	for _, f := range s.Fields {
		if f.Key == "description" {
			if v, ok := c.evalString(f.Value, sc, "description"); ok {
				desc = v
			}
			continue
		}
		cmdFields = append(cmdFields, f)
	}
	spec := c.evalCommandSpec(cmdFields, s.Span, sc, false)
	def := ir.TaskDefinition{
		Command:     spec.Command,
		Args:        spec.Args,
		Cwd:         spec.Cwd,
		Environment: spec.Environment,
		Description: desc,
	}
	c.addTask(name, def, s.Override, s.Span, sc)
}

func (c *compiler) evalAlias(s *ast.AliasStmt, sc *evalScope) {
	target, ok := c.evalString(s.Target, sc, "alias target")
	if !ok {
		return
	}
	if !sc.active {
		return
	}
	c.aliases[s.Name] = target
	c.aliasSpan[s.Name] = s.Span
}

func (c *compiler) evalAfterApply(s *ast.AfterApplyStmt, sc *evalScope) {
	var desc string
	var cmdFields []ast.Field
	for _, f := range s.Fields {
		if f.Key == "description" {
			if v, ok := c.evalString(f.Value, sc, "description"); ok {
				desc = v
			}
			continue
		}
		cmdFields = append(cmdFields, f)
	}
	spec := c.evalCommandSpec(cmdFields, s.Span, sc, false)
	if !sc.active {
		return
	}
	c.afterApply = append(c.afterApply, ir.TaskDefinition{
		Command:     spec.Command,
		Args:        spec.Args,
		Cwd:         spec.Cwd,
		Environment: spec.Environment,
		Description: desc,
	})
}

// --- Typed field extraction helpers ---

func (c *compiler) evalCommandSpec(fields []ast.Field, span diag.Span, sc *evalScope, allowPlaceholders bool) ir.CommandSpec {
	var spec ir.CommandSpec
	for _, f := range fields {
		switch f.Key {
		case "command":
			if v, ok := c.evalString(f.Value, sc, "command"); ok {
				if strings.HasPrefix(v, "~/") {
					v = ir.ExpandPath(v, c.ctx, false)
				}
				spec.Command = v
			}
		case "args":
			if v, ok := c.evalStringList(f.Value, sc, "args"); ok {
				spec.Args = v
			}
		case "cwd":
			if v, ok := c.evalString(f.Value, sc, "cwd"); ok {
				if allowPlaceholders && strings.Contains(v, "{") {
					spec.Cwd = v
				} else {
					spec.Cwd = ir.ExpandPath(v, c.ctx, true)
				}
			}
		case "env", "environment":
			if v, ok := c.evalStringMap(f.Value, sc, f.Key); ok {
				spec.Environment = v
			}
		default:
			c.bag.Add(f.KeySpan, "E2091", fmt.Sprintf("unknown command field %q", f.Key), "valid fields: command, args, cwd, env")
		}
	}
	if spec.Command == "" {
		c.bag.Add(span, "E2091", "command block requires 'command'", "")
	}
	return spec
}

func (c *compiler) evalDependsOn(expr ast.Expr, sc *evalScope) []string {
	v := c.evalExpr(expr, sc)
	if v.Kind == ValInvalid {
		return nil
	}
	if v.Kind != ValList {
		c.bag.Add(expr.GetSpan(), "E2092", fmt.Sprintf("depends_on must be a list of resource handles or IDs, got %s", v.Kind), "")
		return nil
	}
	var ids []string
	for _, item := range v.List {
		switch item.Kind {
		case ValResource:
			ids = append(ids, item.ResourceID)
		case ValResourceGroup:
			ids = append(ids, item.ResourceIDs...)
		case ValString:
			if item.Str == "" {
				c.bag.Add(expr.GetSpan(), "E2092", "depends_on ID cannot be empty", "")
				continue
			}
			ids = append(ids, item.Str)
		case ValInvalid:
		default:
			c.bag.Add(expr.GetSpan(), "E2092", fmt.Sprintf("depends_on entries must be resource handles or strings, got %s", item.Kind), "")
		}
	}
	return ids
}

func (c *compiler) evalOctalMode(expr ast.Expr, sc *evalScope) (int, bool) {
	v := c.evalExpr(expr, sc)
	if v.Kind == ValInvalid {
		return 0, false
	}
	if v.Kind != ValOctal {
		c.bag.Add(expr.GetSpan(), "E2093", fmt.Sprintf("mode requires an octal literal (e.g. 0o600 or 0o644), got %s", v.Kind), "prefix Unix file permissions with 0o so decimal numbers are never misread as octal")
		return 0, false
	}
	if v.Int < 0 || v.Int > 0o777 {
		c.bag.Add(expr.GetSpan(), "E2093", fmt.Sprintf("mode 0o%o is out of range (must be between 0o000 and 0o777)", v.Int), "")
		return 0, false
	}
	return int(v.Int), true
}

func (c *compiler) evalString(expr ast.Expr, sc *evalScope, label string) (string, bool) {
	v := c.evalExpr(expr, sc)
	if v.Kind == ValInvalid {
		return "", false
	}
	if v.Kind != ValString {
		c.bag.Add(expr.GetSpan(), "E2094", fmt.Sprintf("%s must be string, got %s", label, v.Kind), "")
		return "", false
	}
	return v.Str, true
}

func (c *compiler) evalInt(expr ast.Expr, sc *evalScope, label string) (int64, bool) {
	v := c.evalExpr(expr, sc)
	if v.Kind == ValInvalid {
		return 0, false
	}
	if v.Kind != ValInt {
		c.bag.Add(expr.GetSpan(), "E2094", fmt.Sprintf("%s must be int, got %s", label, v.Kind), "")
		return 0, false
	}
	return v.Int, true
}

func (c *compiler) evalBool(expr ast.Expr, sc *evalScope, label string) (bool, bool) {
	v := c.evalExpr(expr, sc)
	if v.Kind == ValInvalid {
		return false, false
	}
	if v.Kind != ValBool {
		c.bag.Add(expr.GetSpan(), "E2094", fmt.Sprintf("%s must be bool, got %s", label, v.Kind), "")
		return false, false
	}
	return v.Bool, true
}

func (c *compiler) evalStringList(expr ast.Expr, sc *evalScope, label string) ([]string, bool) {
	v := c.evalExpr(expr, sc)
	if v.Kind == ValInvalid {
		return nil, false
	}
	if v.Kind != ValList {
		c.bag.Add(expr.GetSpan(), "E2094", fmt.Sprintf("%s must be list[string], got %s", label, v.Kind), "")
		return nil, false
	}
	out := make([]string, 0, len(v.List))
	for _, item := range v.List {
		if item.Kind == ValInvalid {
			continue
		}
		if item.Kind != ValString {
			c.bag.Add(expr.GetSpan(), "E2094", fmt.Sprintf("%s elements must be string, got %s", label, item.Kind), "")
			continue
		}
		out = append(out, item.Str)
	}
	return out, true
}

func (c *compiler) evalStringMap(expr ast.Expr, sc *evalScope, label string) (map[string]string, bool) {
	v := c.evalExpr(expr, sc)
	if v.Kind == ValInvalid {
		return nil, false
	}
	if v.Kind != ValMap {
		c.bag.Add(expr.GetSpan(), "E2094", fmt.Sprintf("%s must be map[string, string], got %s", label, v.Kind), "")
		return nil, false
	}
	out := make(map[string]string, len(v.Map))
	for _, k := range v.MapKeys {
		item := v.Map[k]
		if item.Kind == ValInvalid {
			continue
		}
		if item.Kind != ValString {
			c.bag.Add(expr.GetSpan(), "E2094", fmt.Sprintf("%s[%q] must be string, got %s", label, k, item.Kind), "")
			continue
		}
		out[k] = item.Str
	}
	return out, true
}
