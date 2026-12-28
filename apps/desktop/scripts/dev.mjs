import { spawn, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { once } from "node:events";
import { createConnection, createServer } from "node:net";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { existsSync, readFileSync, realpathSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { removeLauncherTestBins } from "./dev-path.mjs";

const desktopRoot = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const agentEnvPath = resolve(desktopRoot, "../agent/.env.windows");
const isWindows = process.platform === "win32";
const tauriCli = resolve(desktopRoot, "node_modules/@tauri-apps/cli/tauri.js");
const viteCli = resolve(desktopRoot, "../web/node_modules/vite/bin/vite.js");

let activeChild = null;
let stopping = false;
let startupLock = null;

async function acquireStartupLock() {
  const workspace = realpathSync.native(desktopRoot).toLowerCase();
  const name = createHash("sha256").update(workspace).digest("hex");
  const pipe = `\\\\.\\pipe\\milevia-desktop-start-${name}`;
  const lock = createServer((socket) => socket.destroy());
  try {
    const listening = once(lock, "listening");
    lock.listen(pipe);
    await listening;
    return lock;
  } catch (error) {
    if (error.code === "EADDRINUSE") {
      throw new Error("Milevia desktop is already starting in this workspace.");
    }
    throw error;
  }
}

function releaseStartupLock() {
  startupLock?.close();
  startupLock = null;
}

async function waitForVite(url, signal) {
  while (!signal.aborted) {
    const socket = createConnection({ host: url.hostname, port: Number(url.port) });
    try {
      await once(socket, "connect", { signal: AbortSignal.any([signal, AbortSignal.timeout(250)]) });
      return;
    } catch {
      // Vite 监听器可能还没绑定到这个端口。
    } finally {
      socket.destroy();
    }
    await delay(150);
  }
}

function start(command, args) {
  const child = spawn(command, args, {
    cwd: desktopRoot,
    stdio: "inherit",
    windowsHide: false,
  });
  activeChild = child;
  return new Promise((resolveExit, reject) => {
    child.once("error", reject);
    child.once("exit", (code, signal) => {
      if (activeChild === child) activeChild = null;
      resolveExit({ code, signal });
    });
  });
}

function stopProcessTree(child) {
  if (!child?.pid) return;
  if (isWindows) {
    spawnSync("taskkill.exe", ["/PID", String(child.pid), "/T", "/F"], {
      stdio: "ignore",
      windowsHide: true,
    });
  } else if (child.exitCode === null) {
    child.kill("SIGTERM");
  }
}

function stopPreviousDesktop(port) {
  if (!isWindows) return;

  const result = spawnSync("powershell.exe", [
    "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
    "-File", resolve(desktopRoot, "scripts/stop-dev-processes.ps1"),
    "-DesktopRoot", desktopRoot, "-Port", port,
  ], { stdio: "inherit", windowsHide: true });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error("Failed to stop previous Milevia desktop processes.");
}

function stopAll(exitCode) {
  if (stopping) return;
  stopping = true;
  process.exitCode = exitCode;
  stopProcessTree(activeChild);
}

process.on("SIGINT", () => stopAll(130));
process.on("SIGTERM", () => stopAll(143));

try {
  if (isWindows) {
    const originalPath = process.env.PATH ?? "";
    process.env.PATH = removeLauncherTestBins(originalPath);
    if (process.env.PATH !== originalPath) {
      console.log("[Milevia] Removed test-only launcher directories from PATH.");
    }
  }

  const config = JSON.parse(readFileSync(resolve(desktopRoot, "src-tauri/tauri.conf.json"), "utf8"));
  const devUrl = new URL(config.build.devUrl);
  const skipSidecar = process.env.MILEVIA_SKIP_SIDECAR === "1";
  for (const [name, path] of [["Tauri", tauriCli], ["Vite", viteCli]]) {
    if (!existsSync(path)) throw new Error(`${name} CLI is missing (${path}). Run pnpm install from the workspace root.`);
  }
  if (skipSidecar) {
    const missing = Object.keys(config.bundle.resources).filter((resource) =>
      !existsSync(resolve(desktopRoot, "src-tauri", resource)),
    );
    if (missing.length) {
      throw new Error(`Missing cached sidecar resources: ${missing.join(", ")}. Set MILEVIA_SKIP_SIDECAR=0 to build them.`);
    }
  }
  if (isWindows) startupLock = await acquireStartupLock();
  // A cloud URL is mandatory for release builds, but local desktop development
  // must also work without remote Agent enrollment configured. This value is
  // scoped to the dev process and is never set by the release build command.
  process.env.MILEVIA_ALLOW_UNCONFIGURED_AGENT ||= "1";
  // Agent 由 Tauri 启动。控制服务同样需要本机的云端中继配置。
  if (existsSync(agentEnvPath)) {
    for (const line of readFileSync(agentEnvPath, "utf8").split(/\r?\n/)) {
      const match = line.trim().match(/^([^#=][^=]*)=(.*)$/);
      if (!match) continue;
      const [, key, value] = match;
      if (!process.env[key]) process.env[key] = value.trim();
    }
    process.env.AUTO_REMOTE_CLOUD_URL ||= process.env.MILEVIA_CLOUD_URL || "";
    process.env.AUTO_REMOTE_CLOUD_TOKEN ||= process.env.MILEVIA_CLOUD_AGENT_TOKEN || "";
    process.env.AUTO_REMOTE_INSTANCE_ID ||= process.env.MILEVIA_INSTANCE_ID || "";
  }
  if (!stopping) {
    stopPreviousDesktop(devUrl.port);
    const prepare = await start(process.execPath, ["scripts/generate-icon.mjs"]);
    if (prepare.code !== 0 && !stopping) throw new Error(`prepare-assets exited with code ${prepare.code ?? 1}`);
  }

  if (!stopping && !skipSidecar) {
    const build = await start(process.execPath, ["scripts/build-sidecar.mjs"]);
    if (build.code !== 0 && !stopping) throw new Error(`build-sidecar exited with code ${build.code ?? 1}`);
  }

  if (!stopping) {
    const tauri = start(process.execPath, [tauriCli, "dev"]);
    if (startupLock) {
      // 在准备阶段、以及下一次启动能识别出新的 Vite 监听器之前保持锁；
      // 否则 Tauri 会报启动失败。
      const monitor = new AbortController();
      try {
        await Promise.race([tauri, waitForVite(devUrl, monitor.signal)]);
      } finally {
        monitor.abort();
        releaseStartupLock();
      }
    }
    const { code } = await tauri;
    if (!stopping) process.exitCode = code ?? 1;
  }
} catch (error) {
  if (!stopping) {
    console.error(error instanceof Error ? error.message : error);
    process.exitCode = 1;
  }
} finally {
  releaseStartupLock();
}
