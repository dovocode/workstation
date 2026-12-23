# Workstation DSL Extension for Zed

Syntax highlighting (Tree-sitter), bracket matching, indentation, outline, and Language Server Protocol (`workstation lsp`) support for Workstation `.ws` configuration files in [Zed](https://zed.dev/).

## Features

- Tree-sitter grammar and queries (`highlights.scm`, `brackets.scm`, `indents.scm`, `outline.scm`) for `.ws` files
- Automatic `workstation lsp` integration:
  - Uses `lsp.workstation.binary.path` from Zed settings when configured
  - Otherwise discovers `workstation` on your shell `PATH`
  - Falls back to downloading the matching prebuilt binary from `dovocode/workstation` GitHub Releases on macOS and Linux
- Real-time diagnostics across `.ws` imports, formatting, hover docs, completions, document symbols, and go-to-definition

## Install as a Dev Extension

1. Ensure Rust is installed via `rustup` with the `wasm32-wasip2` target (`rustup target add wasm32-wasip2`).
2. Open Zed and run the **zed: install dev extension** command (or open the Extensions view and click **Install Dev Extension**).
3. Select this `editors/zed` directory.

## Zed Settings

Optional configuration in `~/.config/zed/settings.json`:

```json
{
  "languages": {
    "Workstation": {
      "format_on_save": "on",
      "tab_size": 2
    }
  },
  "lsp": {
    "workstation": {
      "binary": {
        "path": "/Users/you/.local/bin/workstation",
        "arguments": ["lsp"]
      }
    }
  }
}
```

## Development

```sh
cd editors/zed
cargo test
cargo build --target wasm32-wasip2 --release
```
