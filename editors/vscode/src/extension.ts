import * as vscode from "vscode";
import {
  LanguageClient,
  type LanguageClientOptions,
  type ServerOptions,
} from "vscode-languageclient/node";
import { resolveExecutable } from "./resolveBinary.js";

const INSTALL_URL =
  "https://github.com/dovocode/workstation#install-the-native-executable";

let client: LanguageClient | undefined;
let outputChannel: vscode.OutputChannel | undefined;
let traceOutputChannel: vscode.OutputChannel | undefined;

function getConfiguredExecutable(): string {
  return vscode.workspace
    .getConfiguration("workstation")
    .get<string>("executablePath", "workstation");
}

function getConfiguredServerArgs(): string[] {
  const configured = vscode.workspace
    .getConfiguration("workstation")
    .get<string[]>("serverArgs", ["lsp"]);
  return configured.length > 0 ? configured : ["lsp"];
}

async function stopClient(): Promise<void> {
  const current = client;
  client = undefined;
  if (!current) {
    return;
  }
  await current.stop();
}

async function startClient(notifyMissing: boolean): Promise<void> {
  await stopClient();

  const channel = outputChannel;
  const traceChannel = traceOutputChannel;
  if (!channel || !traceChannel) {
    return;
  }

  const configuredPath = getConfiguredExecutable();
  const resolved = resolveExecutable(configuredPath);

  if (!resolved.found) {
    channel.appendLine(
      `Could not find workstation executable "${configuredPath}". Checked:\n${resolved.searched
        .map((p) => `  - ${p}`)
        .join("\n")}`,
    );
    if (notifyMissing) {
      const choice = await vscode.window.showErrorMessage(
        `Workstation DSL: could not find "${configuredPath}". Set workstation.executablePath or install the workstation CLI.`,
        "Open Settings",
        "Install Guide",
      );
      if (choice === "Open Settings") {
        await vscode.commands.executeCommand(
          "workbench.action.openSettings",
          "workstation.executablePath",
        );
      } else if (choice === "Install Guide") {
        await vscode.env.openExternal(vscode.Uri.parse(INSTALL_URL));
      }
    }
    return;
  }

  const serverArgs = getConfiguredServerArgs();
  channel.appendLine(
    `Starting Workstation LSP: ${resolved.path} ${serverArgs.join(" ")}`,
  );

  const serverOptions: ServerOptions = {
    command: resolved.path,
    args: serverArgs,
    options: {
      env: process.env,
    },
  };

  const clientOptions: LanguageClientOptions = {
    documentSelector: [
      { scheme: "file", language: "workstation" },
      { scheme: "untitled", language: "workstation" },
    ],
    synchronize: {
      fileEvents: vscode.workspace.createFileSystemWatcher("**/*.ws"),
    },
    outputChannel: channel,
    traceOutputChannel: traceChannel,
  };

  const nextClient = new LanguageClient(
    "workstation",
    "Workstation DSL",
    serverOptions,
    clientOptions,
  );
  client = nextClient;
  await nextClient.start();
}

export async function activate(
  context: vscode.ExtensionContext,
): Promise<void> {
  outputChannel = vscode.window.createOutputChannel("Workstation DSL");
  traceOutputChannel = vscode.window.createOutputChannel(
    "Workstation DSL Trace",
  );
  context.subscriptions.push(outputChannel, traceOutputChannel);

  context.subscriptions.push(
    vscode.commands.registerCommand("workstation.restartServer", async () => {
      await startClient(true);
    }),
    vscode.commands.registerCommand("workstation.showOutput", () => {
      outputChannel?.show(true);
    }),
    vscode.workspace.onDidChangeConfiguration(async (event) => {
      if (
        event.affectsConfiguration("workstation.executablePath") ||
        event.affectsConfiguration("workstation.serverArgs")
      ) {
        await startClient(true);
      }
    }),
  );

  await startClient(true);
}

export async function deactivate(): Promise<void> {
  await stopClient();
}
