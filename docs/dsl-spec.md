# Workstation DSL (`.ws`) Specification

Workstation `.ws` files are **declarative, hermetic, and statically typed**.
Evaluation executes zero external processes and performs no mutations, so
`workstation check` and `workstation plan` are always pure.

## 1. File Structure & Top-Level Declarations

| Construct | Purpose |
| --- | --- |
| `workstation "<id>" { ... }` | Stable state identity, `state_file`, `managers { ... }`, `package_ownership { ... }` |
| `import "<path\|url>" [on ...] [{ sha256 = "..." }]` | Acyclic local or remote (`https://`, `github:owner/repo/file.ws@ref`) module composition |
| `param <name>: <Type> [= <default>]` | Typed input parameter for reusable `.ws` modules |
| `use "<path\|url>" [on ...] { ... }` | Instantiate a parameterized local or remote `.ws` module (inline params or `{ sha256 = "...", with { ... } }`) |
| `extension "<name>" { ... }` | Opt-in external executable extension (`command`, `args`, `env`, optional `sha256`) |
| `[override] ext <ext>.<type> "<name>" { ... }` | Custom resource managed by an extension or in-process Go provider |
| `let name [: Type] = expr` | Immutable value binding or typed resource handle binding |
| `on darwin \| linux \| machine ... { ... }` | Platform or machine-scoped declarations |
| `when <bool> { ... }` | Conditional declarations |
| `[override] tools <mgr> <pkgs> [{ ... }]` | Packages for `mise`, `brew`, `brew_cask`, `apt`, `dnf`, `yum`, `pacman`, `flatpak`, `mas`, `system` |
| `[override] editor_extensions <editor> [...] [{ ... }]` | Batched extensions for `vscode`, `cursor`, `windsurf`, `codium` (`adopt` / `own`, optional `binary`) |
| `[override] download "<name>" { ... }` | Verified `https://`, `github:owner/repo/asset@tag`, or `hf:org/repo/path@rev` download + optional archive extraction (`tar_gz`, `tar_xz`, `zip`) |
| `[override] git_repo "<name>" { ... }` | Pinned Git checkout with lockfile commit pinning and dirty-worktree protection |
| `[override] file <fmt> "<target>" { ... }` | Generated files (`toml`, `yaml`, `json`, `jsonc`, `dotenv`, `mise`, `inject`); supports deep `if_exists = merge`, `defaults = { ... }`, and `delete_keys` for `json`/`toml`, and enforces `0o600` when `secret.*` is used |
| `[override] shell <target> { ... }` | Typed startup files (`zshenv`, `zprofile`, `zshrc`, `bashrc`, `bash_profile`, `profile`) |
| `[override] symlink "<src>" -> "<dst>"` | Config-relative source to home-relative target symlink |
| `[override] launch_agent "<label>" { ... }` | macOS user LaunchAgent (requires `darwin`) |
| `[override] systemd_service "<name>" { ... }` | Linux systemd unit (requires `linux`) |
| `[override] custom_tool "<name>" { ... }` | Local source tree built into an executable |
| `[override] provision <op> "<name>" { ... }` | Retained setup (`brew_tap`, `apt_repository`, `copy_file`, `macos_default`, `macos_installer`, `linger`, `group_member`, `service`, `check`) |
| `[override] llama_swap "<name>" { ... }` | Managed `llama-swap` proxy, verified model downloads, validated YAML config, OS service, and health/model tasks |
| `[override] mcp_server "<name>" { ... }` | Single-source MCP server fanned out to `claude_code`, `claude_desktop`, `cursor`, `vscode`, `codex`, `antigravity` |
| `[override] agent_tools "<name>" { ... }` | Auto-generated per-machine `TOOLS.md` inventory fanned out to `agents`, `codex`, `claude_code`, `gemini`, `antigravity`, `opencode`, `grok` |
| `[override] ssh_config "<name>" { ... }` | Typed `~/.ssh/config.d/<name>.conf` `host` blocks with automatic `~/.ssh/config` `Include` |
| `[override] git_config "<name>" { ... }` | Typed Git config with `user` + dotted `settings` and automatic `[include]` / `[includeIf]` in `~/.gitconfig` |
| `[override] netbird "<name>" { ... }` | Managed NetBird peer, daemon service, profile, ephemeral `--setup-key-file`, and status/up/down/networks tasks |
| `[override] tailscale "<name>" { ... }` | Managed Tailscale peer and declarative `serve` / `funnel` routes |
| `[override] lima \| firecracker \| microsandbox \| microvm \| android_emulator \| ios_simulator \| npm_health "<name>" { ... }` | Full-parity managed VM, mobile, and package-health modules |
| `[override] task "<name>" { ... } \| = <builder>` | Named tasks and `docker.*` / `sbx.*` / `cua.*` / `microsandbox.*` helpers |
| `alias <name> = "<task>"` | CLI task alias (checked for target existence, cycles, and built-in collisions) |
| `after_apply { ... }` | Sequential post-apply command hooks |

## 2. Static Type System

- **Primitives:** `string`, `int`, `octal` (`0o600`, required for Unix `mode` fields to prevent decimal/octal mistakes), `bool`, `null`, `list[T]`, `map[string, V]`, `any`.
- **Typed keyword enums:** `if_exists = overwrite | update | ignore | inject | merge`, `ownership = adopt | own`, `scope = user | system`, `restart = no | on_failure | always`, `architecture = aarch64 | x86_64`, `backend = auto | microsandbox | firecracker`.
- **Compile-time vs. runtime separation:**
  - `ctx.machine`, `ctx.hostname`, `ctx.platform`, `ctx.arch`, `ctx.user`, `ctx.home`, `ctx.config_dir` resolve during config loading.
  - `read_json("<rel-path>")` and `read_toml("<rel-path>")` load local config-relative JSON/TOML data files at compile time (blocked in remote `.ws` files and paths escaping `config_dir`).
  - `sh.home(...)`, `sh.var(...)`, `sh.concat(...)`, `sh.capture(...)` emit quoted shell expressions evaluated when the shell starts.
  - `secret.op("op://...")`, `secret.keychain(service, account)`, `secret.pass("...")`, `secret.env("VAR")` emit opaque secret markers resolved only in memory during `build`/`plan`/`status` (never during `check`, and never written in plaintext to `workstation.lock`, `state.json`, or backups; pass `--no-secrets` to skip provider lookups offline).
- **Typed resource handles:** Binding any resource (`let cfg = file ...` or `let pkgs = tools mise versions`) produces a handle usable in `depends_on = [cfg, pkgs.node]`.
- **Cross-branch validation:** Inactive `on darwin` / `on linux` / `on machine` branches are still parsed and type-checked so errors on other platforms are caught immediately.

## 3. Remote `.ws` Files

Both `import` statements and `--config` accept remote `.ws` references:

- **HTTPS URLs:** `https://example.com/workstation/base.ws` (plain `http://` is
  rejected except on loopback addresses for local development).
- **GitHub git-ref shorthands:** `github:owner/repo/path/to/file.ws@ref`
  (explicit `@<ref>` — tag, branch, or commit SHA — is required; omitting `@ref`
  is rejected). When `GITHUB_TOKEN` or `GH_TOKEN` is set, Workstation sends it as
  a Bearer token only to GitHub hosts and strips it on cross-host redirects.

```ws
import "github:dovocode/profiles/base.ws@v1.2.0"

import "https://example.com/workstation/macos.ws" on darwin {
  sha256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}
```

- **Relative imports & isolation:** A remote `.ws` file may import sibling files
  using relative paths (`./child.ws`, `../common.ws`) within the same origin or
  GitHub repository/ref, and cannot import local filesystem paths (`/…`, `~/…`,
  `file://…`).
- **Caching & lockfile pinning:** Downloaded files are stored in a
  content-addressed cache under `$XDG_CACHE_HOME/workstation/remote` (or
  `~/.cache/workstation/remote`) and recorded in `[[remote_files]]` inside
  `workstation.lock`. Subsequent runs serve verified cached bytes offline.
- **Integrity & refresh:** Upstream changes fail closed when pinned by inline
  `sha256`, `workstation.lock`, or `--frozen-lockfile`. Run
  `workstation lock update` or pass `--refresh-remote` to accept upstream updates.
  For one-shot remote entry points, pass `--config <url|github:...>` with optional
  `--sha256 <hex>`.
- **LSP:** `workstation lsp` reads remote imports strictly from the local verified
  cache (never blocking keystrokes on network I/O) and supports Go-to-Definition
  into cached blobs.

## 4. CLI Commands & Editor Tooling

```sh
# Build static Go binary
go build -o ./workstation ./cmd/workstation

# Authoring, formatting, and static validation (pure: zero external commands)
workstation init --config workstation.ws
workstation fmt --write workstation.ws
workstation fmt --check workstation.ws
workstation check --config workstation.ws
workstation check --config workstation.ws --verify-extensions
workstation check --config workstation.ws --platform linux --json
workstation tools --config workstation.ws

# Planning, reconciliation, state, and diagnostics
workstation plan --config workstation.ws
workstation build --config workstation.ws
workstation build --config workstation.ws --frozen-lockfile --no-remove
workstation upgrade --config workstation.ws
workstation lock update --config workstation.ws
workstation status --config workstation.ws
workstation doctor --config workstation.ws
workstation history --config workstation.ws
workstation rollback <run-id> --config workstation.ws --apply
workstation migrate-state --config workstation.ws --from ~/.local/state/workstation/state.json
workstation update
workstation --list-tasks

# Language server (LSP over stdio)
workstation lsp
```

- **Modules, extensions, and Go SDK:** See [docs/extensions.md](extensions.md)
  for parameterized `.ws` modules (`param`/`use`), external executable
  extensions (`extension`/`ext`), and the `pkg/workstation` Go SDK.
- **Migration from TypeScript:** Run `workstation export-ws --output workstation.ws`
  with the TypeScript CLI, then format and validate with the Go CLI. See
  [docs/migration-to-ws.md](migration-to-ws.md).
- **Editor & agent support:** VS Code (`editors/vscode`), Zed (`editors/zed`), Tree-sitter (`editors/tree-sitter-workstation`), and the official Agent Skill (`skills/workstation/SKILL.md`, installable via `gh skill install dovocode/workstation workstation`).
