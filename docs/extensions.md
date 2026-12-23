# Modules, Extensions, and the Go SDK

Workstation's `.ws` language stays hermetic and pure by default, while giving
you three clean extensibility layers when you need reusable templates, custom
resource types, or programmatic control in Go.

---

## 1. Parameterized `.ws` Modules (`param` + `use`)

Extract reusable local or remote `.ws` profiles with typed parameters and
defaults. Unlike `import`, a module invoked with `use` can be instantiated
multiple times with different arguments.

**`./modules/service.ws`:**

```ws
param name: string
param port: int = 5432
param enable_tls: bool = false

file json "~/.config/services/${name}.json" {
  value = {
    name = name
    port = port
    tls  = enable_tls
  }
}
```

**`workstation.ws`:**

```ws
// Pass parameters directly
use "./modules/service.ws" {
  name = "postgres"
}

use "./modules/service.ws" on darwin {
  name       = "redis"
  port       = 6379
  enable_tls = true
}

// Or separate remote pin options from module parameters with `with { ... }`
use "github:dovocode/profiles/service.ws@v1.0.0" {
  sha256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  with {
    name = "api"
    port = 8080
  }
}
```

- Missing required parameters (`E2035`), unknown parameters (`E2036`), parameter
  type mismatches (`E2037`), and duplicate parameter declarations (`E2038`) are
  caught statically by `workstation check` and `workstation lsp`.
- Remote `use` targets follow the same rules as `import`: explicit `@ref` for
  `github:` URLs, content-addressed caching, and `workstation.lock` pinning.

---

## 2. Opt-In External Executable Extensions (`extension` + `ext`)

When you need custom resource types beyond built-in managers and provisioners,
declare an executable extension and use `ext <extension>.<type> "<name>"`.

```ws
extension "kv" {
  command = "./bin/workstation-ext-kv"
  args    = ["--stdio"]
  env     = { KV_DIR = "${ctx.home}/.local/share/kv" }
  sha256  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}

let greeting = ext kv.entry "greeting" {
  value = "hello"
}

file json "~/.config/after.json" {
  value      = { ready = true }
  depends_on = [greeting]
}
```

### Purity, Integrity, and LSP Caching

- `workstation check` never executes extension binaries by default; it validates
  against any locally cached schema in `~/.cache/workstation/extensions/`.
- Run `workstation check --verify-extensions` (or `workstation plan` /
  `workstation build`) to verify each extension's executable path and optional
  `sha256`, call `describe`, validate all `ext` resource fields against the
  returned schema, and update the local schema cache for offline LSP checks.
- `workstation doctor` checks every declared extension executable and `sha256`
  without executing it.
- Each `ext` resource gets canonical ID `ext:<extension>:<type>:<name>`,
  supports `override`, handle bindings (`let h = ext ...`), `depends_on`,
  ownership tracking in `state.json`, recovery snapshots, and automatic `remove`
  when removed from `workstation.ws`.

### Protocol v1 (JSON over stdin/stdout)

Workstation invokes the extension executable once per action, writes one JSON
request object to `stdin`, and reads one JSON response object from `stdout`
(maximum 4 MiB). Non-zero exit codes or a non-empty `"error"` field fail the
action.

**Request shape:**

```json
{
  "protocol": 1,
  "action": "describe | inspect | apply | remove",
  "extension": "kv",
  "type": "entry",
  "name": "greeting",
  "id": "ext:kv:entry:greeting",
  "properties": { "value": "hello" },
  "context": {
    "machine": "studio",
    "hostname": "studio.local",
    "platform": "darwin",
    "home": "/Users/dev",
    "configDir": "/Users/dev/setup"
  },
  "previous": {
    "properties": { "value": "old" },
    "installedHash": "h-123"
  }
}
```

**Responses by action:**

| Action | Response JSON |
| --- | --- |
| `describe` | `{"protocol":1,"name":"kv","version":"1.0.0","resources":{"entry":{"description":"...","fields":{"value":{"type":"string","required":true}}}}}` |
| `inspect` | `{"protocol":1,"present":true,"matches":true,"installedHash":"h-123","detail":"...","conflict":""}` |
| `apply` | `{"protocol":1,"changed":true,"installedHash":"h-123","detail":"..."}` |
| `remove` | `{"protocol":1,"removed":true}` |

Supported schema field types: `"string"`, `"int"`, `"bool"`, `"list"`, `"map"`,
`"any"`.

---

## 3. Embedded Go SDK (`pkg/workstation`)

Embed Workstation directly in Go tools, tests, or wrappers with full parity to
TypeScript's `createWorkstation(...)`, plus optional in-process Go extension
providers that require no external binary.

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/dovocode/workstation/pkg/workstation"
)

func main() {
	client, err := workstation.New(workstation.Options{
		ConfigPath: "./workstation.ws",
		OnAction: func(a workstation.Action) {
			fmt.Println(a.Type, a.ID)
		},
	})
	if err != nil {
		log.Fatal(err)
	}

	// Optionally register in-process Go extension providers:
	// client.RegisterProvider("myext", myProvider)

	ctx := context.Background()
	actions, err := client.Plan(ctx, workstation.PlanOptions{})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Planned %d action(s)\n", len(actions))

	if _, err := client.Build(ctx, workstation.BuildOptions{Frozen: true}); err != nil {
		log.Fatal(err)
	}
}
```

### Available `Client` Methods

- `Check(ctx)` — statically compiles and validates `.ws` (or inline `Source`), returning diagnostics without touching the host.
- `Configuration(ctx)` — returns the resolved `ResolvedConfig` IR.
- `Plan(ctx, PlanOptions)` — read-only plan without writing locks or state.
- `Build(ctx, BuildOptions)` — locks, manifests, and reconciles resources (`Frozen`, `NoRemove`, `RefreshRemote`).
- `Upgrade(ctx, ids...)` — refreshes package pins (and remote `.ws` pins when `ids` is empty) and reconciles.
- `UpdateLock(ctx, ids...)` — updates `workstation.lock` without installing packages.
- `Status(ctx)` / `Doctor(ctx)` / `History(ctx)` / `Rollback(ctx, snapshot, apply)` / `Task(ctx, name, args...)`.
- `RegisterProvider(name, provider)` — registers an in-process `workstation.Provider` (`Describe`, `Inspect`, `Apply`, `Remove`) used automatically by `Check`, `Plan`, `Build`, `Status`, and `Rollback`.
- `workstation.PackageCapabilityMap()` — returns the package backend capability table.
