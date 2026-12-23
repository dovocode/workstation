# Workstation DSL (`.ws`) Editor Support

This folder contains the TextMate grammar and language configuration for Workstation `.ws` files.

## Language Server (`workstation lsp`)

The Go `workstation` executable ships with a built-in Language Server Protocol server over stdio:

```sh
workstation lsp
```

Supported LSP features:

- Real-time compiler diagnostics across `.ws` imports
- Canonical formatting (`textDocument/formatting`)
- Document outline symbols (`textDocument/documentSymbol`)
- Hover docs for declarations, namespaces (`ctx.*`, `sh.*`, `docker.*`, `sbx.*`, `cua.*`), and local `let` bindings
- Context-aware completions
- Go to definition for `import`, `let`, and `alias` targets

## Editor configuration examples

### Neovim (`nvim-lspconfig` / `vim.lsp.config`)

```lua
vim.lsp.config("workstation", {
  cmd = { "workstation", "lsp" },
  filetypes = { "workstation" },
  root_markers = { "workstation.ws", ".git" },
})
vim.lsp.enable("workstation")
```

### Helix (`languages.toml`)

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

### VS Code

Copy or symlink `editors/vscode` into `~/.vscode/extensions/dovocode.workstation-dsl` for immediate `.ws` syntax highlighting and bracket/comment configuration.
