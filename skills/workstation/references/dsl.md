# Workstation `.ws` DSL Reference

## Top-level structure & scoping

| Construct | Purpose |
| --- | --- |
| `workstation "<id>" { state_file, managers, package_ownership }` | Stable state identity and default manager/ownership policy |
| `import "<path\|url>" [on ...] [{ sha256 = "..." }]` | Acyclic local or remote (`https://`, `github:owner/repo/file.ws@ref`) module import |
| `param <name>: <Type> [= <default>]` | Typed input parameter in reusable `.ws` modules |
| `use "<path\|url>" [on ...] { ... }` | Instantiate a parameterized `.ws` module |
| `let name [: Type] = expr` | Immutable value or typed resource handle |
| `on darwin \| linux \| machine "<name>" { ... }` | Platform or host-scoped declarations |
| `when <bool> { ... }` | Conditional declarations |
| `extension "<name>" { command, args, env, sha256 }` | External executable extension |
| `[override] ext <ext>.<type> "<name>" { ... }` | Custom extension resource |
| `after_apply { ... }` | Sequential post-apply command hooks |

## Built-in resource blocks

| Block | Summary |
| --- | --- |
| `tools <mgr> <list\|map> [{ ownership, depends_on, greedy, force }]` | Packages for `mise`, `brew`, `brew_cask`, `apt`, `dnf`, `yum`, `pacman`, `flatpak`, `mas`, `system` |
| `symlink "<src>" -> "<dst>"` | Config-relative source to home-relative target symlink |
| `file <fmt> "<target>" { value, if_exists, mode, defaults, delete_keys }` | Generated `toml`, `yaml`, `json`, `jsonc`, `dotenv`, `mise`, `inject`, `text` files |
| `shell <target> { export, path, alias, eval, source, raw }` | Typed shell startup files (`zshenv`, `zprofile`, `zshrc`, `bashrc`, `bash_profile`, `profile`) |
| `provision <op> "<name>" { ... }` | Native setup: `brew_tap`, `apt_repository`, `copy_file`, `macos_default`, `macos_installer`, `linger`, `group_member`, `service`, `check` |
| `launch_agent "<label>" { program, args, run_at_load, keep_alive, environment }` | macOS user LaunchAgent (`on darwin`) |
| `systemd_service "<name>" { scope, program, args, restart, wanted_by, description }` | Linux systemd user or system service (`on linux`) |
| `custom_tool "<name>" { source, target, build { command, args } }` | Local source tree built whenever its content hash changes |
| `download "<name>" { source, target, sha256, extract, include, mode }` | Verified `https://`, `github:owner/repo/asset@tag`, or `hf:org/repo/path@rev` download |
| `git_repo "<name>" { url, target, ref, depth, submodules }` | Pinned Git checkout with dirty-worktree protection |
| `editor_extensions <editor> [...] [{ ownership, binary }]` | Batched extensions for `vscode`, `cursor`, `windsurf`, `codium` |
| `mcp_server "<name>" { clients, command, args, env \| url, headers, transport }` | Single-source MCP config fanned out to `claude_code`, `claude_desktop`, `cursor`, `vscode`, `codex`, `antigravity` |
| `agent_tools "<name>" { clients, targets, title, intro, notes, extra_markdown, extra_file, if_exists }` | Per-machine `TOOLS.md` inventory fanned out to `agents`, `codex`, `claude_code`, `gemini`, `antigravity`, `opencode`, `grok` |
| `ssh_config "<name>" { host "<pattern>" { ... } }` | Typed `~/.ssh/config.d/<name>.conf` with automatic `~/.ssh/config` `Include` |
| `git_config "<name>" { include_if, user { ... }, settings }` | Typed Git config wired into `~/.gitconfig` |
| `netbird "<name>" { ... }` / `tailscale "<name>" { ... }` | Managed mesh VPN peer, service, and status tasks |
| `llama_swap "<name>" { ... }` | Managed `llama-swap` proxy, models, config, and OS service |
| `lima \| firecracker \| microsandbox \| microvm \| android_emulator \| ios_simulator \| npm_health "<name>" { ... }` | Managed VMs, mobile emulators, and npm binary health checks |
| `task "<name>" { description, command, args, cwd, env }` / `alias <name> = "<task>"` | Named CLI tasks and aliases |

## Compile-time helpers & types

- **Context (`ctx.*`)**: `ctx.machine`, `ctx.hostname`, `ctx.platform`, `ctx.arch`, `ctx.user`, `ctx.home`, `ctx.config_dir`.
- **Local data reads**: `read_json("rel/path.json")`, `read_toml("rel/path.toml")` (confined to `config_dir`, disallowed in remote `.ws`).
- **Shell expressions (`sh.*`)**: `sh.home(...)`, `sh.var(...)`, `sh.concat(...)`, `sh.capture(...)`.
- **Secrets (`secret.*`)**: `secret.op("op://...")`, `secret.keychain(service, account)`, `secret.pass("...")`, `secret.env("VAR")`.
- **Modes**: Always use octal literals such as `0o600`, `0o644`, `0o755`.
- **Typed resource handles**: `let cfg = file ...` or `let pkgs = tools mise { ... }`, usable in `depends_on = [cfg, pkgs.node]`.
- **Resource ID formats** (for `depends_on` and `workstation upgrade <ID>`):
  - `package:<manager>:<name>` (e.g., `package:mise:gh`, `package:brew:netbird`, `package:brew-cask:zed`, `package:apt:curl`)
  - `file:<absolute-target-path>`
  - `provision:<name>`
  - `launch-agent:<label>`
  - `systemd-service:<name>`
