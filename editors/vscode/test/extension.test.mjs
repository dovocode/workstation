import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";

import { expandHome, resolveExecutable } from "../dist/resolveBinary.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "..", "..", "..");

test("expandHome expands ~ and ~/ prefixes only", () => {
  assert.equal(expandHome("~", "/Users/alice"), "/Users/alice");
  assert.equal(
    expandHome("~/.local/bin/workstation", "/Users/alice"),
    path.join("/Users/alice", ".local/bin/workstation"),
  );
  assert.equal(expandHome("/usr/bin/workstation", "/Users/alice"), "/usr/bin/workstation");
  assert.equal(expandHome("workstation", "/Users/alice"), "workstation");
});

test("resolveExecutable prefers PATH, then falls back to ~/.local/bin and Homebrew", () => {
  const fromPath = resolveExecutable("workstation", {
    env: { PATH: "/custom/bin:/usr/bin" },
    homedir: "/Users/alice",
    platform: "darwin",
    isExecutable: (p) => p === "/custom/bin/workstation",
  });
  assert.deepEqual(fromPath, { found: true, path: "/custom/bin/workstation" });

  const fromLocalBin = resolveExecutable("workstation", {
    env: { PATH: "/usr/bin:/bin" },
    homedir: "/Users/alice",
    platform: "darwin",
    isExecutable: (p) => p === "/Users/alice/.local/bin/workstation",
  });
  assert.deepEqual(fromLocalBin, {
    found: true,
    path: "/Users/alice/.local/bin/workstation",
  });

  const explicit = resolveExecutable("~/.local/bin/workstation", {
    env: { PATH: "" },
    homedir: "/Users/alice",
    platform: "linux",
    isExecutable: (p) => p === "/Users/alice/.local/bin/workstation",
  });
  assert.deepEqual(explicit, {
    found: true,
    path: "/Users/alice/.local/bin/workstation",
  });

  const missing = resolveExecutable("workstation", {
    env: { PATH: "/usr/bin" },
    homedir: "/Users/alice",
    platform: "darwin",
    isExecutable: () => false,
  });
  assert.equal(missing.found, false);
  assert.ok(missing.searched.includes("/Users/alice/.local/bin/workstation"));
  assert.ok(missing.searched.includes("/opt/homebrew/bin/workstation"));
});

class LspSession {
  constructor(binaryPath) {
    this.proc = spawn(binaryPath, ["lsp"], { stdio: ["pipe", "pipe", "pipe"] });
    this.buffer = Buffer.alloc(0);
    this.nextId = 1;
    this.pending = new Map();
    this.notifications = [];
    this.notificationWaiters = [];

    this.proc.stdout.on("data", (chunk) => {
      this.buffer = Buffer.concat([this.buffer, chunk]);
      this.#drain();
    });
  }

  #drain() {
    while (true) {
      const headerEnd = this.buffer.indexOf("\r\n\r\n");
      if (headerEnd === -1) return;
      const headerText = this.buffer.subarray(0, headerEnd).toString("utf8");
      const match = /Content-Length:\s*(\d+)/i.exec(headerText);
      assert.ok(match, `missing Content-Length in header: ${headerText}`);
      const length = Number(match[1]);
      const bodyStart = headerEnd + 4;
      if (this.buffer.length < bodyStart + length) return;
      const bodyText = this.buffer
        .subarray(bodyStart, bodyStart + length)
        .toString("utf8");
      this.buffer = this.buffer.subarray(bodyStart + length);

      const msg = JSON.parse(bodyText);
      if (msg.id !== undefined && this.pending.has(msg.id)) {
        const resolve = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        resolve(msg);
      } else if (msg.method) {
        this.notifications.push(msg);
        const idx = this.notificationWaiters.findIndex((w) => w.predicate(msg));
        if (idx !== -1) {
          const [waiter] = this.notificationWaiters.splice(idx, 1);
          waiter.resolve(msg);
        }
      }
    }
  }

  #write(msg) {
    const body = Buffer.from(JSON.stringify(msg), "utf8");
    const header = Buffer.from(`Content-Length: ${body.length}\r\n\r\n`, "utf8");
    this.proc.stdin.write(Buffer.concat([header, body]));
  }

  request(method, params) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`LSP request timed out: ${method}`));
      }, 5000);
      this.pending.set(id, (msg) => {
        clearTimeout(timer);
        resolve(msg);
      });
      this.#write({ jsonrpc: "2.0", id, method, params });
    });
  }

  notify(method, params) {
    this.#write({ jsonrpc: "2.0", method, params });
  }

  waitForNotification(predicate) {
    const existingIdx = this.notifications.findIndex(predicate);
    if (existingIdx !== -1) {
      const [msg] = this.notifications.splice(existingIdx, 1);
      return Promise.resolve(msg);
    }
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        reject(new Error("LSP notification timed out"));
      }, 5000);
      this.notificationWaiters.push({
        predicate,
        resolve: (msg) => {
          clearTimeout(timer);
          resolve(msg);
        },
      });
    });
  }

  async close() {
    await this.request("shutdown", null);
    this.notify("exit", null);
    await new Promise((resolve) => this.proc.once("exit", resolve));
  }
}

test("end-to-end workstation lsp round-trip (diagnostics, formatting, symbols, hover, completion)", async (t) => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "ws-vscode-lsp-"));
  t.after(() => fs.rmSync(tmpDir, { recursive: true, force: true }));

  const binPath = path.join(tmpDir, "workstation");
  const build = spawnSync("go", ["build", "-o", binPath, "./cmd/workstation"], {
    cwd: repoRoot,
    encoding: "utf8",
  });
  assert.equal(build.status, 0, `go build failed: ${build.stderr}`);

  const wsFile = path.join(tmpDir, "workstation.ws");
  const validDoc = 'workstation "demo" {\n  managers {\n    darwin = brew\n  }\n}\n\nlet greeting = "hi"\n';
  fs.writeFileSync(wsFile, validDoc, "utf8");
  const docUri = pathToFileURL(wsFile).href;

  const session = new LspSession(binPath);
  t.after(async () => {
    if (session.proc.exitCode === null) {
      session.proc.kill();
    }
  });

  const init = await session.request("initialize", {
    processId: process.pid,
    rootUri: pathToFileURL(tmpDir).href,
    capabilities: {},
  });
  assert.equal(init.result.serverInfo.name, "workstation-lsp");
  assert.equal(init.result.capabilities.hoverProvider, true);
  assert.equal(init.result.capabilities.definitionProvider, true);
  assert.equal(init.result.capabilities.documentSymbolProvider, true);
  assert.equal(init.result.capabilities.documentFormattingProvider, true);

  session.notify("initialized", {});
  session.notify("textDocument/didOpen", {
    textDocument: {
      uri: docUri,
      languageId: "workstation",
      version: 1,
      text: validDoc,
    },
  });

  const cleanDiags = await session.waitForNotification(
    (m) => m.method === "textDocument/publishDiagnostics" && m.params.uri === docUri,
  );
  assert.deepEqual(cleanDiags.params.diagnostics, []);

  // Introduce a syntax error and verify diagnostic publication.
  session.notify("textDocument/didChange", {
    textDocument: { uri: docUri, version: 2 },
    contentChanges: [{ text: 'unknown_decl "oops" {}\n' }],
  });
  const errDiags = await session.waitForNotification(
    (m) =>
      m.method === "textDocument/publishDiagnostics" &&
      m.params.uri === docUri &&
      m.params.diagnostics.length > 0,
  );
  assert.ok(errDiags.params.diagnostics.length >= 1);

  // Restore valid but unformatted document and test formatting + symbols + hover + completions.
  const unformatted = 'workstation "demo"{\nmanagers{\ndarwin=brew\n}\n}\n';
  session.notify("textDocument/didChange", {
    textDocument: { uri: docUri, version: 3 },
    contentChanges: [{ text: unformatted }],
  });
  await session.waitForNotification(
    (m) =>
      m.method === "textDocument/publishDiagnostics" &&
      m.params.uri === docUri &&
      m.params.diagnostics.length === 0,
  );

  const fmt = await session.request("textDocument/formatting", {
    textDocument: { uri: docUri },
    options: { tabSize: 2, insertSpaces: true },
  });
  assert.equal(fmt.result.length, 1);
  assert.match(fmt.result[0].newText, /workstation "demo" \{/);

  const symbols = await session.request("textDocument/documentSymbol", {
    textDocument: { uri: docUri },
  });
  assert.ok(symbols.result.some((s) => s.name === "workstation demo"));

  const hover = await session.request("textDocument/hover", {
    textDocument: { uri: docUri },
    position: { line: 0, character: 3 },
  });
  assert.ok(hover.result?.contents?.value?.length > 0);

  const completions = await session.request("textDocument/completion", {
    textDocument: { uri: docUri },
    position: { line: 4, character: 0 },
  });
  assert.ok(Array.isArray(completions.result) && completions.result.length > 0);

  await session.close();
});
