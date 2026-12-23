package compiler

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/dovocode/workstation/internal/extensions"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/remote"
)

func testCtx(plat ir.Platform, machine string) ir.Context {
	return ir.Context{
		Machine:   machine,
		Hostname:  machine + ".local",
		Platform:  plat,
		Home:      "/home/dev",
		ConfigDir: "/work",
	}
}

func TestFullParityDeveloperWorkstation(t *testing.T) {
	files := map[string]string{
		"/work/workstation.ws": `
workstation "developer-workstation" {
  managers {
    darwin = brew
    linux  = apt
  }

  package_ownership {
    mise = own
  }
}

import "./studio.ws" on machine "studio"

let versions: map[string, string] = {
  node = "26.8.1"
  pnpm = "12.3.4"
}

let mise_pkgs = tools mise versions
tools system ["git", "jq"]

let mise_cfg = file mise "~/.config/mise/config.toml" {
  tools = versions
}

symlink "dotfiles/gitconfig" -> "~/.gitconfig"

file dotenv "${ctx.config_dir}/examples/app/.env" {
  if_exists = merge
  mode      = 0o600
  values = {
    APP_ENV = "development"
    PORT    = "3000"
  }
}

file json "~/.config/app/settings.json" {
  value = {
    enabled   = true
    telemetry = null
    retries   = 3
  }
}

file jsonc "~/.config/app/settings.jsonc" {
  content = """
    // Shared preferences
    {
      "theme": "dark"
    }
  """
}

file inject "~/.bashrc.extra" {
  start   = "# BEGIN WORKSTATION"
  end     = "# END WORKSTATION"
  content = "\nexport FOO=bar\n"
}

custom_tool "hello" {
  source     = "tools/hello"
  target     = "~/.local/bin/hello"
  depends_on = [mise_pkgs.node, mise_cfg]
  build {
    command = "go"
    args    = ["build", "-o", "{output}", "{source}"]
  }
}

task "runtime:version" {
  description = "Print the globally selected Node version"
  command     = "mise"
  args        = ["--cd", ctx.home, "exec", "--", "node", "--version"]
}

task "app:test" {
  description = "Run tests"
  cwd         = "examples/app"
  command     = "mise"
  args        = ["exec", "--", "pnpm", "test"]
}

task "db:up" = docker.compose("demo", "compose.yml", up, description = "Start demo DB")
task "agent:run" = sbx.exec("sandbox-1", ["pytest"], description = "Run tests in sandbox")
task "ui:click" = cua.click("desktop-1", 100, 200, left)

alias t = "app:test"

after_apply {
  command = "echo"
  args    = ["done"]
}

on darwin {
  tools brew_cask ["ghostty"] {
    greedy = true
    force  = true
  }
  tools mas [497799835]

  provision brew_tap "custom-tap" {
    tap = "dovocode/tap"
  }

  provision macos_default "finder-ext" {
    domain = "NSGlobalDomain"
    key    = "AppleShowAllExtensions"
    value  = true
  }

  launch_agent "dev.example.worker" {
    program     = "bin/worker"
    run_at_load = true
    keep_alive  = true
  }

  shell zshrc {
    setopt ["HIST_IGNORE_DUPS"]
    prepend_path [sh.home(".local/bin")]
    if command_exists("mise") {
      eval "mise" ["activate", "zsh"]
    }
    export EDITOR = "vi"
    alias ll = "ls -lah"
  }
}

on linux {
  tools flatpak ["org.mozilla.firefox"] {
    scope  = user
    remote = "flathub"
    branch = "stable"
  }

  systemd_service "example" {
    scope     = user
    program   = "/usr/local/bin/example"
    restart   = on_failure
    wanted_by = "default.target"
  }

  shell bashrc {
    prepend_path [sh.home(".local/bin")]
    if command_exists("mise") && !empty(sh.var("HOME")) {
      eval "mise" ["activate", "bash"]
    }
    export EDITOR = "vi"
  }
}
`,
		"/work/studio.ws": `
tools mise {
  go = "1.24"
}
`,
	}

	// Compile for macOS + studio
	res := CompileMemory(files, "/work/workstation.ws", testCtx(ir.PlatformDarwin, "studio"))
	if res.Bag.HasErrors() {
		t.Fatalf("unexpected darwin compile errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}
	if res.Config.ID != "developer-workstation" {
		t.Fatalf("ID = %q, want developer-workstation", res.Config.ID)
	}
	ids := map[string]ir.Resource{}
	for _, r := range res.Config.Resources {
		ids[ir.ResourceID(r)] = r
	}
	for _, expected := range []string{
		"package:mise:node",
		"package:mise:pnpm",
		"package:mise:go",
		"package:brew:git",
		"package:brew-cask:ghostty",
		"package:mas:497799835",
		"file:/home/dev/.config/mise/config.toml",
		"file:/home/dev/.gitconfig",
		"file:/work/examples/app/.env",
		"file:/home/dev/.local/bin/hello",
		"file:/home/dev/.zshrc",
		"launch-agent:dev.example.worker",
		"provision:custom-tap",
		"provision:finder-ext",
	} {
		if _, ok := ids[expected]; !ok {
			t.Errorf("missing expected darwin resource %q", expected)
		}
	}
	if _, ok := ids["systemd-service:user:example.service"]; ok {
		t.Error("linux systemd_service leaked into darwin build")
	}
	if hello := ids["file:/home/dev/.local/bin/hello"]; len(hello.DependsOn) != 2 ||
		hello.DependsOn[0] != "package:mise:node" || hello.DependsOn[1] != "file:/home/dev/.config/mise/config.toml" {
		t.Fatalf("unexpected custom_tool dependsOn: %#v", hello.DependsOn)
	}
	if res.Config.Tasks["db:up"].Command != "docker" {
		t.Fatalf("expected docker compose task, got %#v", res.Config.Tasks["db:up"])
	}
	uiClick := res.Config.Tasks["ui:click"]
	if uiClick.Command != "python3" || len(uiClick.Args) != 5 || uiClick.Args[0] != "-c" || !strings.Contains(uiClick.Args[1], "Sandbox.connect(name, local=True)") {
		t.Fatalf("expected real cua computer script, got %#v", uiClick)
	}
	if res.Config.Aliases["t"] != "app:test" {
		t.Fatalf("expected alias t -> app:test, got %#v", res.Config.Aliases)
	}

	// Compile the exact same config for Linux + laptop (studio.ws inactive)
	resLinux := CompileMemory(files, "/work/workstation.ws", testCtx(ir.PlatformLinux, "laptop"))
	if resLinux.Bag.HasErrors() {
		t.Fatalf("unexpected linux compile errors:\n%s", resLinux.Bag.FormatPretty(resLinux.Sources))
	}
	linuxIDs := map[string]bool{}
	for _, r := range resLinux.Config.Resources {
		linuxIDs[ir.ResourceID(r)] = true
	}
	if !linuxIDs["package:apt:git"] || !linuxIDs["systemd-service:user:example.service"] || !linuxIDs["package:flatpak:user:org.mozilla.firefox:stable"] {
		t.Fatalf("missing expected linux resources: %#v", linuxIDs)
	}
	if linuxIDs["package:mise:go"] {
		t.Error("studio-only package leaked into laptop build")
	}
}

func TestHigherLevelVMAndMobileModulesParity(t *testing.T) {
	sha := strings.Repeat("a", 64)
	src := `
on darwin {
  lima "dev" {
    cpus       = 4
    memory_gib = 8
    user_home  = "/home/dev"
    image {
      url          = "https://example.com/ubuntu.img"
      sha256       = "` + sha + `"
      architecture = aarch64
    }
    data_disk {
      path     = "/Users/dev/data.raw"
      size_gib = 16
      storage {
        mount_point = "/srv/data"
        filesystem  = xfs
        vdo {
          compression      = lz4
          deduplication    = true
          logical_size_gib = 32
        }
      }
    }
  }

  ios_simulator "iphone" {
    runtime                  = "com.apple.CoreSimulator.SimRuntime.iOS-18-0"
    device_type              = "com.apple.CoreSimulator.SimDeviceType.iPhone-16"
    download_runtime_version = "18.0"
  }
}

android_emulator "pixel" {
  system_image = "system-images;android-35;google_apis;arm64-v8a"
  device       = "pixel_7"
  port         = 5556
}

microvm "sandbox" {
  backend      = auto
  architecture = aarch64
  cpus         = 2
  memory_mib   = 2048
  guest {
    config = "workstation \"guest\" {}"
    workstation {
      url    = "https://example.com/workstation-linux-arm64"
      sha256 = "` + sha + `"
    }
  }
  microsandbox {
    image = "ghcr.io/example/dev@sha256:` + sha + `"
  }
  firecracker {
    subnet = "10.200.0.0/30"
    kernel {
      url    = "https://example.com/vmlinux"
      sha256 = "` + sha + `"
    }
    rootfs {
      url    = "https://example.com/rootfs.ext4"
      sha256 = "` + sha + `"
    }
    binary {
      url    = "https://example.com/firecracker.tgz"
      sha256 = "` + sha + `"
      member = "release/firecracker"
    }
  }
}

let cli_pkg = tools mise { "npm:@example/cli" = "1.0.0" }
npm_health "check-cli" {
  tool       = "npm:@example/cli"
  package    = "@example/cli"
  executable = "example-cli"
  depends_on = [cli_pkg]
}
`
	resDarwin := CompileMemory(map[string]string{"/work/workstation.ws": src}, "/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"))
	if resDarwin.Bag.HasErrors() {
		t.Fatalf("unexpected darwin module errors:\n%s", resDarwin.Bag.FormatPretty(resDarwin.Sources))
	}
	if task, ok := resDarwin.Config.Tasks["dev:up"]; !ok || task.Command != "workstation" || len(task.Args) != 4 || task.Args[0] != "_runtime" || task.Args[1] != "lima" || task.Args[3] != "up" {
		t.Fatalf("unexpected lima task dev:up: %#v", task)
	}
	if task, ok := resDarwin.Config.Tasks["iphone:up"]; !ok || task.Command != "workstation" || len(task.Args) != 4 || task.Args[0] != "_runtime" || task.Args[1] != "mobile" || task.Args[3] != "up" {
		t.Fatalf("unexpected ios_simulator task iphone:up: %#v", task)
	}
	if task, ok := resDarwin.Config.Tasks["pixel:up"]; !ok || task.Command != "workstation" || len(task.Args) != 4 || task.Args[0] != "_runtime" || task.Args[1] != "mobile" || task.Args[3] != "up" {
		t.Fatalf("unexpected android_emulator task pixel:up: %#v", task)
	}
	// On macOS, microvm auto selects microsandbox
	foundMSB := false
	foundNPMHealth := false
	for _, r := range resDarwin.Config.Resources {
		if ir.ResourceID(r) == "provision:microsandbox-sandbox" {
			foundMSB = true
			if r.Operation == nil || r.Operation.Check == nil || r.Operation.Check.Command != "workstation" || r.Operation.Check.Args[1] != "microsandbox" {
				t.Fatalf("unexpected microsandbox check command: %#v", r.Operation)
			}
		}
		if ir.ResourceID(r) == "provision:check-cli" {
			foundNPMHealth = true
			if r.Operation == nil || r.Operation.Check == nil || !strings.Contains(r.Operation.Check.Args[7], "createRequire") {
				t.Fatalf("expected real npm_health script, got %#v", r.Operation)
			}
		}
	}
	if !foundMSB {
		t.Fatal("expected microvm auto on darwin to emit provision:microsandbox-sandbox")
	}
	if !foundNPMHealth {
		t.Fatal("expected npm_health provision:check-cli")
	}

	// On Linux, microvm auto selects firecracker and emits firecracker-host-native prerequisite
	resLinux := CompileMemory(map[string]string{"/work/workstation.ws": src}, "/work/workstation.ws", testCtx(ir.PlatformLinux, "box"))
	if resLinux.Bag.HasErrors() {
		t.Fatalf("unexpected linux module errors:\n%s", resLinux.Bag.FormatPretty(resLinux.Sources))
	}
	foundFC := false
	foundFCHost := false
	for _, r := range resLinux.Config.Resources {
		if ir.ResourceID(r) == "provision:firecracker-host-native" {
			foundFCHost = true
		}
		if ir.ResourceID(r) == "provision:firecracker-sandbox" {
			foundFC = true
			if len(r.DependsOn) != 1 || r.DependsOn[0] != "provision:firecracker-host-native" {
				t.Fatalf("expected firecracker-sandbox to depend on provision:firecracker-host-native, got %#v", r.DependsOn)
			}
			if r.Operation == nil || r.Operation.Check == nil || r.Operation.Check.Command != "sudo" || !strings.Contains(r.Operation.Check.Args[3], "workstation-firecracker-sandbox.service") {
				t.Fatalf("expected real firecracker host command, got %#v", r.Operation)
			}
		}
	}
	if !foundFC || !foundFCHost {
		t.Fatalf("expected firecracker-sandbox (%v) and firecracker-host-native (%v)", foundFC, foundFCHost)
	}
}

func TestStaticTypeSafetyRejectsInvalidConfigs(t *testing.T) {
	sha := strings.Repeat("a", 64)
	cases := []struct {
		name     string
		files    map[string]string
		platform ir.Platform
		wantCode string
	}{
		{
			name:     "decimal mode instead of octal",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
file dotenv "~/.env" {
  mode = 600
  values = { A = "1" }
}
`},
			wantCode: "E2093",
		},
		{
			name:     "invalid octal digit",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
file dotenv "~/.env" {
  mode = 0o899
  values = { A = "1" }
}
`},
			wantCode: "E0002",
		},
		{
			name:     "null inside TOML file",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
file toml "~/.config/app.toml" {
  value = { empty = null }
}
`},
			wantCode: "E2063",
		},
		{
			name:     "merge policy on unsupported file format",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
file yaml "~/.config/app.yaml" {
  if_exists = merge
  value = { a = 1 }
}
`},
			wantCode: "E2062",
		},
		{
			name:     "greedy option on brew formula",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
tools brew ["jq"] { greedy = true }
`},
			wantCode: "E2052",
		},
		{
			name:     "version map on non-mise manager",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
tools brew { jq = "1.7" }
`},
			wantCode: "E2054",
		},
		{
			name:     "mise file references undeclared tool",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
tools mise { node = "lts" }
file mise "~/.config/mise/config.toml" {
  tools = { node = "lts", go = "1.24" }
}
`},
			wantCode: "E2040",
		},
		{
			name:     "setopt inside bashrc",
			platform: ir.PlatformLinux,
			files: map[string]string{"/work/workstation.ws": `
shell bashrc {
  setopt ["HIST_IGNORE_DUPS"]
}
`},
			wantCode: "E2074",
		},
		{
			name:     "keep_path_first inside POSIX profile",
			platform: ir.PlatformLinux,
			files: map[string]string{"/work/workstation.ws": `
shell profile {
  keep_path_first [sh.home(".local/bin")]
}
`},
			wantCode: "E2074",
		},
		{
			name:     "launch_agent inside on linux",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
on linux {
  launch_agent "dev.example.worker" {
    program = "/usr/bin/worker"
  }
}
`},
			wantCode: "E2011",
		},
		{
			name:     "duplicate resource without override",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
file json "~/.config/app.json" { value = { theme = "light" } }
file json "~/.config/app.json" { value = { theme = "dark" } }
`},
			wantCode: "E2030",
		},
		{
			name:     "dependency cycle",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
file json "~/.a.json" {
  value = { a = 1 }
  depends_on = ["file:/home/dev/.b.json"]
}
file json "~/.b.json" {
  value = { b = 2 }
  depends_on = ["file:/home/dev/.a.json"]
}
`},
			wantCode: "E2042",
		},
		{
			name:     "alias to unknown task",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
alias t = "missing"
`},
			wantCode: "E2044",
		},
		{
			name:     "alias cycle",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
alias a = "b"
alias b = "a"
`},
			wantCode: "E2045",
		},
		{
			name:     "import cycle",
			platform: ir.PlatformDarwin,
			files: map[string]string{
				"/work/workstation.ws": `import "./b.ws"`,
				"/work/b.ws":           `import "./workstation.ws"`,
			},
			wantCode: "E2002",
		},
		{
			name:     "let explicit type annotation mismatch",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
let versions: map[string, string] = { node = 26 }
`},
			wantCode: "E2009",
		},
		{
			name:     "lima btrfs with VDO rejected",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
on darwin {
  lima "dev" {
    image {
      url          = "https://example.com/ubuntu.img"
      sha256       = "` + sha + `"
      architecture = aarch64
    }
    data_disk {
      path     = "/Users/dev/data.raw"
      size_gib = 16
      storage {
        mount_point = "/srv/data"
        filesystem  = btrfs
        vdo { compression = lz4 }
      }
    }
  }
}
`},
			wantCode: "E2112",
		},
		{
			name:     "firecracker unaligned subnet rejected",
			platform: ir.PlatformLinux,
			files: map[string]string{"/work/workstation.ws": `
firecracker "dev" {
  architecture = x86_64
  subnet       = "10.200.0.1/30"
  kernel { url = "https://example.com/k", sha256 = "` + sha + `" }
  rootfs { url = "https://example.com/r", sha256 = "` + sha + `" }
  binary { url = "https://example.com/b", sha256 = "` + sha + `" }
  guest {
    config = "workstation \"g\" {}"
    workstation { url = "https://example.com/w", sha256 = "` + sha + `" }
  }
}
`},
			wantCode: "E2114",
		},
		{
			name:     "android odd console port rejected",
			platform: ir.PlatformDarwin,
			files: map[string]string{"/work/workstation.ws": `
android_emulator "pixel" {
  system_image = "system-images;android-35;google_apis;arm64-v8a"
  device       = "pixel_7"
  port         = 5555
}
`},
			wantCode: "E2118",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := CompileMemory(tc.files, "/work/workstation.ws", testCtx(tc.platform, "dev"))
			if !res.Bag.HasErrors() {
				t.Fatalf("expected error %s, but compilation succeeded", tc.wantCode)
			}
			found := false
			for _, d := range res.Bag.Items {
				if d.Code == tc.wantCode {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected diagnostic code %s, got:\n%s", tc.wantCode, res.Bag.FormatPretty(res.Sources))
			}
		})
	}
}

func TestExplicitOverrideSucceeds(t *testing.T) {
	src := `
file json "~/.config/app.json" { value = { theme = "light" } }
override file json "~/.config/app.json" { value = { theme = "dark" } }
`
	res := CompileMemory(map[string]string{"/work/workstation.ws": src}, "/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"))
	if res.Bag.HasErrors() {
		t.Fatalf("unexpected errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}
	if len(res.Config.Resources) != 1 {
		t.Fatalf("expected 1 overridden resource, got %d", len(res.Config.Resources))
	}
	m, ok := res.Config.Resources[0].Value.(map[string]any)
	if !ok || m["theme"] != "dark" {
		t.Fatalf("expected overridden theme=dark, got %#v", res.Config.Resources[0].Value)
	}
}

func TestRemoteImportsAndEntryPoint(t *testing.T) {
	childSrc := `tools brew ["jq"]` + "\n"
	baseSrc := `import "./child.ws"` + "\n" + `tools brew ["git"]` + "\n"
	sum := sha256.Sum256([]byte(baseSrc))
	baseHash := hex.EncodeToString(sum[:])

	remoteMap := map[string]string{
		"github:org/repo/profiles/base.ws@v1.0.0":  baseSrc,
		"github:org/repo/profiles/child.ws@v1.0.0": childSrc,
	}
	readRemote := func(uri, expectedSHA256 string) ([]byte, remote.Record, error) {
		body, ok := remoteMap[uri]
		if !ok {
			return nil, remote.Record{}, fmt.Errorf("not found: %s", uri)
		}
		h := sha256.Sum256([]byte(body))
		hx := hex.EncodeToString(h[:])
		if expectedSHA256 != "" && expectedSHA256 != hx {
			return nil, remote.Record{}, fmt.Errorf("sha256 mismatch")
		}
		return []byte(body), remote.Record{URI: uri, SHA256: hx}, nil
	}

	// 1. Local entry importing a pinned github: remote file that itself imports a relative remote sibling.
	localSrc := fmt.Sprintf(`
workstation "remote-demo" {
  managers { darwin = brew }
}
import "github:org/repo/profiles/base.ws@v1.0.0" {
  sha256 = %q
}
`, baseHash)

	res := CompileFile("/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"), Options{
		ReadFile: func(p string) ([]byte, error) {
			return []byte(localSrc), nil
		},
		ReadRemote: readRemote,
	})
	if res.Bag.HasErrors() {
		t.Fatalf("unexpected errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}
	if len(res.Config.Resources) != 2 {
		t.Fatalf("expected 2 resources from nested remote imports, got %d", len(res.Config.Resources))
	}
	if len(res.Config.RemoteFiles) != 2 {
		t.Fatalf("expected 2 tracked remote files, got %+v", res.Config.RemoteFiles)
	}

	// 2. Remote entry point directly.
	resEntry := CompileFile("github:org/repo/profiles/base.ws@v1.0.0", testCtx(ir.PlatformDarwin, "mac"), Options{
		ReadRemote:  readRemote,
		EntrySHA256: baseHash,
	})
	if resEntry.Bag.HasErrors() {
		t.Fatalf("remote entry point failed:\n%s", resEntry.Bag.FormatPretty(resEntry.Sources))
	}
	if len(resEntry.Config.Resources) != 2 {
		t.Fatalf("expected 2 resources from remote entry, got %d", len(resEntry.Config.Resources))
	}

	// 3. Remote file attempting to import a local filesystem path fails closed.
	remoteMap["github:org/repo/profiles/evil.ws@v1.0.0"] = `import "/etc/passwd"` + "\n"
	resEvil := CompileFile("github:org/repo/profiles/evil.ws@v1.0.0", testCtx(ir.PlatformDarwin, "mac"), Options{
		ReadRemote: readRemote,
	})
	if !resEvil.Bag.HasErrors() {
		t.Fatal("expected remote file importing local path to fail")
	}

	// 4. GitHub import without explicit @ref fails statically.
	resNoRef := CompileMemory(map[string]string{
		"/work/workstation.ws": `import "github:org/repo/profiles/base.ws"`,
	}, "/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"))
	if !resNoRef.Bag.HasErrors() {
		t.Fatal("expected github import without @ref to fail")
	}
}

func TestParameterizedModulesParamAndUse(t *testing.T) {
	serviceMod := `param name: string
param port: int = 5432
param enable_tls: bool = false

file json "~/.config/services/${name}.json" {
  value = {
    name = name
    port = port
    tls  = enable_tls
  }
}
`
	sum := sha256.Sum256([]byte(serviceMod))
	modHash := hex.EncodeToString(sum[:])

	// 1. Multiple independent instantiations of the same local module + remote pinned `use ... { sha256, with { ... } }`
	mainSrc := fmt.Sprintf(`workstation "mods" {}

use "./service.ws" {
  name = "pg"
}

use "./service.ws" {
  name       = "redis"
  port       = 6379
  enable_tls = true
}

use "github:org/repo/service.ws@v1.0.0" {
  sha256 = %q
  with {
    name = "remote-api"
    port = 8080
  }
}
`, modHash)

	res := CompileFile("/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"), Options{
		ReadFile: func(p string) ([]byte, error) {
			switch p {
			case "/work/workstation.ws":
				return []byte(mainSrc), nil
			case "/work/service.ws":
				return []byte(serviceMod), nil
			default:
				return nil, fmt.Errorf("not found: %s", p)
			}
		},
		ReadRemote: func(uri, expectedSHA256 string) ([]byte, remote.Record, error) {
			if uri != "github:org/repo/service.ws@v1.0.0" {
				return nil, remote.Record{}, fmt.Errorf("unexpected uri %s", uri)
			}
			if expectedSHA256 != "" && expectedSHA256 != modHash {
				return nil, remote.Record{}, fmt.Errorf("sha256 mismatch")
			}
			return []byte(serviceMod), remote.Record{URI: uri, SHA256: modHash}, nil
		},
	})
	if res.Bag.HasErrors() {
		t.Fatalf("unexpected errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}
	if len(res.Config.Resources) != 3 {
		t.Fatalf("expected 3 resources from 3 module instantiations, got %d", len(res.Config.Resources))
	}
	byID := map[string]map[string]any{}
	for _, r := range res.Config.Resources {
		m, _ := r.Value.(map[string]any)
		byID[ir.ResourceID(r)] = m
	}
	if byID["file:/home/dev/.config/services/pg.json"]["port"] != int64(5432) {
		t.Fatalf("expected default port 5432 for pg, got %#v", byID["file:/home/dev/.config/services/pg.json"])
	}
	if byID["file:/home/dev/.config/services/redis.json"]["tls"] != true {
		t.Fatalf("expected tls=true for redis, got %#v", byID["file:/home/dev/.config/services/redis.json"])
	}
	if byID["file:/home/dev/.config/services/remote-api.json"]["port"] != int64(8080) {
		t.Fatalf("expected port 8080 for remote-api, got %#v", byID["file:/home/dev/.config/services/remote-api.json"])
	}

	// 2. Static parameter diagnostics (E2035 missing required, E2036 unknown param, E2037 type mismatch, E2038 duplicate param)
	errCases := []struct {
		name     string
		files    map[string]string
		wantCode string
	}{
		{
			name: "missing required param",
			files: map[string]string{
				"/work/workstation.ws": `use "./service.ws" { port = 1234 }`,
				"/work/service.ws":     serviceMod,
			},
			wantCode: "E2035",
		},
		{
			name: "unknown param passed",
			files: map[string]string{
				"/work/workstation.ws": `use "./service.ws" { name = "ok", bogus = 1 }`,
				"/work/service.ws":     serviceMod,
			},
			wantCode: "E2036",
		},
		{
			name: "param type mismatch",
			files: map[string]string{
				"/work/workstation.ws": `use "./service.ws" { name = "ok", port = "not-int" }`,
				"/work/service.ws":     serviceMod,
			},
			wantCode: "E2037",
		},
		{
			name: "duplicate param declaration",
			files: map[string]string{
				"/work/workstation.ws": `use "./dup.ws" { name = "ok" }`,
				"/work/dup.ws":         "param name: string\nparam name: string\n",
			},
			wantCode: "E2038",
		},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			r := CompileMemory(tc.files, "/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"))
			if !r.Bag.HasErrors() {
				t.Fatalf("expected %s, got no errors", tc.wantCode)
			}
			found := false
			for _, d := range r.Bag.Items {
				if d.Code == tc.wantCode {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected %s, got:\n%s", tc.wantCode, r.Bag.FormatPretty(r.Sources))
			}
		})
	}
}

func TestExtensionsDeclarationHandleAndSchemaValidation(t *testing.T) {
	schemas := map[string]extensions.Schema{
		"acme": {
			Protocol: extensions.ProtocolVersion,
			Name:     "acme",
			Resources: map[string]extensions.ResourceSchema{
				"widget": {
					Fields: map[string]extensions.FieldSchema{
						"title": {Type: "string", Required: true},
						"count": {Type: "int"},
					},
				},
			},
		},
	}

	validSrc := `workstation "ext-demo" {}

extension "acme" {
  command = "./bin/acme-ext"
  args    = ["--mode", "stdio"]
  env     = { ACME_ENV = "dev" }
}

let w = ext acme.widget "primary" {
  title = "alpha"
  count = 2
}

file json "~/.config/after-widget.json" {
  value      = { ok = true }
  depends_on = [w]
}
`
	res := CompileFile("/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"), Options{
		ReadFile:         func(string) ([]byte, error) { return []byte(validSrc), nil },
		ExtensionSchemas: schemas,
	})
	if res.Bag.HasErrors() {
		t.Fatalf("unexpected extension compile errors:\n%s", res.Bag.FormatPretty(res.Sources))
	}
	if len(res.Config.Extensions) != 1 || res.Config.Extensions["acme"].Command != "/work/bin/acme-ext" {
		t.Fatalf("unexpected resolved extension spec: %+v", res.Config.Extensions)
	}
	if len(res.Config.Resources) != 2 {
		t.Fatalf("expected 2 resources, got %d", len(res.Config.Resources))
	}
	if res.Config.Resources[0].Kind != ir.KindExtension || ir.ResourceID(res.Config.Resources[0]) != "ext:acme:widget:primary" {
		t.Fatalf("unexpected ext resource: %+v", res.Config.Resources[0])
	}
	if len(res.Config.Resources[1].DependsOn) != 1 || res.Config.Resources[1].DependsOn[0] != "ext:acme:widget:primary" {
		t.Fatalf("expected file to depend on ext handle, got %+v", res.Config.Resources[1].DependsOn)
	}

	// Undeclared extension fails with E2080
	resUndeclared := CompileMemory(map[string]string{
		"/work/workstation.ws": `ext missing.widget "w1" { title = "hi" }`,
	}, "/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"))
	if !resUndeclared.Bag.HasErrors() || resUndeclared.Bag.Items[0].Code != "E2080" {
		t.Fatalf("expected E2080 for undeclared extension, got:\n%s", resUndeclared.Bag.FormatPretty(resUndeclared.Sources))
	}

	// Invalid field type caught statically against schema (E2081)
	resBadField := CompileFile("/work/workstation.ws", testCtx(ir.PlatformDarwin, "mac"), Options{
		ReadFile: func(string) ([]byte, error) {
			return []byte(`extension "acme" { command = "acme-ext" }
ext acme.widget "bad" {
  count = "wrong"
  extra = true
}
`), nil
		},
		ExtensionSchemas: schemas,
	})
	if !resBadField.Bag.HasErrors() {
		t.Fatal("expected E2081 schema validation errors")
	}
	e2081Count := 0
	for _, d := range resBadField.Bag.Items {
		if d.Code == "E2081" {
			e2081Count++
		}
	}
	if e2081Count != 3 {
		t.Fatalf("expected 3 E2081 errors (missing title, wrong count type, unknown extra), got %d:\n%s", e2081Count, resBadField.Bag.FormatPretty(resBadField.Sources))
	}
}
