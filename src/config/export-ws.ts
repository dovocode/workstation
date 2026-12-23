import { relative } from "node:path";
import type {
  CommandSpec,
  ConfigValue,
  CustomToolResource,
  GeneratedFileResource,
  LaunchAgentResource,
  PackageResource,
  ResolvedConfig,
  ResolvedResource,
  SymlinkResource,
  SystemdServiceResource,
  TaskDefinition,
} from "../api/types.js";
import type { ProvisionResource } from "../api/provision.js";

/** Options controlling `.ws` DSL export from a resolved TypeScript configuration. */
export interface ExportWsOptions {
  /** Optional explicit workstation ID to write in the `workstation "<id>"` header. */
  readonly id?: string;
  /** Preserve the resolved `stateFile` explicitly inside the workstation header. */
  readonly includeStateFile?: boolean;
}

const IDENT_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;

/** Built-in CLI commands reserved by the Go Workstation CLI. */
const RESERVED_WS_COMMANDS = new Set([
  "build",
  "plan",
  "upgrade",
  "init",
  "update",
  "check",
  "fmt",
  "lsp",
  "migrate-state",
  "status",
  "doctor",
  "history",
  "rollback",
  "lock",
  "help",
]);

const SHELL_TARGETS: Readonly<Record<string, string>> = {
  "~/.zshenv": "zshenv",
  "~/.zprofile": "zprofile",
  "~/.zshrc": "zshrc",
  "~/.bashrc": "bashrc",
  "~/.bash_profile": "bash_profile",
  "~/.profile": "profile",
};

/** Render a resolved TypeScript configuration into canonical, statically checkable `.ws` DSL source. */
export function exportWorkstationDsl(config: ResolvedConfig, options: ExportWsOptions = {}): string {
  const sections: string[] = [];
  sections.push(
    `// Exported from workstation.config.ts for ${config.context.platform}/${config.context.machine}.\n` +
      `// Review platform/machine guards before sharing across machines.`,
  );

  const headerLines: string[] = [];
  const headerPrefix = options.id ? `workstation ${quoteString(options.id)} {` : "workstation {";
  headerLines.push(headerPrefix);
  if (options.includeStateFile && config.stateFile) {
    headerLines.push(`  state_file = ${quoteString(shortenHome(config.stateFile, config.context.home))}`);
  }
  headerLines.push("}");
  sections.push(headerLines.join("\n"));

  const exportedResources = exportResources(config.resources, config.context.home, config.context.configDir);
  sections.push(...exportedResources);
  sections.push(...exportTasks(config.tasks ?? {}, config.context.home, config.context.configDir));

  for (const [aliasName, target] of Object.entries(config.aliases ?? {})) {
    const key = IDENT_RE.test(aliasName) ? aliasName : quoteString(aliasName);
    sections.push(`alias ${key} = ${quoteString(target)}`);
  }

  for (const hook of config.afterApply ?? []) {
    sections.push(renderAfterApply(hook, config.context.home, config.context.configDir));
  }

  return sections.filter(Boolean).join("\n\n") + "\n";
}

/** Render declared tasks, disambiguating any names that collide with built-in Go CLI commands. */
function exportTasks(tasks: Readonly<Record<string, TaskDefinition>>, home: string, configDir: string): string[] {
  const used = new Set(Object.keys(tasks));
  return Object.entries(tasks).map(([name, def]) => {
    const exportName = resolveExportedTaskName(name, used);
    used.add(exportName);
    return renderTask(exportName, def, home, configDir, exportName !== name ? name : undefined);
  });
}

/** Pick a non-colliding `.ws` task name when a TS task shares a built-in CLI command name. */
function resolveExportedTaskName(name: string, used: ReadonlySet<string>): string {
  if (!RESERVED_WS_COMMANDS.has(name)) return name;
  let candidate = `${name}-task`;
  let suffix = 2;
  while (RESERVED_WS_COMMANDS.has(candidate) || used.has(candidate)) {
    candidate = `${name}-task-${suffix++}`;
  }
  return candidate;
}

/** Render resolved resources in order, grouping consecutive compatible packages. */
function exportResources(resources: readonly ResolvedResource[], home: string, configDir: string): string[] {
  const blocks: string[] = [];
  let index = 0;

  while (index < resources.length) {
    const resource = resources[index]!;
    if (resource.kind === "package") {
      const batch: PackageResource[] = [resource];
      while (index + 1 < resources.length && resources[index + 1]!.kind === "package") {
        const next = resources[index + 1]! as PackageResource;
        if (!canGroupPackages(resource, next)) break;
        batch.push(next);
        index += 1;
      }
      blocks.push(renderPackageBatch(batch));
    } else {
      blocks.push(renderNonPackageResource(resource, home, configDir));
    }
    index += 1;
  }

  return blocks;
}

/** Check whether two adjacent package resources share manager, ownership, dependencies, and options. */
function canGroupPackages(a: PackageResource, b: PackageResource): boolean {
  if (a.manager !== b.manager) return false;
  if (a.ownership !== b.ownership) return false;
  if (JSON.stringify(a.dependsOn ?? []) !== JSON.stringify(b.dependsOn ?? [])) return false;
  if (JSON.stringify(a.upgrade ?? {}) !== JSON.stringify(b.upgrade ?? {})) return false;
  if (JSON.stringify(a.flatpak ?? {}) !== JSON.stringify(b.flatpak ?? {})) return false;
  return true;
}

/** Render a group of compatible package resources into one `.ws` `tools` declaration. */
function renderPackageBatch(batch: readonly PackageResource[]): string {
  const first = batch[0]!;
  const manager = first.manager === "brew-cask" ? "brew_cask" : first.manager;
  const optLines: string[] = [];
  if (first.ownership) optLines.push(`  ownership = ${first.ownership}`);
  if (first.upgrade?.greedy !== undefined) optLines.push(`  greedy = ${String(first.upgrade.greedy)}`);
  if (first.upgrade?.force !== undefined) optLines.push(`  force = ${String(first.upgrade.force)}`);
  if (first.flatpak?.scope) optLines.push(`  scope = ${first.flatpak.scope}`);
  if (first.flatpak?.remote) optLines.push(`  remote = ${quoteString(first.flatpak.remote)}`);
  if (first.flatpak?.branch) optLines.push(`  branch = ${quoteString(first.flatpak.branch)}`);
  if (first.dependsOn?.length) optLines.push(`  depends_on = ${renderStringList(first.dependsOn)}`);

  const suffix = optLines.length ? ` {\n${optLines.join("\n")}\n}` : "";

  if (manager === "mise") {
    const entries = batch.map((pkg) => `  ${formatMapKey(pkg.name)} = ${quoteString(pkg.version ?? "latest")}`);
    return `tools mise {\n${entries.join("\n")}\n}${suffix}`;
  }
  if (manager === "mas") {
    const ids = batch.map((pkg) => (/^\d+$/.test(pkg.name) ? pkg.name : quoteString(pkg.name)));
    return `tools mas [${ids.join(", ")}]${suffix}`;
  }
  const names = batch.map((pkg) => quoteString(pkg.name));
  return `tools ${manager} [${names.join(", ")}]${suffix}`;
}

/** Dispatch a non-package resource to its `.ws` renderer. */
function renderNonPackageResource(resource: Exclude<ResolvedResource, PackageResource>, home: string, configDir: string): string {
  switch (resource.kind) {
    case "generated-file":
      return renderGeneratedFile(resource, home);
    case "symlink":
      return renderSymlink(resource, home, configDir);
    case "launch-agent":
      return renderLaunchAgent(resource, home, configDir);
    case "systemd-service":
      return renderSystemdService(resource, home, configDir);
    case "custom-tool":
      return renderCustomTool(resource, home, configDir);
    case "provision":
      return renderProvision(resource, home, configDir);
  }
}

/** Append common generated-file policy, mode, and dependency fields. */
function commonFileFields(res: GeneratedFileResource, defaultIfExists: string, defaultMode: number): string[] {
  const fields: string[] = [];
  if (res.ifExists !== defaultIfExists) fields.push(`  if_exists = ${res.ifExists}`);
  if (res.mode !== undefined && res.mode !== defaultMode) fields.push(`  mode = ${formatOctal(res.mode)}`);
  if (res.dependsOn?.length) fields.push(`  depends_on = ${renderStringList(res.dependsOn)}`);
  return fields;
}

/** Render a mise configuration file resource. */
function renderMiseFile(res: GeneratedFileResource, target: string): string {
  const fields = [`  tools = ${renderValue(res.miseSelectors as unknown as ConfigValue, 1)}`];
  const envObj = isPlainObject(res.value) && isPlainObject(res.value.env) ? res.value.env : undefined;
  const settingsObj = isPlainObject(res.value) && isPlainObject(res.value.settings) ? res.value.settings : undefined;
  if (envObj && Object.keys(envObj).length > 0) fields.push(`  env = ${renderValue(envObj, 1)}`);
  if (settingsObj && Object.keys(settingsObj).length > 0) fields.push(`  settings = ${renderValue(settingsObj, 1)}`);
  fields.push(...commonFileFields(res, "overwrite", 0o644));
  return `file mise ${quoteString(target)} {\n${fields.join("\n")}\n}`;
}

/** Render an injected file section resource. */
function renderInjectFile(res: GeneratedFileResource, target: string, value: Readonly<Record<string, ConfigValue>>): string {
  const fields = [
    `  start = ${quoteString(typeof value.start === "string" ? value.start : "")}`,
    `  end = ${quoteString(typeof value.end === "string" ? value.end : "")}`,
    `  content = ${quoteString(typeof value.content === "string" ? value.content : "")}`,
  ];
  if (res.mode !== undefined) fields.push(`  mode = ${formatOctal(res.mode)}`);
  if (res.dependsOn?.length) fields.push(`  depends_on = ${renderStringList(res.dependsOn)}`);
  return `file inject ${quoteString(target)} {\n${fields.join("\n")}\n}`;
}

/** Render a shell startup file resource as a `.ws` `shell` block when targeting a known profile. */
function renderShellFile(res: GeneratedFileResource, shellTarget: string): string {
  const rawText = typeof res.value === "string" ? res.value : String(res.value ?? "");
  const bodyText = rawText.endsWith("\n") ? rawText.slice(0, -1) : rawText;
  const fields = [...commonFileFields(res, "overwrite", 0o644), `  raw ${quoteString(bodyText)}`];
  return `shell ${shellTarget} {\n${fields.join("\n")}\n}`;
}

/** Render a generated file resource as a `.ws` `file` or `shell` block. */
function renderGeneratedFile(res: GeneratedFileResource, home: string): string {
  const target = shortenHome(res.target, home);
  if (res.miseSelectors) return renderMiseFile(res, target);
  if (res.ifExists === "inject" && isPlainObject(res.value)) return renderInjectFile(res, target, res.value);

  const shellTarget = res.format === "zsh" || res.format === "bash" || res.format === "sh" ? SHELL_TARGETS[target] : undefined;
  if (shellTarget) return renderShellFile(res, shellTarget);

  if (res.format === "dotenv") {
    const fields = [...commonFileFields(res, "merge", 0o600), `  values = ${renderValue(res.value, 1)}`];
    return `file dotenv ${quoteString(target)} {\n${fields.join("\n")}\n}`;
  }

  const fields = commonFileFields(res, "overwrite", 0o644);
  if (res.format === "jsonc" && res.renderedContent !== undefined) {
    fields.push(`  content = ${quoteString(res.renderedContent)}`);
  } else {
    fields.push(`  value = ${renderValue(res.value, 1)}`);
  }
  return `file ${res.format} ${quoteString(target)} {\n${fields.join("\n")}\n}`;
}

/** Render a symlink resource as a `.ws` `symlink` statement. */
function renderSymlink(res: SymlinkResource, home: string, configDir: string): string {
  const src = shortenSource(res.source, home, configDir);
  const dst = shortenHome(res.target, home);
  if (!res.dependsOn?.length) {
    return `symlink ${quoteString(src)} -> ${quoteString(dst)}`;
  }
  return `symlink ${quoteString(src)} -> ${quoteString(dst)} {\n  depends_on = ${renderStringList(res.dependsOn)}\n}`;
}

/** Render a macOS LaunchAgent resource as a `.ws` `launch_agent` block. */
function renderLaunchAgent(res: LaunchAgentResource, home: string, configDir: string): string {
  const lines: string[] = [`  program = ${quoteString(shortenSource(res.program, home, configDir))}`];
  if (res.args?.length) lines.push(`  args = ${renderStringList(res.args)}`);
  if (res.environment && Object.keys(res.environment).length) lines.push(`  env = ${renderStringMap(res.environment, 1)}`);
  if (res.runAtLoad !== undefined) lines.push(`  run_at_load = ${String(res.runAtLoad)}`);
  if (res.keepAlive !== undefined) lines.push(`  keep_alive = ${String(res.keepAlive)}`);
  if (res.stdoutPath) lines.push(`  stdout = ${quoteString(shortenHome(res.stdoutPath, home))}`);
  if (res.stderrPath) lines.push(`  stderr = ${quoteString(shortenHome(res.stderrPath, home))}`);
  if (res.dependsOn?.length) lines.push(`  depends_on = ${renderStringList(res.dependsOn)}`);
  return `launch_agent ${quoteString(res.label)} {\n${lines.join("\n")}\n}`;
}

/** Render a Linux systemd unit resource as a `.ws` `systemd_service` block. */
function renderSystemdService(res: SystemdServiceResource, home: string, configDir: string): string {
  const lines: string[] = [`  scope = ${res.scope}`];
  if (res.description) lines.push(`  description = ${quoteString(res.description)}`);
  lines.push(`  program = ${quoteString(shortenSource(res.program, home, configDir))}`);
  if (res.args?.length) lines.push(`  args = ${renderStringList(res.args)}`);
  if (res.environment && Object.keys(res.environment).length) lines.push(`  env = ${renderStringMap(res.environment, 1)}`);
  if (res.restart) lines.push(`  restart = ${res.restart === "on-failure" ? "on_failure" : res.restart}`);
  if (res.wantedBy) lines.push(`  wanted_by = ${quoteString(res.wantedBy)}`);
  if (res.dependsOn?.length) lines.push(`  depends_on = ${renderStringList(res.dependsOn)}`);
  return `systemd_service ${quoteString(res.name)} {\n${lines.join("\n")}\n}`;
}

/** Render a custom tool resource as a `.ws` `custom_tool` block. */
function renderCustomTool(res: CustomToolResource, home: string, configDir: string): string {
  const lines: string[] = [
    `  source = ${quoteString(shortenSource(res.source, home, configDir))}`,
    `  target = ${quoteString(shortenHome(res.target, home))}`,
  ];
  if (res.dependsOn?.length) lines.push(`  depends_on = ${renderStringList(res.dependsOn)}`);
  lines.push(renderCommandBlock("build", res.build, 1, home, configDir));
  return `custom_tool ${quoteString(res.name)} {\n${lines.join("\n")}\n}`;
}

/** Format an optional boolean field line for `.ws` output. */
function boolField(name: string, value: boolean | undefined): string | false {
  return value !== undefined && `  ${name} = ${String(value)}`;
}

/** Format an optional quoted string field line for `.ws` output. */
function strField(name: string, value: string | undefined): string | false {
  return Boolean(value) && `  ${name} = ${quoteString(value!)}`;
}

/** Format fields for `apt-repository` provision operations. */
function renderAptRepoFields(resName: string, op: Extract<ProvisionResource["operation"], { type: "apt-repository" }>): string[] {
  return compactLines([
    op.name !== resName && `  name = ${quoteString(op.name)}`,
    `  uri = ${quoteString(op.uri)}`,
    `  suite = ${quoteString(op.suite)}`,
    `  components = ${renderStringList(op.components)}`,
    `  architecture = ${quoteString(op.architecture)}`,
    `  key_url = ${quoteString(op.keyUrl)}`,
    `  key_sha256 = ${quoteString(op.keySha256)}`,
    Boolean(op.conflicts?.length) && `  conflicts = ${renderStringList(op.conflicts!)}`,
  ]);
}

/** Format fields for `copy-file` provision operations. */
function renderCopyFileFields(op: Extract<ProvisionResource["operation"], { type: "copy-file" }>, home: string, configDir: string): string[] {
  return compactLines([
    `  source = ${quoteString(shortenSource(op.source, home, configDir))}`,
    `  target = ${quoteString(shortenHome(op.target, home))}`,
    op.mode !== undefined && `  mode = ${formatOctal(op.mode)}`,
    boolField("seed", op.seed),
    boolField("migrate_symlink", op.migrateSymlink),
    boolField("privileged", op.privileged),
  ]);
}

/** Format fields for `check` provision operations. */
function renderCheckProvisionFields(op: Extract<ProvisionResource["operation"], { type: "check" }>, home: string, configDir: string): string[] {
  return [
    ...compactLines([
      op.requiresFile && `  requires_file = ${quoteString(shortenHome(op.requiresFile, home))}`,
      boolField("restart_on_change", op.restartOnChange),
    ]),
    renderCommandBlock("check", op.check, 1, home, configDir),
    ...op.repair.map((rep) => renderCommandBlock("repair", rep, 1, home, configDir)),
  ];
}

/** Format provision operation fields for a single provision variant. */
function renderProvisionFields(res: ProvisionResource, home: string, configDir: string): string[] {
  const op = res.operation;
  switch (op.type) {
    case "brew-tap":
      return compactLines([`  tap = ${quoteString(op.tap)}`, strField("url", op.url), boolField("trust", op.trust)]);
    case "apt-repository":
      return renderAptRepoFields(res.name, op);
    case "copy-file":
      return renderCopyFileFields(op, home, configDir);
    case "macos-default":
      return [`  domain = ${quoteString(op.domain)}`, `  key = ${quoteString(op.key)}`, `  value = ${renderValue(op.value, 1)}`];
    case "macos-installer":
      return compactLines([
        `  url = ${quoteString(op.url)}`,
        `  team_id = ${quoteString(op.teamId)}`,
        `  installed_path = ${quoteString(shortenHome(op.installedPath, home))}`,
        strField("version", op.version),
        strField("sha256", op.sha256),
      ]);
    case "linger":
      return [`  user = ${quoteString(op.user)}`];
    case "group-member":
      return [`  user = ${quoteString(op.user)}`, `  group = ${quoteString(op.group)}`];
    case "service":
      return compactLines([
        `  manager = ${op.manager}`,
        `  scope = ${op.scope}`,
        `  name = ${quoteString(op.name)}`,
        op.plist && `  plist = ${quoteString(shortenHome(op.plist, home))}`,
        boolField("optional_session", op.optionalSession),
      ]);
    case "check":
      return renderCheckProvisionFields(op, home, configDir);
  }
}

/** Filter falsy optional field entries into rendered `.ws` lines. */
function compactLines(entries: readonly (string | false | 0 | "" | undefined)[]): string[] {
  return entries.filter((item): item is string => Boolean(item));
}

/** Render a provision resource into its `.ws` `provision <subkind>` block. */
function renderProvision(res: ProvisionResource, home: string, configDir: string): string {
  const subKind = res.operation.type.replaceAll("-", "_");
  const lines = renderProvisionFields(res, home, configDir);
  if (res.dependsOn?.length) lines.push(`  depends_on = ${renderStringList(res.dependsOn)}`);
  return `provision ${subKind} ${quoteString(res.name)} {\n${lines.join("\n")}\n}`;
}

/** Render a named task definition or `after_apply` block. */
function renderTaskLikeBlock(header: string, def: TaskDefinition, home: string, configDir: string, prefix = ""): string {
  const lines = compactLines([def.description && `  description = ${quoteString(def.description)}`]);
  lines.push(...renderCommandFields(def, 1, home, configDir));
  return `${prefix}${header} {\n${lines.join("\n")}\n}`;
}

/** Render a named task definition as a `.ws` `task` block. */
function renderTask(name: string, def: TaskDefinition, home: string, configDir: string, renamedFrom?: string): string {
  const prefix = renamedFrom
    ? `// Renamed from ${quoteString(renamedFrom)} because ${quoteString(renamedFrom)} is a built-in Workstation CLI command.\n`
    : "";
  return renderTaskLikeBlock(`task ${quoteString(name)}`, def, home, configDir, prefix);
}

/** Render a post-apply command hook as a `.ws` `after_apply` block. */
function renderAfterApply(def: TaskDefinition, home: string, configDir: string): string {
  return renderTaskLikeBlock("after_apply", def, home, configDir);
}

/** Render a nested command block such as `build`, `check`, or `repair`. */
function renderCommandBlock(blockName: string, spec: CommandSpec, indent: number, home: string, configDir: string): string {
  const pad = "  ".repeat(indent);
  const fields = renderCommandFields(spec, indent + 1, home, configDir);
  return `${pad}${blockName} {\n${fields.join("\n")}\n${pad}}`;
}

/** Render the fields inside a command block or task declaration. */
function renderCommandFields(spec: CommandSpec, indent: number, home: string, configDir: string): string[] {
  const pad = "  ".repeat(indent);
  const lines: string[] = [`${pad}command = ${quoteString(spec.command)}`];
  if (spec.args?.length) lines.push(`${pad}args = ${renderStringList(spec.args)}`);
  if (spec.cwd) lines.push(`${pad}cwd = ${quoteString(shortenSource(spec.cwd, home, configDir))}`);
  if (spec.environment && Object.keys(spec.environment).length) {
    lines.push(`${pad}env = ${renderStringMap(spec.environment, indent)}`);
  }
  return lines;
}

/** Render a string array literal in `.ws` syntax. */
function renderStringList(items: readonly string[]): string {
  return `[${items.map(quoteString).join(", ")}]`;
}

/** Render a map of already-formatted `.ws` values with canonical indentation. */
function renderFormattedMap(entries: readonly (readonly [string, string])[], indent: number): string {
  if (entries.length === 0) return "{}";
  const pad = "  ".repeat(indent + 1);
  const closePad = "  ".repeat(indent);
  return `{\n${entries.map(([k, v]) => `${pad}${formatMapKey(k)} = ${v}`).join("\n")}\n${closePad}}`;
}

/** Render a string-to-string map literal in `.ws` syntax. */
function renderStringMap(record: Readonly<Record<string, string>>, indent: number): string {
  return renderFormattedMap(
    Object.entries(record).map(([k, v]) => [k, quoteString(v)] as const),
    indent,
  );
}

/** Render an arbitrary configuration value literal in `.ws` syntax. */
function renderValue(value: ConfigValue, indent: number): string {
  if (value === null) return "null";
  if (typeof value === "boolean") return String(value);
  if (typeof value === "number") return Number.isInteger(value) ? String(value) : quoteString(String(value));
  if (typeof value === "string") return quoteString(value);
  if (Array.isArray(value)) {
    if (value.length === 0) return "[]";
    return `[${value.map((item) => renderValue(item, indent + 1)).join(", ")}]`;
  }
  return renderFormattedMap(
    Object.entries(value as Record<string, ConfigValue>).map(([k, v]) => [k, renderValue(v, indent + 1)] as const),
    indent,
  );
}

/** Format a map key as a bare identifier when valid or as a quoted string otherwise. */
function formatMapKey(key: string): string {
  return IDENT_RE.test(key) ? key : quoteString(key);
}

/** Quote a string literal for `.ws` output while escaping interpolation markers. */
function quoteString(text: string): string {
  return (
    '"' +
    text
      .replaceAll("\\", "\\\\")
      .replaceAll('"', '\\"')
      .replaceAll("${", "\\${")
      .replaceAll("\n", "\\n")
      .replaceAll("\r", "\\r")
      .replaceAll("\t", "\\t") +
    '"'
  );
}

/** Format a Unix permission integer as an explicit `.ws` octal literal. */
function formatOctal(mode: number): string {
  return "0o" + mode.toString(8).padStart(3, "0");
}

/** Replace a leading home directory prefix with `~` for portable `.ws` paths. */
function shortenHome(path: string, home: string): string {
  if (path === home) return "~";
  if (path.startsWith(home + "/")) return "~/" + path.slice(home.length + 1);
  return path;
}

/** Shorten a source path relative to the configuration directory or user home. */
function shortenSource(path: string, home: string, configDir: string): string {
  if (path.startsWith(configDir + "/")) {
    const rel = relative(configDir, path);
    if (rel && !rel.startsWith("..")) return rel;
  }
  return shortenHome(path, home);
}

/** Check whether an unknown value is a non-null plain object. */
function isPlainObject(value: unknown): value is Record<string, ConfigValue> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
