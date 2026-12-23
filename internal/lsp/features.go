package lsp

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/dsl/diag"
	"github.com/dovocode/workstation/internal/dsl/parser"
	"github.com/dovocode/workstation/internal/remote"
)

func extractDocumentSymbols(path, text string) []DocumentSymbol {
	file := parser.Parse(path, text, &diag.Bag{})
	if file == nil {
		return []DocumentSymbol{}
	}
	return stmtsToSymbols(file.Stmts)
}

func stmtsToSymbols(stmts []ast.Stmt) []DocumentSymbol {
	out := make([]DocumentSymbol, 0, len(stmts))
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.WorkstationStmt:
			name := "workstation"
			if lit, ok := s.IDExpr.(*ast.StringLit); ok && lit.Value != "" {
				name = "workstation " + lit.Value
			}
			out = append(out, makeSymbol(name, "configuration header", SymbolKindModule, s.Span))
		case *ast.ImportStmt:
			out = append(out, makeSymbol("import "+s.Path, "import", SymbolKindFile, s.Span))
		case *ast.ParamStmt:
			out = append(out, makeSymbol("param "+s.Name, formatTypeRef(s.Type), SymbolKindVariable, s.Span))
		case *ast.UseStmt:
			out = append(out, makeSymbol("use "+s.Path, "module", SymbolKindModule, s.Span))
		case *ast.ExtensionStmt:
			out = append(out, makeSymbol("extension "+exprSummary(s.Name), "extension", SymbolKindModule, s.Span))
		case *ast.ExtResourceStmt:
			out = append(out, makeSymbol("ext "+s.Extension+"."+s.Type+" "+exprSummary(s.Name), "extension resource", SymbolKindClass, s.Span))
		case *ast.LetStmt:
			detail := "let"
			if s.Type != nil {
				detail = "let: " + formatTypeRef(*s.Type)
			}
			out = append(out, makeSymbol(s.Name, detail, SymbolKindVariable, s.Span))
		case *ast.OnStmt:
			label := "on " + s.Guard.Kind
			if s.Guard.Machine != nil {
				label += " " + exprSummary(s.Guard.Machine)
			}
			sym := makeSymbol(label, "guard", SymbolKindModule, s.Span)
			sym.Children = stmtsToSymbols(s.Body)
			out = append(out, sym)
		case *ast.WhenStmt:
			sym := makeSymbol("when", "conditional", SymbolKindModule, s.Span)
			sym.Children = stmtsToSymbols(s.Body)
			out = append(out, sym)
		case *ast.ToolsStmt:
			out = append(out, makeSymbol("tools "+s.Manager, "packages", SymbolKindStruct, s.Span))
		case *ast.EditorExtensionsStmt:
			out = append(out, makeSymbol("editor_extensions "+s.Editor, "editor extensions", SymbolKindStruct, s.Span))
		case *ast.FileStmt:
			target := exprSummary(s.Target)
			out = append(out, makeSymbol("file "+s.Format+" "+target, "file", SymbolKindFile, s.Span))
		case *ast.ShellStmt:
			out = append(out, makeSymbol("shell "+s.Target, "shell profile", SymbolKindModule, s.Span))
		case *ast.SymlinkStmt:
			out = append(out, makeSymbol("symlink "+exprSummary(s.Target), "symlink", SymbolKindProperty, s.Span))
		case *ast.ResourceBlockStmt:
			label := s.Kind
			if s.SubKind != "" {
				label += " " + s.SubKind
			}
			if s.Name != nil {
				label += " " + exprSummary(s.Name)
			}
			out = append(out, makeSymbol(label, s.Kind, SymbolKindClass, s.Span))
		case *ast.TaskStmt:
			out = append(out, makeSymbol("task "+exprSummary(s.Name), "task", SymbolKindFunction, s.Span))
		case *ast.AliasStmt:
			out = append(out, makeSymbol("alias "+s.Name+" -> "+exprSummary(s.Target), "alias", SymbolKindConstant, s.Span))
		case *ast.AfterApplyStmt:
			out = append(out, makeSymbol("after_apply", "hook", SymbolKindMethod, s.Span))
		}
	}
	return out
}

func makeSymbol(name, detail string, kind int, sp diag.Span) DocumentSymbol {
	r := spanToRange(sp)
	return DocumentSymbol{
		Name:           name,
		Detail:         detail,
		Kind:           kind,
		Range:          r,
		SelectionRange: r,
	}
}

func exprSummary(e ast.Expr) string {
	if e == nil {
		return ""
	}
	switch v := e.(type) {
	case *ast.StringLit:
		return v.Value
	case *ast.IdentExpr:
		return v.Name
	default:
		return "<expr>"
	}
}

func formatTypeRef(t ast.TypeRef) string {
	if len(t.Args) == 0 {
		return t.Name
	}
	parts := make([]string, len(t.Args))
	for i, a := range t.Args {
		parts[i] = formatTypeRef(a)
	}
	return fmt.Sprintf("%s[%s]", t.Name, strings.Join(parts, ", "))
}

// --- Hover ---

var keywordDocs = map[string]string{
	"workstation":      "**workstation** `\"id\" { ... }` — Top-level configuration header defining package managers, package ownership, and optional `state_file`.",
	"import":           "**import** `\"./path.ws\" | \"https://...\" | \"github:owner/repo/file.ws@ref\" [on darwin|linux|machine \"name\"] [{ sha256 = \"...\" }]` — Statically compose another local or remote `.ws` file.",
	"param":            "**param** `name: type [= default]` — Declare a typed input parameter on a reusable `.ws` module invoked with `use`.",
	"use":              "**use** `\"./module.ws\" | \"github:owner/repo/mod.ws@ref\" [on ...] { ... }` — Instantiate a parameterized local or remote `.ws` module with typed arguments.",
	"extension":        "**extension** `\"name\" { command, args, env, sha256 }` — Declare an opt-in external executable or in-process Go extension provider.",
	"ext":              "**ext** `<extension>.<type> \"name\" { ... }` — Declare a custom resource managed by a declared extension provider.",
	"let":              "**let** `name[: type] = expr` — Bind an immutable typed value or resource handle (`tools`, `file`, `provision`, etc.) for use in `depends_on`.",
	"on":               "**on** `darwin | linux | machine \"name\" { ... }` — Conditionally include declarations for a target platform or machine. Inactive branches are still statically type-checked.",
	"when":             "**when** `expr { ... }` — Conditionally include declarations based on a boolean expression.",
	"override":         "**override** — Explicitly replace a previously declared resource or task with the same ID.",
	"tools":            "**tools** `<manager> <list|map> [{ options }]` — Declare packages for `system`, `mise`, `brew`, `brew_cask`, `apt`, `dnf`, `yum`, `pacman`, `flatpak`, or `mas`.",
	"editor_extensions": "**editor_extensions** `<vscode|cursor|windsurf|codium> [...] [{ ownership, binary }]` — Declare batched editor extensions.",
	"download":         "**download** `\"name\" { source, target, sha256, extract, include, mode, token }` — Verified HTTPS, GitHub Release, or HuggingFace artifact download.",
	"git_repo":         "**git_repo** `\"name\" { url, target, ref, depth, submodules }` — Pinned Git checkout with dirty-worktree protection.",
	"file":             "**file** `<format> \"path\" { ... }` — Manage a generated file (`text`, `dotenv`, `json`, `jsonc`, `toml`, `yaml`, `mise`, or `inject`). Supports `if_exists = merge` and `delete_keys` for `json`/`toml`.",
	"shell":            "**shell** `<zshenv|zprofile|zshrc|bashrc|bash_profile|profile> { ... }` — Generate a validated shell startup file (`prepend_path`, `keep_path_first`, `export`, `alias`, `eval`, `source`, `setopt`, `if`).",
	"symlink":          "**symlink** `\"source\" -> \"target\"` — Manage a symbolic link.",
	"custom_tool":      "**custom_tool** `\"name\" { source, target, build { command, args } }` — Build and install a local tool binary whenever its source hash changes.",
	"launch_agent":     "**launch_agent** `\"label\" { program, args, run_at_load, keep_alive, ... }` — Manage a macOS LaunchAgent plist and `launchctl` service.",
	"systemd_service":  "**systemd_service** `\"name\" { scope, program, restart, wanted_by, ... }` — Manage a Linux systemd user or system service.",
	"provision":        "**provision** `<op> \"name\" { ... }` — Declare an idempotent provisioning resource (`brew_tap`, `apt_repository`, `copy_file`, `macos_default`, `macos_installer`, `linger`, `group_member`, `service`, `check`).",
	"llama_swap":       "**llama_swap** `\"name\" { binary, version, config_path, listen, models_dir, macros, model \"...\" { ... }, group \"...\" { ... } }` — Manage a `llama-swap` proxy, model downloads, validated YAML config, and OS service.",
	"mcp_server":       "**mcp_server** `\"name\" { clients, command, args, env | url, headers }` — Fan out a single MCP server declaration across supported AI clients.",
	"agent_tools":      "**agent_tools** `\"name\" { clients, targets, title, intro, notes, extra_markdown, extra_file }` — Generate a per-machine `TOOLS.md` inventory for AI agents.",
	"ssh_config":       "**ssh_config** `\"name\" { host \"...\" { ... } }` — Generate `~/.ssh/config.d/<name>.conf` and wire `Include` in `~/.ssh/config`.",
	"git_config":       "**git_config** `\"name\" { include_if, user { ... }, settings }` — Generate a managed Git config file and wire `[include]` / `[includeIf]` in `~/.gitconfig`.",
	"netbird":          "**netbird** `\"name\" { install, service, profile, management_url, hostname, setup_key, ... }` — Manage a NetBird peer, daemon service, and status/up/down tasks.",
	"tailscale":        "**tailscale** `\"name\" { install, hostname, auth_key, serve \"...\" { ... } }` — Manage a Tailscale peer and declarative `serve` / `funnel` routes.",
	"lima":             "**lima** `\"name\" { image { ... }, data_disk { ... } }` — Manage a macOS Lima VZ VM with a dedicated raw data disk and guest storage.",
	"firecracker":      "**firecracker** `\"name\" { architecture, subnet, kernel, rootfs, binary, guest }` — Manage a persistent Firecracker microVM on Linux or macOS (via Lima/OrbStack).",
	"microsandbox":     "**microsandbox** `\"name\" { image, architecture, guest { ... } }` — Manage a local Microsandbox 0.7.1+ microVM.",
	"microvm":          "**microvm** `\"name\" { backend = auto|microsandbox|firecracker, ... }` — Portable microVM choosing Microsandbox on macOS and Firecracker on Linux.",
	"android_emulator": "**android_emulator** `\"name\" { system_image, device, ... }` — Manage a persistent Android Virtual Device and SDK packages.",
	"ios_simulator":    "**ios_simulator** `\"name\" { runtime, device_type, ... }` — Manage a persistent Xcode iOS Simulator on macOS.",
	"npm_health":       "**npm_health** `\"name\" { tool, package, executable | native_pty, depends_on }` — Smoke-test and repair an installed mise npm package under the active Node runtime.",
	"task":             "**task** `\"name\" { command, args, cwd, env, description }` or `task \"name\" = helper(...)` — Declare a runnable CLI task.",
	"alias":            "**alias** `short = \"task-name\"` — Define a short CLI alias for an existing task.",
	"after_apply":      "**after_apply** `{ command, args, cwd, env }` — Run a post-reconciliation hook after changes are applied.",
	"ctx":              "**ctx** — Read-only host context (`ctx.machine`, `ctx.hostname`, `ctx.platform`, `ctx.arch`, `ctx.user`, `ctx.home`, `ctx.config_dir`).",
	"ctx.machine":      "**ctx.machine**: `string` — Short machine name (from hostname or `--machine`).",
	"ctx.hostname":     "**ctx.hostname**: `string` — Full host name.",
	"ctx.platform":     "**ctx.platform**: `string` — Target OS (`\"darwin\"` or `\"linux\"`).",
	"ctx.arch":         "**ctx.arch**: `string` — CPU architecture (`\"arm64\"`, `\"amd64\"`, ...).",
	"ctx.user":         "**ctx.user**: `string` — Current OS user's login name.",
	"ctx.home":         "**ctx.home**: `string` — Current user's home directory.",
	"ctx.config_dir":   "**ctx.config_dir**: `string` — Directory containing the entry `workstation.ws` file.",
	"secret":           "**secret** — Read-only secret reference helpers (`secret.op`, `secret.keychain`, `secret.pass`, `secret.env`).",
	"read_json":        "**read_json** `(\"rel/path.json\")` — Pure compile-time read of a JSON file inside `ctx.config_dir`.",
	"read_toml":        "**read_toml** `(\"rel/path.toml\")` — Pure compile-time read of a TOML file inside `ctx.config_dir`.",
	"sh":               "**sh** — Structured shell value builders (`sh.var`, `sh.home`, `sh.concat`, `sh.capture`).",
	"docker":           "**docker** — Docker task helpers (`docker.run`, `docker.exec`, `docker.stop`, `docker.remove`, `docker.compose`, `docker.workstation`).",
	"sbx":              "**sbx** — Docker Sandbox task helpers (`sbx.create`, `sbx.exec`, `sbx.stop`, `sbx.remove`, `sbx.workstation`).",
	"cua":              "**cua** — Cua local sandbox & computer-use task helpers (`cua.create`, `cua.exec`, `cua.screenshot`, `cua.click`, `cua.type`, `cua.key`, `cua.scroll`, ...).",
}

func computeHover(path, text string, pos Position) *Hover {
	word := wordAt(text, pos, true)
	if doc, ok := keywordDocs[word]; ok {
		return &Hover{Contents: MarkupContent{Kind: "markdown", Value: doc}}
	}
	baseWord := wordAt(text, pos, false)
	if doc, ok := keywordDocs[baseWord]; ok {
		return &Hover{Contents: MarkupContent{Kind: "markdown", Value: doc}}
	}
	// Check local `let` bindings in the AST.
	file := parser.Parse(path, text, &diag.Bag{})
	if file != nil {
		if letStmt := findLetBinding(file.Stmts, baseWord); letStmt != nil {
			detail := fmt.Sprintf("`let %s`", letStmt.Name)
			if letStmt.Type != nil {
				detail = fmt.Sprintf("`let %s: %s`", letStmt.Name, formatTypeRef(*letStmt.Type))
			}
			return &Hover{Contents: MarkupContent{Kind: "markdown", Value: detail}}
		}
	}
	return nil
}

// --- Completion ---

func computeCompletions(path, text string, pos Position) []CompletionItem {
	prefix := linePrefixAt(text, pos)
	trimmed := strings.TrimSpace(prefix)

	// Member completions after `namespace.`
	switch {
	case strings.HasSuffix(trimmed, "ctx."):
		return itemsFromList(CompletionKindField, []struct{ label, detail string }{
			{"machine", "string — short machine name"},
			{"hostname", "string — full hostname"},
			{"platform", "string — darwin or linux"},
			{"arch", "string — CPU architecture (arm64, amd64, ...)"},
			{"user", "string — current OS login username"},
			{"home", "string — user home directory"},
			{"config_dir", "string — entry config directory"},
		})
	case strings.HasSuffix(trimmed, "sh."):
		return itemsFromList(CompletionKindFunction, []struct{ label, detail string }{
			{"var", "sh.var(name) — shell variable reference"},
			{"home", "sh.home([rel]) — $HOME-relative path"},
			{"concat", "sh.concat(a, b, ...) — concatenate shell values"},
			{"capture", "sh.capture(cmd, [args], stderr = ...) — command substitution"},
		})
	case strings.HasSuffix(trimmed, "secret."):
		return itemsFromList(CompletionKindFunction, []struct{ label, detail string }{
			{"op", `secret.op("op://vault/item/field") — 1Password secret reference`},
			{"keychain", `secret.keychain(service [, account]) — OS keychain secret reference`},
			{"pass", `secret.pass("path/to/entry") — password-store secret reference`},
			{"env", `secret.env("VAR_NAME") — environment variable secret reference`},
		})
	case strings.HasSuffix(trimmed, "docker."):
		return itemsFromList(CompletionKindFunction, []struct{ label, detail string }{
			{"run", "docker.run(name, image, [command], ...)"},
			{"exec", "docker.exec(name, command, ...)"},
			{"stop", "docker.stop(name)"},
			{"remove", "docker.remove(name)"},
			{"compose", "docker.compose(project, file, up|down|ps|logs|pull)"},
			{"workstation", "docker.workstation(name, config = ...)"},
		})
	case strings.HasSuffix(trimmed, "sbx."):
		return itemsFromList(CompletionKindFunction, []struct{ label, detail string }{
			{"create", "sbx.create(name, agent, workspace)"},
			{"exec", "sbx.exec(name, command)"},
			{"stop", "sbx.stop(name)"},
			{"remove", "sbx.remove(name)"},
			{"workstation", "sbx.workstation(name, config = ...)"},
		})
	case strings.HasSuffix(trimmed, "cua."):
		return itemsFromList(CompletionKindFunction, []struct{ label, detail string }{
			{"create", "cua.create(name, image, ...)"},
			{"status", "cua.status(name)"},
			{"suspend", "cua.suspend(name)"},
			{"resume", "cua.resume(name)"},
			{"restart", "cua.restart(name)"},
			{"vnc", "cua.vnc(name)"},
			{"remove", "cua.remove(name)"},
			{"exec", "cua.exec(name, command)"},
			{"workstation", "cua.workstation(name, config = ...)"},
			{"screenshot", "cua.screenshot(name, output)"},
			{"click", "cua.click(name, x, y, [button])"},
			{"type", "cua.type(name, text)"},
			{"key", "cua.key(name, keys)"},
			{"scroll", "cua.scroll(name, x, y, delta_x, delta_y)"},
		})
	case strings.HasSuffix(trimmed, "microsandbox."):
		return itemsFromList(CompletionKindFunction, []struct{ label, detail string }{
			{"create", "microsandbox.create(name, image)"},
			{"exec", "microsandbox.exec(name, command)"},
			{"remove", "microsandbox.remove(name)"},
			{"workstation", "microsandbox.workstation(name, config = ...)"},
		})
	}

	// Keyword subkind completions
	if strings.HasSuffix(prefix, "tools ") {
		return itemsFromList(CompletionKindEnum, []struct{ label, detail string }{
			{"system", "platform default system package manager"},
			{"mise", "mise tool versions (map[string, string])"},
			{"brew", "Homebrew formulae (macOS)"},
			{"brew_cask", "Homebrew casks (macOS)"},
			{"apt", "Debian/Ubuntu APT packages"},
			{"dnf", "Fedora/RHEL DNF packages"},
			{"yum", "RHEL/CentOS YUM packages"},
			{"pacman", "Arch Linux pacman packages"},
			{"flatpak", "Flatpak applications (Linux)"},
			{"mas", "Mac App Store numeric IDs (macOS)"},
		})
	}
	if strings.HasSuffix(prefix, "editor_extensions ") {
		return itemsFromList(CompletionKindEnum, []struct{ label, detail string }{
			{"vscode", "Visual Studio Code extensions (code)"},
			{"cursor", "Cursor editor extensions (cursor)"},
			{"windsurf", "Windsurf editor extensions (windsurf)"},
			{"codium", "VSCodium extensions (codium)"},
		})
	}
	if strings.HasSuffix(prefix, "file ") {
		return itemsFromList(CompletionKindEnum, []struct{ label, detail string }{
			{"text", "plain text file"},
			{"dotenv", "dotenv key=value file (defaults to merge + 0o600)"},
			{"json", "canonical JSON file"},
			{"jsonc", "JSON with comments file"},
			{"toml", "TOML file (rejects null values)"},
			{"yaml", "YAML file"},
			{"mise", "validated mise config.toml"},
			{"inject", "marker-delimited section injection"},
		})
	}
	if strings.HasSuffix(prefix, "shell ") {
		return itemsFromList(CompletionKindEnum, []struct{ label, detail string }{
			{"zshenv", "~/.zshenv (zsh)"},
			{"zprofile", "~/.zprofile (zsh)"},
			{"zshrc", "~/.zshrc (zsh)"},
			{"bashrc", "~/.bashrc (bash)"},
			{"bash_profile", "~/.bash_profile (bash)"},
			{"profile", "~/.profile (POSIX sh)"},
		})
	}
	if strings.HasSuffix(prefix, "provision ") {
		return itemsFromList(CompletionKindEnum, []struct{ label, detail string }{
			{"brew_tap", "Homebrew tap (macOS)"},
			{"apt_repository", "APT repository with pinned key (Linux)"},
			{"copy_file", "copy a file with checksum tracking"},
			{"macos_default", "macOS defaults domain/key/value"},
			{"macos_installer", "verified macOS pkg/dmg installer"},
			{"linger", "enable loginctl linger for a user (Linux)"},
			{"group_member", "add a user to a group (Linux)"},
			{"service", "manage an existing systemd or launchd service"},
			{"check", "check + repair command pair"},
		})
	}

	// General top-level declarations, namespaces, and local bindings
	items := itemsFromList(CompletionKindKeyword, []struct{ label, detail string }{
		{"workstation", "top-level configuration header"},
		{"import", "import a local or remote .ws file"},
		{"param", "declare a typed module parameter"},
		{"use", "instantiate a parameterized local or remote .ws module"},
		{"extension", "declare an opt-in extension provider"},
		{"ext", "declare a custom extension resource"},
		{"let", "bind an immutable value or resource"},
		{"on", "platform or machine guard"},
		{"when", "boolean condition guard"},
		{"override", "explicitly replace a resource or task"},
		{"tools", "declare managed packages"},
		{"editor_extensions", "declare managed VS Code / Cursor / Windsurf / VSCodium extensions"},
		{"download", "verified HTTP / GitHub Release / HuggingFace artifact download"},
		{"git_repo", "pinned Git repository checkout with dirty-worktree protection"},
		{"file", "declare a managed file"},
		{"shell", "declare a shell startup file"},
		{"symlink", "declare a symlink"},
		{"custom_tool", "build and install a custom tool"},
		{"launch_agent", "macOS LaunchAgent service"},
		{"systemd_service", "Linux systemd service"},
		{"provision", "idempotent provisioning step"},
		{"llama_swap", "managed llama-swap local LLM proxy, models, and OS service"},
		{"mcp_server", "single-source MCP server config fanned out across AI clients"},
		{"agent_tools", "auto-generated per-machine TOOLS.md inventory for AI agents"},
		{"ssh_config", "typed ~/.ssh/config.d Host blocks with automatic Include"},
		{"git_config", "typed Git config and conditional includeIf blocks"},
		{"netbird", "managed NetBird mesh peer, daemon service, and status checks"},
		{"tailscale", "managed Tailscale peer and declarative serve/funnel routes"},
		{"lima", "managed macOS Lima VM"},
		{"firecracker", "managed Firecracker microVM"},
		{"microsandbox", "managed Microsandbox microVM"},
		{"microvm", "portable managed microVM"},
		{"android_emulator", "managed Android AVD"},
		{"ios_simulator", "managed Xcode iOS Simulator"},
		{"npm_health", "mise npm package health check"},
		{"task", "declare a runnable task"},
		{"alias", "declare a task alias"},
		{"after_apply", "post-apply hook"},
	})
	items = append(items, itemsFromList(CompletionKindModule, []struct{ label, detail string }{
		{"ctx", "host context namespace"},
		{"sh", "shell expression helpers"},
		{"secret", "read-only secret reference helpers (op, keychain, pass, env)"},
		{"docker", "Docker task helpers"},
		{"sbx", "Docker Sandbox task helpers"},
		{"cua", "Cua sandbox helpers"},
		{"microsandbox", "Microsandbox task helpers"},
		{"read_json", "read_json(relPath) — pure compile-time JSON reader"},
		{"read_toml", "read_toml(relPath) — pure compile-time TOML reader"},
	})...)

	if file := parser.Parse(path, text, &diag.Bag{}); file != nil {
		for _, ls := range collectLetBindings(file.Stmts) {
			items = append(items, CompletionItem{
				Label:  ls.Name,
				Kind:   CompletionKindVariable,
				Detail: "local binding",
			})
		}
	}
	return items
}

func itemsFromList(kind int, entries []struct{ label, detail string }) []CompletionItem {
	out := make([]CompletionItem, len(entries))
	for i, e := range entries {
		out[i] = CompletionItem{Label: e.label, Kind: kind, Detail: e.detail}
	}
	return out
}

// --- Go to Definition ---

func computeDefinition(path, text string, pos Position, fetcher *remote.Fetcher) []Location {
	file := parser.Parse(path, text, &diag.Bag{})
	if file == nil {
		return nil
	}
	// 1. If cursor is on an import or use statement line, jump to target file (or cached remote blob).
	for _, stmt := range file.Stmts {
		var modPath string
		var modLine int
		switch st := stmt.(type) {
		case *ast.ImportStmt:
			modPath, modLine = st.Path, st.Span.Line-1
		case *ast.UseStmt:
			modPath, modLine = st.Path, st.Span.Line-1
		}
		if modPath != "" && pos.Line == modLine {
			if remote.IsRemote(modPath) {
				if fetcher != nil {
					if blobPath, ok := fetcher.CachedBlobPath(modPath); ok {
						return []Location{{
							URI:   pathToURI(blobPath),
							Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 0}},
						}}
					}
				}
				return nil
			}
			target := filepath.Join(filepath.Dir(path), modPath)
			return []Location{{
				URI:   pathToURI(target),
				Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 0}},
			}}
		}
		if al, ok := stmt.(*ast.AliasStmt); ok && pos.Line == al.Span.Line-1 {
			if lit, ok := al.Target.(*ast.StringLit); ok {
				if taskStmt := findTaskStmt(file.Stmts, lit.Value); taskStmt != nil {
					return []Location{{
						URI:   pathToURI(path),
						Range: spanToRange(taskStmt.Span),
					}}
				}
			}
		}
	}

	// 2. If cursor is on an identifier matching a `let` binding, jump to its declaration.
	word := wordAt(text, pos, false)
	if word != "" {
		if letStmt := findLetBinding(file.Stmts, word); letStmt != nil {
			return []Location{{
				URI:   pathToURI(path),
				Range: spanToRange(letStmt.Span),
			}}
		}
	}
	return nil
}

func findLetBinding(stmts []ast.Stmt, name string) *ast.LetStmt {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.LetStmt:
			if s.Name == name {
				return s
			}
		case *ast.OnStmt:
			if found := findLetBinding(s.Body, name); found != nil {
				return found
			}
		case *ast.WhenStmt:
			if found := findLetBinding(s.Body, name); found != nil {
				return found
			}
		}
	}
	return nil
}

func collectLetBindings(stmts []ast.Stmt) []*ast.LetStmt {
	var out []*ast.LetStmt
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.LetStmt:
			out = append(out, s)
		case *ast.OnStmt:
			out = append(out, collectLetBindings(s.Body)...)
		case *ast.WhenStmt:
			out = append(out, collectLetBindings(s.Body)...)
		}
	}
	return out
}

func findTaskStmt(stmts []ast.Stmt, name string) *ast.TaskStmt {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.TaskStmt:
			if lit, ok := s.Name.(*ast.StringLit); ok && lit.Value == name {
				return s
			}
		case *ast.OnStmt:
			if found := findTaskStmt(s.Body, name); found != nil {
				return found
			}
		case *ast.WhenStmt:
			if found := findTaskStmt(s.Body, name); found != nil {
				return found
			}
		}
	}
	return nil
}

func linePrefixAt(text string, pos Position) string {
	lines := strings.Split(text, "\n")
	if pos.Line < 0 || pos.Line >= len(lines) {
		return ""
	}
	line := lines[pos.Line]
	col := min(max(pos.Character, 0), len(line))
	return line[:col]
}

func wordAt(text string, pos Position, allowDot bool) string {
	lines := strings.Split(text, "\n")
	if pos.Line < 0 || pos.Line >= len(lines) {
		return ""
	}
	line := []rune(lines[pos.Line])
	col := pos.Character
	if col < 0 {
		col = 0
	}
	if col >= len(line) && len(line) > 0 {
		col = len(line) - 1
	}
	if len(line) == 0 {
		return ""
	}
	isIdent := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || (allowDot && r == '.')
	}
	if !isIdent(line[col]) && col > 0 && isIdent(line[col-1]) {
		col--
	}
	if !isIdent(line[col]) {
		return ""
	}
	start := col
	for start > 0 && isIdent(line[start-1]) {
		start--
	}
	end := col + 1
	for end < len(line) && isIdent(line[end]) {
		end++
	}
	return string(line[start:end])
}
