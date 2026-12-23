# Workstation DSL (`.ws`) for VS Code

Syntax highlighting, bracket/comment configuration, and Language Server Protocol (`workstation lsp`) integration for Workstation `.ws` configuration files.

## Features

- TextMate syntax highlighting (`source.workstation`) and language configuration for `.ws` files
- Built-in LSP client launching `workstation lsp` over stdio:
  - Real-time compiler diagnostics across `.ws` imports
  - Canonical formatting (`workstation fmt`)
  - Document outline symbols
  - Hover docs for declarations, namespaces (`ctx.*`, `sh.*`, `docker.*`, `sbx.*`, `cua.*`), and local `let` bindings
  - Context-aware completions
  - Go to definition for `import`, `let`, and `alias` targets
- Automatic binary discovery (`workstation.executablePath` -> `PATH` -> `~/.local/bin/workstation`, `/opt/homebrew/bin/workstation`, `/usr/local/bin/workstation`)
- Commands:
  - `Workstation: Restart Language Server`
  - `Workstation: Show Language Server Output`

## Install

### From a GitHub Release `.vsix`

Download `workstation-dsl-<version>.vsix` from the latest [GitHub Release](https://github.com/dovocode/workstation/releases) and install it:

```sh
code --install-extension workstation-dsl-0.8.7.vsix
```

(Works identically with Cursor, Windsurf, and VSCodium via `cursor --install-extension` / `codium --install-extension`.)

### Build and package locally

```sh
cd editors/vscode
pnpm install
pnpm test
NODE_ENV=production pnpm run package
code --install-extension workstation-dsl-*.vsix
```

## Settings

| Setting | Default | Description |
| --- | --- | --- |
| `workstation.executablePath` | `"workstation"` | Path to the `workstation` CLI binary (supports `~/`). |
| `workstation.serverArgs` | `["lsp"]` | Arguments passed to the `workstation` binary. |
| `workstation.trace.server` | `"off"` | LSP message trace verbosity (`off`, `messages`, `verbose`). |

## Other editors

- **Zed**: See [editors/zed/README.md](../zed/README.md) (uses the Tree-sitter grammar in [editors/tree-sitter-workstation](../tree-sitter-workstation)).
- **Neovim (`vim.lsp.config`)**:

```lua
vim.lsp.config("workstation", {
  cmd = { "workstation", "lsp" },
  filetypes = { "workstation" },
  root_markers = { "workstation.ws", ".git" },
})
vim.lsp.enable("workstation")
```

- **Helix (`languages.toml`)**:

```toml
[[language]]
name = "workstation"
scope = "source.workstation"
file-types = ["ws"]
language-servers = ["workstation-lsp"]

[language-server.workstation-lsp]
command = "workstation"
args = ["lsp"]
```
