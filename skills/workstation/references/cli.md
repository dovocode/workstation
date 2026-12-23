# Workstation CLI & Troubleshooting Reference

## Commands

| Command | Purpose |
| --- | --- |
| `workstation init [--config path]` | Create a starter `workstation.ws` without overwriting |
| `workstation fmt [--write \| --check] [files...]` | Canonical `.ws` formatting and check mode |
| `workstation check [--config path] [--platform darwin\|linux] [--machine name] [--json] [--verify-extensions]` | Pure static type-check and IR resolution |
| `workstation tools [--config path] [--platform ...] [--machine ...]` | Print the generated per-machine `TOOLS.md` inventory to stdout |
| `workstation plan [--config path] [--frozen-lockfile] [--no-remove] [--no-secrets]` | Preview reconciliation actions without writing state or locks |
| `workstation build [--config path] [--frozen-lockfile] [--no-remove] [-v]` | Reconcile the machine using pinned lockfile versions |
| `workstation upgrade [IDs...] [--config path]` | Refresh package pins (and best-effort `mise self-update -y`), then reconcile |
| `workstation lock update [IDs...] [--config path] [--refresh-remote]` | Update `workstation.lock` pins without installing |
| `workstation status [--config path] [--no-secrets]` | Inspect drift against recorded state and lockfile pins |
| `workstation doctor [--config path]` | Check required executables and backend capabilities |
| `workstation history [--config path]` | List recovery snapshot IDs |
| `workstation rollback <run-id> [--apply]` | Preview or apply recovery snapshot restoration |
| `workstation migrate-state [--from path]` | Migrate legacy v1 TypeScript state to v2 |
| `workstation update` | Self-update the standalone Go `workstation` binary from GitHub Releases |
| `workstation lsp` | Run the `.ws` Language Server Protocol server over stdio |
| `workstation --list-tasks` / `workstation <task> [-- args...]` | List or run declared tasks and aliases |

## Common troubleshooting

- **GitHub API 403 rate limits during `mise` / `update`**: Workstation automatically resolves `GITHUB_TOKEN` from `gh auth token` when `GITHUB_TOKEN` and `GH_TOKEN` are unset. Ensure `gh auth status` is authenticated.
- **Stale `mise` tool registry**: `workstation upgrade` automatically runs best-effort `mise self-update -y` before resolving `mise latest` pins. Run `mise self-update -y` manually if a specific tool version is missing from `mise ls-remote`.
- **Interactive `sudo` required on macOS/Linux**: Non-interactive agents should verify `sudo -n true` before running `upgrade` or privileged provisions (such as Homebrew casks with privileged installer scripts or system launchd/systemd units).
- **LSP & editor support**: Prebuilt `workstation-dsl-<ver>.vsix` (VS Code / Cursor / VSCodium / Windsurf) and `workstation-zed-<ver>.tar.gz` (Zed WASM + Tree-sitter grammar) are published with every GitHub Release of `dovocode/workstation`.
