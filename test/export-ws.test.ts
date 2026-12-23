import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { runCli } from "../src/cli/run.js";
import {
  customTool,
  exportWorkstationDsl,
  files,
  jsonc,
  launchAgent,
  provision,
  resolveConfig,
  shell,
  symlink,
  systemdService,
  task,
  tools,
  zsh,
} from "../src/index.js";

describe("exportWorkstationDsl", () => {
  it("exports resources, shells, provisions, tasks, aliases, and afterApply into valid .ws syntax", async () => {
    const context = {
      machine: "studio",
      hostname: "studio.local",
      platform: "darwin" as const,
      home: "/Users/dev",
      configDir: "/Users/dev/setup",
    };

    const resolved = await resolveConfig(
      {
        resources: [
          tools.mise({ node: "22.14.0", pnpm: "12.3.4" }),
          tools.brew(["git", "jq"]),
          tools.brewCask(["ghostty"], { greedy: true, force: true }),
          files.mise("~/.config/mise/config.toml", { node: "22.14.0", pnpm: "12.3.4" }),
          files.dotenv("~/setup/.env", { PORT: "3000", APP_ENV: "dev" }),
          files.json("~/.config/app/settings.json", { enabled: true, retries: 3, empty: null }),
          files.jsonc(
            "~/.config/app/settings.jsonc",
            jsonc.object([jsonc.comment("Shared"), jsonc.property("theme", "dark")]),
          ),
          files.inject("~/.bashrc.extra", '\nexport PATH="${HOME}/.local/bin:$PATH"\n', {
            start: "# BEGIN WS",
            end: "# END WS",
          }),
          zsh.zshrc([shell.export("EDITOR", "vi"), shell.alias("ll", "ls -lah")]),
          symlink("dotfiles/gitconfig", "~/.gitconfig"),
          launchAgent("dev.example.worker", { program: "bin/worker", runAtLoad: true, keepAlive: true }),
          provision("custom-tap", { type: "brew-tap", tap: "dovocode/tap" }),
          provision("finder-ext", {
            type: "macos-default",
            domain: "NSGlobalDomain",
            key: "AppleShowAllExtensions",
            value: true,
          }),
        ],
        tasks: {
          "app:test": task("pnpm", ["test"], { description: "Run tests", cwd: "app" }),
        },
        aliases: { t: "app:test" },
        afterApply: [task("echo", ["done"])],
      },
      context,
      "/Users/dev/setup/workstation.config.ts",
    );

    const ws = exportWorkstationDsl(resolved, { id: "studio-setup" });
    expect(ws).toContain('workstation "studio-setup" {');
    expect(ws).toContain("tools mise {");
    expect(ws).toContain('  node = "22.14.0"');
    expect(ws).toContain('tools brew ["git", "jq"]');
    expect(ws).toContain('tools brew_cask ["ghostty"] {');
    expect(ws).toContain('file mise "~/.config/mise/config.toml" {');
    expect(ws).toContain('file dotenv "~/setup/.env" {');
    expect(ws).toContain('file json "~/.config/app/settings.json" {');
    expect(ws).toContain('file jsonc "~/.config/app/settings.jsonc" {');
    expect(ws).toContain('file inject "~/.bashrc.extra" {');
    expect(ws).toContain('\\${HOME}/.local/bin:$PATH');
    expect(ws).toContain("shell zshrc {");
    expect(ws).toContain('symlink "dotfiles/gitconfig" -> "~/.gitconfig"');
    expect(ws).toContain('launch_agent "dev.example.worker" {');
    expect(ws).toContain('provision brew_tap "custom-tap" {');
    expect(ws).toContain('provision macos_default "finder-ext" {');
    expect(ws).toContain('task "app:test" {');
    expect(ws).toContain('alias t = "app:test"');
    expect(ws).toContain("after_apply {");
  });

  it("preserves mise env, trims trailing shell raw newline, and disambiguates reserved task names", async () => {
    const context = {
      machine: "studio",
      hostname: "studio.local",
      platform: "darwin" as const,
      home: "/Users/dev",
      configDir: "/Users/dev/setup",
    };

    const resolved = await resolveConfig(
      {
        resources: [
          {
            ...files.mise("~/.config/mise/config.toml", { node: "26.8.1" }),
            value: {
              tools: { node: "26.8.1" },
              env: { ANDROID_CLI_BIN: "/Users/dev/.local/bin/android" },
              settings: { experimental: true },
            },
          },
          zsh.zshrc([shell.export("EDITOR", "vi")]),
        ],
        tasks: {
          check: task("bash", ["scripts/check.sh"], { description: "Run checks" }),
        },
      },
      context,
      "/Users/dev/setup/workstation.config.ts",
    );

    const ws = exportWorkstationDsl(resolved);
    expect(ws).toContain('ANDROID_CLI_BIN = "/Users/dev/.local/bin/android"');
    expect(ws).toContain("raw \"export EDITOR='vi'\"");
    expect(ws).toContain('task "check-task" {');
    expect(ws).not.toContain('task "check" {');
  });

  it("exports systemd services, custom tools, and Linux/macOS provision variants", async () => {
    const dir = await mkdtemp(join(tmpdir(), "ws-export-linux-"));
    try {
      await mkdir(join(dir, "tools/demo"), { recursive: true });
      await writeFile(join(dir, "tools/demo/main.go"), "package main\n", "utf8");
      await writeFile(join(dir, "cfg.conf"), "key=1\n", "utf8");
      const context = {
        machine: "box",
        hostname: "box.local",
        platform: "linux" as const,
        home: "/home/dev",
        configDir: dir,
      };
      const resolved = await resolveConfig(
        {
          resources: [
            customTool("demo", { source: "tools/demo", target: "~/.local/bin/demo", build: { command: "go", args: ["build"] } }),
            systemdService("worker", {
              description: "Worker service",
              program: "/usr/bin/env",
              args: ["node", "server.js"],
              environment: { NODE_ENV: "production" },
              restart: "on-failure",
            }),
            provision("docker-repo", {
              type: "apt-repository",
              name: "docker",
              uri: "https://download.docker.com/linux/ubuntu",
              suite: "noble",
              components: ["stable"],
              architecture: "amd64",
              keyUrl: "https://download.docker.com/linux/ubuntu/gpg",
              keySha256: "0".repeat(64),
              conflicts: ["docker.io"],
            }),
            provision("copy-cfg", { type: "copy-file", source: "cfg.conf", target: "~/.cfg.conf", mode: 0o600, seed: true }),
            provision("user-linger", { type: "linger", user: "dev" }),
            provision("docker-group", { type: "group-member", user: "dev", group: "docker" }),
            provision("docker-svc", { type: "service", manager: "systemd", scope: "system", name: "docker.service" }),
            provision("check-demo", {
              type: "check",
              requiresFile: "~/.cfg.conf",
              restartOnChange: true,
              check: { command: "test", args: ["-f", "~/.cfg.conf"] },
              repair: [{ command: "true" }],
            }),
          ],
        },
        context,
        join(dir, "workstation.config.ts"),
      );

      const ws = exportWorkstationDsl(resolved, { includeStateFile: true });
      expect(ws).toContain('systemd_service "worker.service"');
      expect(ws).toContain("restart = on_failure");
      expect(ws).toContain('custom_tool "demo"');
      expect(ws).toContain('provision apt_repository "docker-repo"');
      expect(ws).toContain('provision copy_file "copy-cfg"');
      expect(ws).toContain('provision linger "user-linger"');
      expect(ws).toContain('provision group_member "docker-group"');
      expect(ws).toContain('provision service "docker-svc"');
      expect(ws).toContain('provision check "check-demo"');
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("writes a .ws file through the export-ws CLI command", async () => {
    const dir = await mkdtemp(join(tmpdir(), "ws-export-cli-"));
    try {
      const cfgPath = join(dir, "workstation.config.ts");
      const outPath = join(dir, "workstation.ws");
      await writeFile(cfgPath, `export default { resources: [] };\n`, "utf8");
      await runCli(["export-ws", "--config", cfgPath, "--machine", "box", "--id", "demo", "--output", outPath]);
      const content = await readFile(outPath, "utf8");
      expect(content).toContain('workstation "demo" {');
      await expect(runCli(["export-ws", "--config", cfgPath, "--output", outPath])).rejects.toThrow("Refusing to overwrite");
      await runCli(["export-ws", "--config", cfgPath, "--output", outPath, "--force", "--include-state-file"]);
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });
});
