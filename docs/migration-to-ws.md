# Migrating from `workstation.config.ts` to `workstation.ws`

The Go implementation replaces executable TypeScript configuration files with a
declarative, statically typed `.ws` configuration language (`workstation.ws`)
while preserving full feature parity across package managers, generated files,
shells, services, provisioning, managed VMs, mobile emulators, and tasks.

## 1. Export your existing TypeScript configuration

Run the bridge command from the TypeScript CLI in the directory containing your
`workstation.config.ts`:

```sh
workstation export-ws --output workstation.ws --id my-workstation
```

Options:

- `--output PATH` (or `-o PATH`): write `.ws` output to a file instead of stdout.
- `--id ID`: set a stable `workstation "<id>"` identity so moving your config
  directory later does not reset your state namespace.
- `--include-state-file`: preserve an explicit `state_file` setting from the TS config.
- `--force`: overwrite an existing `workstation.ws`.

> `export-ws` resolves `workstation.config.ts` for the current platform and machine.
> If your TypeScript config branches on `ctx.platform` or `ctx.machine`, re-group
> those platform-specific declarations inside `on darwin { ... }`, `on linux { ... }`,
> or `on machine "..." { ... }` blocks, or split them into `import "./macos.ws" on darwin`.

## 2. Build or install the Go CLI

Build a local binary from this repository (requires Go 1.24+):

```sh
go build -o ~/.local/bin/workstation ./cmd/workstation
```

Or run directly during migration with `go run ./cmd/workstation`.

## 3. Format and statically validate `workstation.ws`

```sh
workstation fmt --write workstation.ws
workstation check --config workstation.ws
```

`workstation check` parses, type-checks, and evaluates all branches (including
inactive `on darwin` / `on linux` / `on machine` guards) without running any
external commands or writing files. You can also validate another target platform:

```sh
workstation check --config workstation.ws --platform linux --machine server
```

## 4. Migrate existing state (optional)

If you already have a v1 state file from the TypeScript CLI and want the Go CLI
to preserve existing ownership and original-file backups under a new `workstation "<id>"`
header:

```sh
workstation migrate-state --config workstation.ws --from ~/.local/state/workstation/state.json
```

The Go CLI also reads existing v1 `state.json` files automatically when `state_file`
points to them, upgrading the schema to v2 on the next write.

## 5. Preview and apply

Inspect the reconciliation plan first without making changes:

```sh
workstation plan --config workstation.ws
workstation doctor --config workstation.ws
```

Once the plan matches your expectations, apply it:

```sh
workstation build --config workstation.ws
```

## 6. Editor support (`workstation lsp`)

The Go binary ships with a built-in Language Server Protocol server over stdio:

```sh
workstation lsp
```

It provides real-time diagnostics across imports, formatting, hover docs,
completions, document symbols, and go-to-definition for `import`, `let`, and
`alias` targets. See `editors/vscode/README.md` for
VS Code, Neovim, and Helix configuration.
