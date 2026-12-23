---
name: workstation
license: MIT
description: Author, validate, format, plan, reconcile, upgrade, and debug declarative Workstation (.ws) machine configurations using the standalone Go workstation CLI. Use when editing workstation.ws files, managing packages (mise, Homebrew, APT, DNF, Pacman, Flatpak, MAS), dotfiles, OS services (launchd/systemd), MCP servers, agent TOOLS.md inventories, or troubleshooting workstation.lock and reconciliation drift.
---

# Workstation (`.ws` & Go CLI)

Workstation manages macOS and Linux developer machines from declarative, statically typed `.ws` files using a standalone Go binary (`workstation`).

## Core workflow

Always follow this order when changing a workstation repository:

```sh
# 1. Format canonically
workstation fmt --write workstation.ws workstation/*.ws

# 2. Type-check every target platform and machine (pure: runs zero external commands)
workstation check --config workstation.ws --platform darwin --machine <mac-host>
workstation check --config workstation.ws --platform linux --machine <linux-host>

# 3. Preview reconciliation without mutating state or lockfiles
workstation plan --config workstation.ws

# 4. Reconcile using existing lockfile pins
workstation build --config workstation.ws

# 5. Confirm convergence (must report Plan: 0 action(s))
workstation plan --config workstation.ws
```

### Lockfile & upgrade discipline

- **`workstation build`** installs and reconciles using pinned versions in `workstation.lock`. It never bumps already-pinned packages.
- **`workstation upgrade [RESOURCE_ID...]`** refreshes pins in `workstation.lock`, runs best-effort `mise self-update -y` (with `GITHUB_TOKEN` resolved from `gh auth token` when unset), and reconciles. Only run `upgrade` when explicitly asked to update dependencies.
- **`workstation lock update [RESOURCE_ID...]`** refreshes lockfile pins without installing.
- **`--frozen-lockfile`** rejects missing or changed pins (packages and remote `.ws` files).
- **`--no-remove`** fails if the plan would prune any managed resource.

## Key invariants

1. **Pure evaluation**: `workstation check`, `workstation fmt`, `workstation tools`, and `workstation plan` never execute user commands or mutate the host. Inactive `on darwin`, `on linux`, and `on machine` branches are still parsed and type-checked.
2. **Adoption vs. ownership**: By default (`ownership = adopt`), Workstation adopts pre-existing packages and never uninstalls them when removed from `.ws`. Setting `ownership = own` lets Workstation prune packages it installed.
3. **Secrets stay in memory**: `secret.op("op://...")`, `secret.keychain(service, account)`, `secret.pass("...")`, and `secret.env("VAR")` resolve only in memory during `plan`/`build`/`status`, never write plaintext to `workstation.lock`, `state.json`, or backups, and enforce file mode `0o600`. Pass `--no-secrets` to inspect offline.
4. **Structured file merges**: `file json` and `file toml` support `if_exists = merge`, `defaults = { ... }` (seeded once if absent), and `delete_keys = [...]` so machine-local preferences survive builds.
5. **Recovery snapshots**: Every `build` writes a recovery snapshot before mutating files. Inspect with `workstation history` and restore with `workstation rollback <run-id> --apply`.

## Generating `TOOLS.md` for agents

Declare `agent_tools` in `.ws` to render a deterministic, per-machine `TOOLS.md` inventory of local CLI wrappers, custom tools, managed packages, services, MCP servers, editor extensions, and tasks across all agent directories:

```ws
agent_tools "default" {
  clients = [agents, codex, claude_code, gemini, antigravity, opencode, grok]
  title   = "Workstation Tools"
  notes   = {
    "agent-python" = "Standalone uv environment for image, PDF, and spreadsheet scripts."
    "ripwire"      = "Fast caller lookup and candidate test discovery."
  }
}
```

Preview the generated Markdown for any target platform/machine without writing files:

```sh
workstation tools --config workstation.ws
workstation tools --config workstation.ws --platform linux --machine cod
```

## Editing guidelines

- Use octal literals (`0o600`, `0o644`) for Unix `mode` fields — decimal modes are a static type error.
- Use `depends_on = [...]` (or typed handles via `let x = ...`) whenever a `provision`, service, or cask relies on an earlier package, tap, or file.
- Keep machine-local `workstation.lock` edits uncommitted when rolling out to remote hosts unless the user asks to commit lockfile updates.
- Verify real `.ws` edits with `workstation fmt --check` and `workstation check` across all supported platforms/machines before applying.

## References

- [references/dsl.md](references/dsl.md): `.ws` syntax, types, expressions, and all built-in resource blocks.
- [references/cli.md](references/cli.md): full CLI commands, flags, diagnostics, LSP, and VS Code/Zed extensions.
