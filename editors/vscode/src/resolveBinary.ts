import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export type ResolveResult =
  | { found: true; path: string }
  | { found: false; searched: string[] };

export interface ResolveOptions {
  env?: NodeJS.ProcessEnv;
  homedir?: string;
  platform?: NodeJS.Platform;
  isExecutable?: (candidate: string) => boolean;
}

function defaultIsExecutable(candidate: string): boolean {
  try {
    const stat = fs.statSync(candidate);
    if (!stat.isFile()) {
      return false;
    }
    fs.accessSync(candidate, fs.constants.X_OK);
    return true;
  } catch {
    return false;
  }
}

export function expandHome(inputPath: string, homedir: string): string {
  if (inputPath === "~") {
    return homedir;
  }
  if (inputPath.startsWith("~/") || inputPath.startsWith("~\\")) {
    return path.join(homedir, inputPath.slice(2));
  }
  return inputPath;
}

export function resolveExecutable(
  configuredPath: string,
  options: ResolveOptions = {},
): ResolveResult {
  const env = options.env ?? process.env;
  const homedir = options.homedir ?? os.homedir();
  const platform = options.platform ?? process.platform;
  const isExecutable = options.isExecutable ?? defaultIsExecutable;

  const trimmed = configuredPath.trim() || "workstation";
  const expanded = expandHome(trimmed, homedir);
  const hasSeparator = expanded.includes("/") || expanded.includes("\\");

  if (hasSeparator) {
    if (isExecutable(expanded)) {
      return { found: true, path: expanded };
    }
    return { found: false, searched: [expanded] };
  }

  const searched: string[] = [];
  const seenDirs = new Set<string>();
  const pathEntries = (env.PATH ?? "")
    .split(path.delimiter)
    .filter((entry) => entry.length > 0);

  const candidateDirs = [...pathEntries];
  if (trimmed === "workstation" && platform !== "win32") {
    candidateDirs.push(
      path.join(homedir, ".local", "bin"),
      "/opt/homebrew/bin",
      "/usr/local/bin",
    );
  }

  for (const dir of candidateDirs) {
    const normalizedDir = expandHome(dir, homedir);
    if (seenDirs.has(normalizedDir)) {
      continue;
    }
    seenDirs.add(normalizedDir);
    const candidate = path.join(normalizedDir, trimmed);
    searched.push(candidate);
    if (isExecutable(candidate)) {
      return { found: true, path: candidate };
    }
  }

  return { found: false, searched };
}
